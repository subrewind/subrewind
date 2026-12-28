// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

const subRepoTS = "2026-01-01T00:00:00Z"

func intPtr(n int64) *int64 { return &n }

func intPtrInt(n int) *int { return &n }

func newCandidate(videoID int64, lang string, size *int64) *library.SubtitleCandidate {
	return &library.SubtitleCandidate{
		OwnerID: 1, VideoID: videoID, Lang: lang, Kind: library.TrackKindExternal,
		Path:   library.MediaPath(fmt.Sprintf("/media/v%d.%s.srt", videoID, lang)),
		Format: "srt", Title: "", Size: size, MtimeMs: intPtr(1000),
		CreatedAt: subRepoTS, UpdatedAt: subRepoTS,
	}
}

// addVideo adds a local video under directory 1 (searchFixture only creates video 1).
func addVideo(t *testing.T, db *sql.DB, id int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(?, 1, 1, 'local', ?, ?, 'unchanged', '2026', '2026')`, id, "/media/v"+fmt.Sprint(id)+".mp4", "v"+fmt.Sprint(id)+".mp4"); err != nil {
		t.Fatal(err)
	}
}

func newSet(videoID int64, lang string, source *int64, state library.ImportState) *library.SubtitleSet {
	return &library.SubtitleSet{
		OwnerID: 1, VideoID: videoID, Lang: lang, SourceCandidateID: source,
		ImportState: state, CreatedAt: subRepoTS, UpdatedAt: subRepoTS,
	}
}

// Candidates: Save fills the ID, Get / ListByVideo round-trip the nullable and
// pointer columns, Save updates the whole row, absent → ErrNotFound.
func TestSubtitleCandidateRepositoryRoundTrip(t *testing.T) {
	_, _, db := searchFixture(t)
	repo := NewSubtitleCandidateRepository(db)
	ctx := context.Background()

	c := newCandidate(1, "en", intPtr(42))
	if err := repo.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	if c.ID == 0 {
		t.Fatal("Save must backfill ID")
	}
	embedded := newCandidate(1, "", nil)
	embedded.Kind, embedded.Path, embedded.StreamIndex, embedded.MtimeMs = library.TrackKindEmbedded, "", intPtrInt(2), nil
	if err := repo.Save(ctx, embedded); err != nil {
		t.Fatal(err)
	}

	got, err := repo.Get(ctx, 1, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.VideoID != 1 || got.Lang != "en" || got.Kind != library.TrackKindExternal ||
		got.Size == nil || *got.Size != 42 || got.MtimeMs == nil || *got.MtimeMs != 1000 || got.StreamIndex != nil {
		t.Fatalf("candidate round trip mismatch: %+v", got)
	}
	got, err = repo.Get(ctx, 1, embedded.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lang != "" || got.Size != nil || got.MtimeMs != nil || got.StreamIndex == nil || *got.StreamIndex != 2 {
		t.Fatalf("embedded candidate nullable columns mismatch: %+v", got)
	}
	// Another owner cannot see it.
	if _, err := repo.Get(ctx, 2, c.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner must get ErrNotFound, got %v", err)
	}

	// Update: source_changed set + size written, whole row written back.
	c.SourceChanged = true
	c.Size = intPtr(43)
	if err := repo.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, _ = repo.Get(ctx, 1, c.ID)
	if !got.SourceChanged || *got.Size != 43 {
		t.Fatalf("update not applied: %+v", got)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM subtitle_candidates`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("Save on existing candidate must update, not insert; rows=%d", n)
	}

	addVideo(t, db, 2)
	other := newCandidate(2, "en", nil)
	if err := repo.Save(ctx, other); err != nil {
		t.Fatal(err)
	}
	list, err := repo.ListByVideo(ctx, 1, 1)
	if err != nil || len(list) != 2 || list[0].ID != c.ID || list[1].ID != embedded.ID {
		t.Fatalf("ListByVideo = %+v (%v), want the two candidates of video 1 by id", list, err)
	}

	// Delete / DeleteByVideo isolate by owner.
	if err := repo.Delete(ctx, 2, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, 1, c.ID); err != nil {
		t.Fatalf("delete by another owner must not remove the row: %v", err)
	}
	if err := repo.Delete(ctx, 1, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, 1, c.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted candidate must be ErrNotFound, got %v", err)
	}
	if err := repo.DeleteByVideo(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	if list, _ := repo.ListByVideo(ctx, 1, 1); len(list) != 0 {
		t.Fatalf("DeleteByVideo left %d candidates", len(list))
	}
	if list, _ := repo.ListByVideo(ctx, 1, 2); len(list) != 1 {
		t.Fatalf("DeleteByVideo must not touch other videos, got %d", len(list))
	}
}

