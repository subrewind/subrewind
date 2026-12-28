// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// lemmaScopeFixture builds two videos, each with one en set, and fills the lemma
// of one cue. The pending set looks like:
//
//	video 1 / set 1 (en): "v1-a" (lemma filled)  "v1-b"  "v1-c"
//	video 2 / set 2 (en): "v2-a"  "v2-b"
func lemmaScopeFixture(t *testing.T) (*CueRepository, *sql.DB) {
	t.Helper()
	_, cueRepo, db := searchFixture(t)
	const ts = "2026-01-01T00:00:00Z"
	if _, err := db.Exec(`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
		VALUES(2, 1, '/media2', 1, 1, ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	seedLocalVideo(t, db, 2, 2)
	seedSet(t, db, cueRepo, 1, "en", []string{"v1-a", "v1-b", "v1-c"}, 0)
	// seedSet always uses video 1; the set of video 2 has to be created here
	// ((video, lang) is unique, so seedSet cannot be reused).
	seedSetOn(t, db, cueRepo, 2, 2, "en", "v2-a", 0)
	if err := cueRepo.InsertBatch(context.Background(), 2, []indexing.Cue{{StartMs: 1000, EndMs: 1500, Text: "v2-b"}}); err != nil {
		t.Fatal(err)
	}
	// One cue already has a lemma (written through the repository so the trigger
	// keeps the FTS index in step).
	cues, err := cueRepo.ListBySet(context.Background(), 1)
	if err != nil || len(cues) != 3 {
		t.Fatalf("precondition: set 1 has 3 cues, got %d (%v)", len(cues), err)
	}
	if err := cueRepo.UpdateLemma(context.Background(), cues[0].ID, "v1-a!", "{}"); err != nil {
		t.Fatal(err)
	}
	return cueRepo, db
}

func TestCueListPendingLemmaScopedLimitsToVideos(t *testing.T) {
	cueRepo, _ := lemmaScopeFixture(t)
	ctx := context.Background()
	sc := indexing.CueLemmaScope{VideoIDs: []int64{1}}

	got, err := cueRepo.ListPendingLemmaScoped(ctx, "en", sc, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Text != "v1-b" || got[1].Text != "v1-c" {
		t.Fatalf("scoped list = %+v, want [v1-b v1-c] (the lemma-filled v1-a and video 2's cues are out)", got)
	}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "en", sc); err != nil || n != 2 {
		t.Fatalf("scoped count = %d (%v), want 2 (same scope as the list)", n, err)
	}
	// The other video: only its own two.
	sc2 := indexing.CueLemmaScope{VideoIDs: []int64{2}}
	if got, err := cueRepo.ListPendingLemmaScoped(ctx, "en", sc2, 0, 100); err != nil || len(got) != 2 {
		t.Fatalf("scoped list video 2 = %+v (%v), want 2 cues", got, err)
	}
	// No video restriction: everything pending.
	if got, err := cueRepo.ListPendingLemmaScoped(ctx, "en", indexing.CueLemmaScope{}, 0, 100); err != nil || len(got) != 4 {
		t.Fatalf("unscoped list = %d (%v), want 4", len(got), err)
	}
	// The zero scope is the unscoped query: same result as ListPendingLemma.
	if got, err := cueRepo.ListPendingLemma(ctx, "en", 0, 100); err != nil || len(got) != 4 {
		t.Fatalf("unscoped ListPendingLemma = %d (%v), want 4", len(got), err)
	}
}

// Paging semantics match ListPendingLemma: ascending id, afterID is an exclusive
// lower bound; inside a scope the cursor still walks by id.
func TestCueListPendingLemmaScopedPages(t *testing.T) {
	cueRepo, _ := lemmaScopeFixture(t)
	ctx := context.Background()
	sc := indexing.CueLemmaScope{VideoIDs: []int64{1, 2}}

	p1, err := cueRepo.ListPendingLemmaScoped(ctx, "en", sc, 0, 3)
	if err != nil || len(p1) != 3 {
		t.Fatalf("page 1 = %+v (%v), want 3", p1, err)
	}
	for i := 1; i < len(p1); i++ {
		if p1[i].ID <= p1[i-1].ID {
			t.Fatalf("page 1 not ascending by id: %+v", p1)
		}
	}
	p2, err := cueRepo.ListPendingLemmaScoped(ctx, "en", sc, p1[2].ID, 3)
	if err != nil || len(p2) != 1 {
		t.Fatalf("page 2 = %+v (%v), want 1", p2, err)
	}
	if p2[0].ID <= p1[2].ID {
		t.Fatalf("page 2 must continue after cursor, got id %d (cursor %d)", p2[0].ID, p1[2].ID)
	}
}

// Owner isolation: with an owner in the scope, another owner's data never counts
// even when the video ids overlap.
func TestCueListPendingLemmaScopedIsolatesOwner(t *testing.T) {
	cueRepo, db := lemmaScopeFixture(t)
	ctx := context.Background()
	sc := indexing.CueLemmaScope{Owner: 1, VideoIDs: []int64{1, 2}}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "en", sc); err != nil || n != 4 {
		t.Fatalf("owner-scoped count = %d (%v), want 4", n, err)
	}
	// Owner 2 owns nothing here: the same video ids must yield nothing.
	scOther := indexing.CueLemmaScope{Owner: 2, VideoIDs: []int64{1, 2}}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "en", scOther); err != nil || n != 0 {
		t.Fatalf("other owner scoped count = %d (%v), want 0", n, err)
	}
	if got, err := cueRepo.ListPendingLemmaScoped(ctx, "en", scOther, 0, 10); err != nil || len(got) != 0 {
		t.Fatalf("other owner scoped list = %+v (%v), want none", got, err)
	}
	// A real second owner with its own video and set is counted only under its
	// own scope.
	const ts = "2026-01-01T00:00:00Z"
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at)
		VALUES(2,'u2','h',?,?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
		VALUES(3, 2, '/media3', 1, 1, ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(3, 2, 3, 'local', '/media3/3.mp4', '3.mp4', 'unchanged', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(3, 2, 3, 'en', 'imported', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(ctx, 3, []indexing.Cue{{StartMs: 0, EndMs: 500, Text: "owner2-cue"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "en", sc); err != nil || n != 4 {
		t.Fatalf("owner 1 scoped count must not include owner 2's cue, got %d (%v)", n, err)
	}
	scOwner2 := indexing.CueLemmaScope{Owner: 2}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "en", scOwner2); err != nil || n != 1 {
		t.Fatalf("owner 2 scoped count = %d (%v), want 1", n, err)
	}
	// The owner-only scope (no video ids) is the owner's whole pending set.
	scOwner1All := indexing.CueLemmaScope{Owner: 1}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "en", scOwner1All); err != nil || n != 4 {
		t.Fatalf("owner 1 whole-table scope = %d (%v), want 4", n, err)
	}
}

// The language filter still applies: the scope carries no language, lang comes
// from the parameter.
func TestCueListPendingLemmaScopedFiltersLang(t *testing.T) {
	cueRepo, _ := lemmaScopeFixture(t)
	ctx := context.Background()
	sc := indexing.CueLemmaScope{VideoIDs: []int64{1}}
	if got, err := cueRepo.ListPendingLemmaScoped(ctx, "zh", sc, 0, 10); err != nil || len(got) != 0 {
		t.Fatalf("zh scoped list = %+v (%v), want none", got, err)
	}
	if n, err := cueRepo.CountRemainingLemmaScoped(ctx, "zh", sc); err != nil || n != 0 {
		t.Fatalf("zh scoped count = %d (%v), want 0", n, err)
	}
}
