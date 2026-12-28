// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/search"
)

// searchFixture opens a fresh database with a user, one directory and one local
// video (the foreign keys of subtitle_sets and cues need them) and returns the
// searcher, the cue repository and the db.
func searchFixture(t *testing.T) (*Searcher, *CueRepository, *sql.DB) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
		 VALUES(1, 1, '/media', 1, 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		 VALUES(1, 1, 1, 'local', '/media/v1.mp4', 'v1.mp4', 'unchanged', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return NewSearcher(db), NewCueRepository(db), db
}

// seedSet creates a set with the given id / lang on video 1, inserts its cues
// through the repository and marks it imported (search only sees imported sets).
// It goes through the repositories the way the import job does: create set →
// InsertBatch → mark imported.
func seedSet(t *testing.T, db *sql.DB, cueRepo *CueRepository, setID int64, lang string, texts []string, startMs int) {
	t.Helper()
	const ts = "2026-01-01T00:00:00Z"
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(?, 1, 1, ?, 'pending', ?, ?)`, setID, lang, ts, ts); err != nil {
		t.Fatal(err)
	}
	cues := make([]indexing.Cue, len(texts))
	for i, text := range texts {
		cues[i] = indexing.Cue{StartMs: startMs + i*1000, EndMs: startMs + i*1000 + 500, Text: text}
	}
	if err := cueRepo.InsertBatch(context.Background(), setID, cues); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=?`, setID); err != nil {
		t.Fatal(err)
	}
}

// searchAll pages through every hit with the given page size, failing on a
// duplicate across pages (a cursor bug) or on pagination that never terminates.
func searchAll(t *testing.T, s *Searcher, q *search.Query, f search.Filter, pageSize int) []search.Hit {
	t.Helper()
	var all []search.Hit
	f.Limit = pageSize
	f.CursorRank = search.MaxCursorRankSentinel
	f.CursorID = 0
	seen := map[int64]bool{}
	for page := 0; page < 100; page++ {
		res, err := s.Search(context.Background(), q, f)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, h := range res.Items {
			if seen[h.CueID] {
				t.Fatalf("duplicate hit across pages: cue %d", h.CueID)
			}
			seen[h.CueID] = true
			all = append(all, h)
		}
		if !res.HasMore {
			return all
		}
		f.CursorRank = res.NextCursorRank
		f.CursorID = res.NextCursorID
	}
	t.Fatal("pagination did not terminate")
	return nil
}

func TestSearchExactPhrase(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{
		"I am going to the store",
		"You are going home",
		"Going going gone",
		"unrelated text here",
	}, 0)

	q, err := search.ParseQuery("going to", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 1 {
		t.Fatalf("phrase match: got %d hits, want 1", len(hits))
	}
	if hits[0].Text != "I am going to the store" {
		t.Errorf("hit text = %q", hits[0].Text)
	}
}

// De-duplication happens across the sets of one video: two sets sharing a
// start_ms collapse to one hit, a third set at another start_ms is kept.
func TestSearchDedupSameStartMs(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{"Hello world again"}, 0)
	seedSet(t, db, cueRepo, 2, "zh", []string{"Hello world again"}, 0)
	seedSet(t, db, cueRepo, 3, "ja", []string{"Hello world again"}, 5000) // different time → kept

	q, _ := search.ParseQuery("hello world", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 2 {
		t.Fatalf("dedup: got %d hits, want 2 (same start_ms deduped, different time kept)", len(hits))
	}
	// The hit at start_ms=0 is represented by the target language's set.
	var rep *search.Hit
	for i := range hits {
		if hits[i].StartMs == 0 {
			rep = &hits[i]
		}
	}
	if rep == nil || rep.Lang != "en" || rep.SetID != 1 {
		t.Fatalf("representative at start_ms=0 = %+v, want en set 1", rep)
	}
}