// Sets: Save fills the ID, Get / ListByVideo round-trip the boolean columns, the
// nullable origin and the import state, ListPendingImport lists pending only.
func TestSubtitleSetRepositoryRoundTrip(t *testing.T) {
	_, _, db := searchFixture(t)
	re := NewSubtitleSetRepository(db)
	ctx := context.Background()

	// The set's source candidate must exist (FK source_candidate_id → subtitle_candidates).
	cand := newCandidate(1, "en", nil)
	if err := NewSubtitleCandidateRepository(db).Save(ctx, cand); err != nil {
		t.Fatal(err)
	}
	pending := newSet(1, "en", &cand.ID, library.ImportPending)
	if err := re.Save(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if pending.ID == 0 {
		t.Fatal("Save must backfill ID")
	}
	failed := newSet(1, "zh", nil, library.ImportFailed)
	failed.OffsetMs, failed.Excluded = -500, true
	failed.ImportError = "boom"
	// The display attributes of an online-captured track (schema v3) ride along
	// on insert and on update.
	failed.Label, failed.AutoGenerated, failed.SourceLang = "自动生成", true, "ai-zh"
	if err := re.Save(ctx, failed); err != nil {
		t.Fatal(err)
	}
	imported := newSet(1, "und", nil, library.ImportImported)
	imported.IsDefault, imported.ImportedAt = true, subRepoTS
	if err := re.Save(ctx, imported); err != nil {
		t.Fatal(err)
	}

	got, err := re.Get(ctx, 1, failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lang != "zh" || got.SourceCandidateID != nil || got.OffsetMs != -500 || !got.Excluded ||
		got.ImportState != library.ImportFailed || got.ImportError != "boom" || got.ImportedAt != "" || got.IsDefault {
		t.Fatalf("set round trip mismatch: %+v", got)
	}
	if got.Label != "自动生成" || !got.AutoGenerated || got.SourceLang != "ai-zh" {
		t.Fatalf("online track attributes lost on insert: %+v", got)
	}
	got, _ = re.Get(ctx, 1, pending.ID)
	if got.SourceCandidateID == nil || *got.SourceCandidateID != cand.ID {
		t.Fatalf("source_candidate_id lost: %+v", got)
	}
	// A set saved without the attributes reads back as the zero values: the
	// NULL columns (label, source_lang) map to "", auto_generated to false.
	if got.Label != "" || got.AutoGenerated || got.SourceLang != "" {
		t.Fatalf("a local set must read back without online attributes: %+v", got)
	}
	got, _ = re.Get(ctx, 1, imported.ID)
	if !got.IsDefault || got.ImportedAt != subRepoTS || got.ImportState != library.ImportImported {
		t.Fatalf("imported set mismatch: %+v", got)
	}
	if _, err := re.Get(ctx, 2, pending.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner must get ErrNotFound, got %v", err)
	}

	// Update: pending → imported, whole row written back, including the three
	// new columns (set here for the first time and cleared again below).
	pending.ImportState, pending.ImportedAt = library.ImportImported, subRepoTS
	pending.Label, pending.AutoGenerated, pending.SourceLang = "English (auto)", true, "en-US"
	if err := re.Save(ctx, pending); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM subtitle_sets`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("Save on existing set must update, not insert; rows=%d", n)
	}
	got, _ = re.Get(ctx, 1, pending.ID)
	if got.ImportState != library.ImportImported || got.ImportedAt != subRepoTS {
		t.Fatalf("state update not applied: %+v", got)
	}
	if got.Label != "English (auto)" || !got.AutoGenerated || got.SourceLang != "en-US" {
		t.Fatalf("online track attributes lost on update: %+v", got)
	}
	// Clearing them on update must write NULL / 0, not keep the old values.
	pending.Label, pending.AutoGenerated, pending.SourceLang = "", false, ""
	if err := re.Save(ctx, pending); err != nil {
		t.Fatal(err)
	}
	var label, sourceLang sql.NullString
	var auto int
	if err := db.QueryRow(`SELECT label, auto_generated, source_lang FROM subtitle_sets WHERE id = ?`, pending.ID).
		Scan(&label, &auto, &sourceLang); err != nil {
		t.Fatal(err)
	}
	if label.Valid || sourceLang.Valid || auto != 0 {
		t.Fatalf("cleared attributes must be NULL / 0 / NULL, got label=%v auto=%d source_lang=%v", label, auto, sourceLang)
	}
	got, _ = re.Get(ctx, 1, pending.ID)
	if got.Label != "" || got.AutoGenerated || got.SourceLang != "" {
		t.Fatalf("cleared attributes still read back: %+v", got)
	}

	// Another owner's pending set is not listed.
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(2,'u2','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	other := newSet(1, "ja", nil, library.ImportPending)
	other.OwnerID = 2
	if err := re.Save(ctx, other); err != nil {
		t.Fatal(err)
	}
	pend, err := re.ListPendingImport(ctx, 1)
	if err != nil || len(pend) != 0 {
		t.Fatalf("ListPendingImport(owner 1) = %+v (%v), want none", pend, err)
	}
	pend, err = re.ListPendingImport(ctx, 2)
	if err != nil || len(pend) != 1 || pend[0].ID != other.ID {
		t.Fatalf("ListPendingImport(owner 2) = %+v (%v), want [%d]", pend, err, other.ID)
	}

	list, err := re.ListByVideo(ctx, 1, 1)
	if err != nil || len(list) != 3 || list[0].ID != pending.ID || list[2].ID != imported.ID {
		t.Fatalf("ListByVideo = %+v (%v), want 3 sets by id", list, err)
	}

	if err := re.Delete(ctx, 1, pending.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := re.Get(ctx, 1, pending.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted set must be ErrNotFound, got %v", err)
	}
	if err := re.DeleteByVideo(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	if list, _ := re.ListByVideo(ctx, 1, 1); len(list) != 0 {
		t.Fatalf("DeleteByVideo left %d sets", len(list))
	}
}

// Deleting a candidate sets the set's source_candidate_id to NULL (FK SET NULL);
// the set and its cues stay.
func TestDeletingCandidateKeepsSetAndCues(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	candRepo := NewSubtitleCandidateRepository(db)
	setRepo := NewSubtitleSetRepository(db)
	ctx := context.Background()

	c := newCandidate(1, "en", intPtr(1))
	if err := candRepo.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	seedSet(t, db, cueRepo, 1, "en", []string{"keep me"}, 0)
	if _, err := db.Exec(`UPDATE subtitle_sets SET source_candidate_id=? WHERE id=1`, c.ID); err != nil {
		t.Fatal(err)
	}

	if err := candRepo.Delete(ctx, 1, c.ID); err != nil {
		t.Fatal(err)
	}
	set, err := setRepo.Get(ctx, 1, 1)
	if err != nil {
		t.Fatalf("set must survive candidate deletion: %v", err)
	}
	if set.SourceCandidateID != nil {
		t.Fatalf("source_candidate_id must be SET NULL, got %d", *set.SourceCandidateID)
	}
	cues, err := cueRepo.ListBySet(ctx, 1)
	if err != nil || len(cues) != 1 {
		t.Fatalf("cues must survive candidate deletion, got %d (%v)", len(cues), err)
	}
}

// Deleting a set cascades to its cues (FTS included); deleting the video cascades
// to candidates and sets.
func TestDeletingSetCascadesCues(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	candRepo := NewSubtitleCandidateRepository(db)
	setRepo := NewSubtitleSetRepository(db)
	ctx := context.Background()

	c := newCandidate(1, "en", nil)
	if err := candRepo.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	seedSet(t, db, cueRepo, 1, "en", []string{"gone soon"}, 0)
	if ftsCount(t, db, "cue_fts", "gone") != 1 {
		t.Fatal("precondition: cue indexed")
	}
	if err := setRepo.Delete(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	if n, _ := cueRepo.CountBySet(ctx, 1); n != 0 {
		t.Fatalf("cues must cascade on set deletion, got %d", n)
	}
	if ftsCount(t, db, "cue_fts", "gone") != 0 {
		t.Fatal("FTS rows must cascade on set deletion")
	}
	if list, _ := candRepo.ListByVideo(ctx, 1, 1); len(list) != 1 {
		t.Fatalf("deleting a set must not delete candidates, got %d", len(list))
	}

	if _, err := db.Exec(`DELETE FROM videos WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if list, _ := candRepo.ListByVideo(ctx, 1, 1); len(list) != 0 {
		t.Fatal("video deletion must cascade to candidates")
	}
	var sets int
	if err := db.QueryRow(`SELECT COUNT(*) FROM subtitle_sets`).Scan(&sets); err != nil {
		t.Fatal(err)
	}
	if sets != 0 {
		t.Fatalf("video deletion must cascade to sets, got %d", sets)
	}
}

// FindByVideoLang hits by the unique key; another owner and a missing language
// are ErrNotFound. An insert hitting the (video_id, lang) unique index yields
// domain.ErrConflict — the collection use case recognizes the loser of a
// concurrent create by it.
func TestSubtitleSetRepositoryFindByVideoLangAndConflict(t *testing.T) {
	_, _, db := searchFixture(t)
	repo := NewSubtitleSetRepository(db)
	ctx := context.Background()

	local := newSet(1, "en", nil, library.ImportImported)
	if err := repo.Save(ctx, local); err != nil {
		t.Fatal(err)
	}
	got, err := repo.FindByVideoLang(ctx, 1, 1, "en")
	if err != nil {
		t.Fatalf("FindByVideoLang: %v", err)
	}
	if got.ID != local.ID || got.Lang != "en" || got.ImportState != library.ImportImported {
		t.Errorf("FindByVideoLang = %+v, want set %d", got, local.ID)
	}
	if _, err := repo.FindByVideoLang(ctx, 1, 1, "ja"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing lang: err = %v, want ErrNotFound", err)
	}
	if _, err := repo.FindByVideoLang(ctx, 2, 1, "en"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other owner: err = %v, want ErrNotFound", err)
	}

	dup := newSet(1, "en", nil, library.ImportPending)
	if err := repo.Save(ctx, dup); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("duplicate (video, lang): err = %v, want ErrConflict", err)
	}
	// A foreign key violation is a different class and must not be masked as
	// ErrConflict: a set on a video that does not exist is a real error.
	if err := repo.Save(ctx, newSet(999, "de", nil, library.ImportPending)); err == nil || errors.Is(err, domain.ErrConflict) {
		t.Errorf("FK violation: err = %v, want a non-ErrConflict error", err)
	}
}

// The "at most one default set per video" invariant is the database's (partial
// unique index subtitle_sets_default): a second default set for the same video
// is rejected as ErrConflict, which is what MakeSoleDefault's write-back relies on.
func TestSubtitleSetDefaultUniqueIndex(t *testing.T) {
	_, _, db := searchFixture(t)
	repo := NewSubtitleSetRepository(db)
	ctx := context.Background()

	first := newSet(1, "en", nil, library.ImportImported)
	first.IsDefault = true
	if err := repo.Save(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := newSet(1, "zh", nil, library.ImportImported)
	second.IsDefault = true
	if err := repo.Save(ctx, second); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second default set: err = %v, want ErrConflict", err)
	}
	// Demote the first through the aggregate, persist, then the second goes in.
	if !first.ClearDefault(subRepoTS) {
		t.Fatal("ClearDefault must report a change")
	}
	if err := repo.Save(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, second); err != nil {
		t.Fatalf("after demoting the first, the second default must be accepted: %v", err)
	}
}