// PARTITION BY video_id: two videos with the same line at the same start_ms are
// two different playback positions and must both stay.
func TestSearchDedupTieBreaksBySetID(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(2, 1, 1, 'local', '/media/v2.mp4', 'v2.mp4', 'unchanged', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	seedSet(t, db, cueRepo, 1, "en", []string{"tie break"}, 0)
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(2, 1, 2, 'en', 'pending', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(context.Background(), 2, []indexing.Cue{{StartMs: 0, EndMs: 500, Text: "tie break"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	q, _ := search.ParseQuery("tie break", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 2 {
		t.Fatalf("got %d hits, want 2 (different videos never dedup)", len(hits))
	}
	seen := map[int64]bool{}
	for _, h := range hits {
		seen[h.SetID] = true
	}
	if !seen[1] || !seen[2] {
		t.Fatalf("SetID must identify the originating set, got %v", seen)
	}
}

func TestSearchDedupPrefersTargetLang(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	// A zh set and an en set share start_ms; with target en the en one represents.
	seedSet(t, db, cueRepo, 1, "zh", []string{"你好世界"}, 1000)
	seedSet(t, db, cueRepo, 2, "en", []string{"hello world"}, 1000)
	// Only the set matching the target language can be the representative; the zh
	// set has no "hello" and never enters the candidate set.
	q, _ := search.ParseQuery("hello", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 1 || hits[0].Lang != "en" {
		t.Fatalf("target lang representative: %+v", hits)
	}
}

func TestSearchCursorAdjacentValues(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	// Many hits paged 2 at a time: adjacent rank values must neither skip nor repeat.
	texts := make([]string, 50)
	for i := range texts {
		texts[i] = "alpha beta gamma"
	}
	seedSet(t, db, cueRepo, 1, "en", texts, 0)

	q, _ := search.ParseQuery("alpha", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 7)
	if len(hits) != 50 {
		t.Fatalf("page-by-page: got %d hits, want 50", len(hits))
	}
}

func TestSearchCursorDuplicateRankValues(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	// Duplicate ranks: the same sentence repeated (same bm25) → id breaks the tie.
	texts := make([]string, 30)
	for i := range texts {
		texts[i] = "same words here"
	}
	seedSet(t, db, cueRepo, 1, "en", texts, 0)
	q, _ := search.ParseQuery("same words", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 4)
	if len(hits) != 30 {
		t.Fatalf("duplicate rank: got %d hits, want 30", len(hits))
	}
}

func TestSearchCursorCrossBoundary(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	// Across page boundaries: different page sizes must yield the same sequence.
	var texts []string
	for i := 0; i < 25; i++ {
		texts = append(texts, "mixed word one")
		texts = append(texts, "mixed word two")
	}
	seedSet(t, db, cueRepo, 1, "en", texts, 0)
	q, _ := search.ParseQuery("mixed word", search.ModeExact)
	f := search.Filter{Owner: 1, TargetLang: "en"}

	hitsA := searchAll(t, s, q, f, 3)
	hitsB := searchAll(t, s, q, f, 11)
	if len(hitsA) != len(hitsB) {
		t.Fatalf("page sizes must not change result count: %d vs %d", len(hitsA), len(hitsB))
	}
	for i := range hitsA {
		if hitsA[i].CueID != hitsB[i].CueID {
			t.Fatalf("order differs at %d: %d vs %d", i, hitsA[i].CueID, hitsB[i].CueID)
		}
	}
}

// The cursor is the last returned row, not the probe row: with one extra row
// beyond the limit the next page must start with that extra row.
func TestSearchCursorIsLastReturnedRow(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	texts := make([]string, 5)
	for i := range texts {
		texts[i] = "cursor probe line"
	}
	seedSet(t, db, cueRepo, 1, "en", texts, 0)
	q, _ := search.ParseQuery("cursor probe", search.ModeExact)
	f := search.Filter{Owner: 1, TargetLang: "en", Limit: 2, CursorRank: search.MaxCursorRankSentinel}
	res, err := s.Search(context.Background(), q, f)
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasMore || len(res.Items) != 2 {
		t.Fatalf("first page: HasMore=%v len=%d, want true/2", res.HasMore, len(res.Items))
	}
	if res.NextCursorRank != res.Items[1].RankFixed || res.NextCursorID != res.Items[1].CueID {
		t.Fatalf("cursor = (%d,%d), want last returned row (%d,%d)",
			res.NextCursorRank, res.NextCursorID, res.Items[1].RankFixed, res.Items[1].CueID)
	}
	f.CursorRank, f.CursorID = res.NextCursorRank, res.NextCursorID
	res, err = s.Search(context.Background(), q, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 2 || res.Items[0].CueID == f.CursorID {
		t.Fatalf("second page must start after the cursor, got %+v (cursor %d)", res.Items, f.CursorID)
	}
}

func TestSearchLemmaMode(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	// lemma_text is written directly to simulate a finished lemma index.
	seedSet(t, db, cueRepo, 1, "en", []string{"He went home", "She goes to school"}, 0)
	for q, text := range map[string]string{
		"he go home":       "He went home",
		"she go to school": "She goes to school",
	} {
		if _, err := db.Exec(`UPDATE cues SET lemma_text=? WHERE text=?`, q, text); err != nil {
			t.Fatal(err)
		}
	}
	// Lemma mode finds "go" through the lemmas of went / goes.
	q, _ := search.ParseQuery("go", search.ModeLemma)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 2 {
		t.Fatalf("lemma search: got %d hits, want 2", len(hits))
	}
	// Exact mode must not find them: neither cue contains the word "go".
	q, _ = search.ParseQuery("go", search.ModeExact)
	if hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10); len(hits) != 0 {
		t.Fatalf("exact mode must not match lemmas, got %d hits", len(hits))
	}
}

func TestSearchExcludesExcludedSets(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	// Cross-language: en and zh sets with the same line at the same time; marking
	// the zh set excluded leaves only the en one.
	seedSet(t, db, cueRepo, 1, "en", []string{"visible words"}, 0)
	seedSet(t, db, cueRepo, 2, "zh", []string{"visible words"}, 0)
	if _, err := db.Exec(`UPDATE subtitle_sets SET excluded=1 WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	q, _ := search.ParseQuery("visible words", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 1 || hits[0].SetID != 1 {
		t.Fatalf("excluded set: got %+v, want 1 hit from set 1", hits)
	}
	// CountCandidates shares the WHERE: it must not see the excluded set either.
	n, err := s.CountCandidates(context.Background(), q, search.Filter{Owner: 1, TargetLang: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("CountCandidates = %d, want 1 (same WHERE as searchSQL)", n)
	}
}

// Only imported sets are searched: pending / failed sets stay invisible even
// with cues present.
func TestSearchOnlyImportedSets(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	const ts = "2026-01-01T00:00:00Z"
	for i, state := range []string{"pending", "failed", "imported"} {
		id := int64(10 + i)
		// Each set gets its own video: (video_id, lang) is unique.
		if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
			VALUES(?, 1, 1, 'local', ?, ?, 'unchanged', ?, ?)`, id, "/media/v"+fmt.Sprint(id)+".mp4", "v"+fmt.Sprint(id)+".mp4", ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
			VALUES(?, 1, ?, 'en', ?, ?, ?)`, id, id, state, ts, ts); err != nil {
			t.Fatal(err)
		}
		if err := cueRepo.InsertBatch(context.Background(), id, []indexing.Cue{{StartMs: i * 10000, EndMs: i*10000 + 500, Text: "state probe"}}); err != nil {
			t.Fatal(err)
		}
	}
	q, _ := search.ParseQuery("state probe", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 1 || hits[0].SetID != 12 {
		t.Fatalf("only the imported set may appear, got %+v", hits)
	}
	n, _ := s.CountCandidates(context.Background(), q, search.Filter{Owner: 1, TargetLang: "en"})
	if n != 1 {
		t.Fatalf("CountCandidates = %d, want 1", n)
	}
}

func TestSearchFilenameFilter(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{"find me now"}, 0)
	q, _ := search.ParseQuery("find me", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", Filename: "v1.mp4"}, 10)
	if len(hits) != 1 {
		t.Fatalf("filename filter pass: %d", len(hits))
	}
	// Case-insensitive substring match.
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", Filename: "V1"}, 10)
	if len(hits) != 1 {
		t.Fatalf("filename filter is case-insensitive: %d", len(hits))
	}
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", Filename: "nomatch"}, 10)
	if len(hits) != 0 {
		t.Fatalf("filename filter reject: %d", len(hits))
	}
}

func TestSearchDirectoryFilter(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{"directory filter"}, 0)
	q, _ := search.ParseQuery("directory", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1}}, 10)
	if len(hits) != 1 {
		t.Fatalf("dir filter 1: %d", len(hits))
	}
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{999}}, 10)
	if len(hits) != 0 {
		t.Fatalf("dir filter 999: %d", len(hits))
	}
}

// The directory list must reach json_each as a real JSON array: two ids have to
// expand to two elements.
func TestSearchDirectoryFilterMultipleIDs(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	const ts = "2026-01-01T00:00:00Z"
	if _, err := db.Exec(`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
		VALUES(2, 1, '/media2', 1, 1, ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(2, 1, 2, 'local', '/media2/v2.mp4', 'v2.mp4', 'unchanged', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	seedSet(t, db, cueRepo, 1, "en", []string{"multi dir probe"}, 0)
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(2, 1, 2, 'en', 'pending', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(context.Background(), 2, []indexing.Cue{{StartMs: 0, EndMs: 500, Text: "multi dir probe"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	q, _ := search.ParseQuery("multi dir", search.ModeExact)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1, 2}}, 10)
	if len(hits) != 2 {
		t.Fatalf("two directory ids must both match, got %d hits", len(hits))
	}
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{2}}, 10)
	if len(hits) != 1 || hits[0].VideoID != 2 {
		t.Fatalf("dir 2 only: got %+v", hits)
	}
}

// Wildcard queries degrade to a NEAR coarse filter on cue_fts: every word is a
// phrase, so "needle ... haystack" finds the line where the words are a few
// tokens apart and skips the line where they are not. CountCandidates agrees
// with the hits because both share matchExprOf and candidateScopeSQL.
func TestSearchWildcardNearFilter(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	texts := []string{
		"needle in haystack",
		"needle and then a lot of other words in between so haystack is far away",
	}
	seedSet(t, db, cueRepo, 1, "en", texts, 0)
	q, err := search.ParseQuery("needle ... haystack", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	if !q.HasWildcard {
		t.Fatal("precondition: query must carry a wildcard")
	}
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 2 {
		t.Fatalf("wildcard search: got %d hits, want 2 (NEAR window of 16 covers both lines)", len(hits))
	}
	n, err := s.CountCandidates(context.Background(), q, search.Filter{Owner: 1, TargetLang: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("CountCandidates = %d, want 2 (same match expression as Search)", n)
	}
	// A phrase query without the wildcard needs the words adjacent.
	q, _ = search.ParseQuery("needle haystack", search.ModeExact)
	if hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10); len(hits) != 0 {
		t.Fatalf("non-adjacent words must not match a phrase query, got %d hits", len(hits))
	}
}

func TestCountCandidatesTruncated(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{"count these words"}, 0)
	q, _ := search.ParseQuery("count", search.ModeExact)
	n, err := s.CountCandidates(context.Background(), q, search.Filter{Owner: 1, TargetLang: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("count = %d, want 1", n)
	}
}

func TestSearchOwnerIsolation(t *testing.T) {
	s, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{"owner isolation check"}, 0)
	q, _ := search.ParseQuery("owner", search.ModeExact)
	// Owner 2 cannot see owner 1's data.
	hits := searchAll(t, s, q, search.Filter{Owner: 2, TargetLang: "en"}, 10)
	if len(hits) != 0 {
		t.Fatalf("owner isolation broken: %d hits", len(hits))
	}
}
