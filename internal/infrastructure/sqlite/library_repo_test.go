// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

func newDirectory(path string) *library.MediaDirectory {
	return &library.MediaDirectory{
		OwnerID: 1, Path: library.MediaPath(path), Alias: "lib", Enabled: true, IndexScope: true,
		CreatedAt: subRepoTS, UpdatedAt: subRepoTS,
	}
}

func newVideo(dirID *int64, filename string) *library.Video {
	return &library.Video{
		OwnerID: 1, DirectoryID: dirID, Source: library.SourceLocal,
		Path: library.MediaPath("/media/" + filename), Filename: filename,
		State: library.VideoUnchanged, CreatedAt: subRepoTS, UpdatedAt: subRepoTS,
	}
}

// Directory: Create fills the ID and normalizes the path; Get / FindByPath
// round-trip the nullable hint / alias and the booleans; List adds the derived
// counts; Update writes the editable columns; the (owner, path) unique index is
// ErrConflict; another owner sees nothing.
func TestMediaDirectoryRepositoryRoundTrip(t *testing.T) {
	_, _, db := searchFixture(t)
	repo := NewMediaDirectoryRepository(db)
	ctx := context.Background()

	// Directory 1 (no alias, no hint) already exists from searchFixture.
	d := newDirectory("/media/other/")
	d.HostPathHint = "/nas/other"
	if err := repo.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	if d.ID == 0 {
		t.Fatal("Create must backfill ID")
	}
	got, err := repo.Get(ctx, 1, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The trailing slash is normalized away on write.
	if got.Path != library.MediaPath("/media/other") || got.HostPathHint != "/nas/other" || got.Alias != "lib" ||
		!got.Enabled || !got.IndexScope {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	byPath, err := repo.FindByPath(ctx, 1, "/media/other")
	if err != nil || byPath.ID != d.ID {
		t.Fatalf("FindByPath = %+v (%v), want dir %d", byPath, err, d.ID)
	}
	// The lookup normalizes too.
	if byPath, _ := repo.FindByPath(ctx, 1, "/media/other/"); byPath == nil || byPath.ID != d.ID {
		t.Fatalf("FindByPath must normalize the path, got %+v", byPath)
	}
	if _, err := repo.FindByPath(ctx, 1, "/nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing path: err = %v, want ErrNotFound", err)
	}
	if _, err := repo.Get(ctx, 2, d.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner: err = %v, want ErrNotFound", err)
	}
	// The same path twice is a conflict, not a second row.
	if err := repo.Create(ctx, newDirectory("/media/other")); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate path: err = %v, want ErrConflict", err)
	}

	// Update: disable, re-alias; Get reads it back.
	got.Enabled, got.Alias = false, "renamed"
	if err := repo.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Get(ctx, 1, d.ID); got.Enabled || got.Alias != "renamed" {
		t.Fatalf("update not applied: %+v", got)
	}

	// Derived counts: directory 1 has video 1 (from searchFixture) with one set
	// of two cues; the new directory has none.
	seedSet(t, db, NewCueRepository(db), 1, "en", []string{"one", "two"}, 0)
	list, err := repo.List(ctx, 1)
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v (%v), want 2 directories", list, err)
	}
	// (sort_order, id): both have sort_order 0, so directory 1 comes first.
	if list[0].ID != 1 || list[0].VideoCount != 1 || list[0].CueCount != 2 {
		t.Fatalf("directory 1 stats = %+v, want 1 video / 2 cues", list[0])
	}
	if list[1].ID != d.ID || list[1].VideoCount != 0 || list[1].CueCount != 0 {
		t.Fatalf("directory %d stats = %+v, want 0 / 0", d.ID, list[1])
	}
	if got, _ := repo.Get(ctx, 1, 1); got.VideoCount != 1 || got.CueCount != 2 {
		t.Fatalf("Get must carry the derived counts, got %+v", got)
	}
	// Directory 1's nullable columns are NULL in the fixture and read as "".
	if list[0].Alias != "" || list[0].HostPathHint != "" {
		t.Fatalf("NULL alias / hint must read as empty, got %+v", list[0])
	}

	// Delete isolates by owner; the real delete cascades to videos.
	if err := repo.Delete(ctx, 2, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, 1, d.ID); err != nil {
		t.Fatalf("delete by another owner must not remove the row: %v", err)
	}
	if err := repo.Delete(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, 1, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted directory must be ErrNotFound, got %v", err)
	}
	var videos int
	if err := db.QueryRow(`SELECT COUNT(*) FROM videos`).Scan(&videos); err != nil {
		t.Fatal(err)
	}
	if videos != 0 {
		t.Fatalf("deleting the directory must cascade to its videos, %d left", videos)
	}
}

// Video: Save fills the ID; Get / FindByPath / FindByFingerprint round-trip the
// nullable and pointer columns; List filters and pages by id; DeleteByDirectory
// and DeleteByID count rows and isolate by owner.
func TestVideoRepositoryRoundTrip(t *testing.T) {
	_, _, db := searchFixture(t)
	repo := NewVideoRepository(db)
	ctx := context.Background()

	dir1 := int64(1)
	v := newVideo(&dir1, "v2.mp4")
	size, mtime, dur := int64(100), int64(200), int64(300)
	v.Size, v.MtimeMs, v.DurationMs, v.Fingerprint = &size, &mtime, &dur, "fp2"
	v.Container, v.VideoCodec, v.AudioCodec = "mkv", "hevc", "aac"
	if err := repo.Save(ctx, v); err != nil {
		t.Fatal(err)
	}
	if v.ID == 0 {
		t.Fatal("Save must backfill ID")
	}
	got, err := repo.Get(ctx, 1, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size == nil || *got.Size != 100 || got.MtimeMs == nil || *got.MtimeMs != 200 ||
		got.DurationMs == nil || *got.DurationMs != 300 || got.Fingerprint != "fp2" ||
		got.Container != "mkv" || got.VideoCodec != "hevc" || got.AudioCodec != "aac" || got.Source != library.SourceLocal {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	// A video with every optional column empty reads back as nil / "".
	bare, _ := repo.Get(ctx, 1, 1)
	if bare.Size != nil || bare.MtimeMs != nil || bare.DurationMs != nil || bare.Fingerprint != "" ||
		bare.Container != "" || bare.DirectoryID == nil || *bare.DirectoryID != 1 {
		t.Fatalf("nullable columns must read as nil / empty, got %+v", bare)
	}
	if _, err := repo.Get(ctx, 2, v.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner: err = %v, want ErrNotFound", err)
	}

	byPath, err := repo.FindByPath(ctx, 1, "/media/v2.mp4")
	if err != nil || byPath.ID != v.ID {
		t.Fatalf("FindByPath = %+v (%v), want video %d", byPath, err, v.ID)
	}
	if _, err := repo.FindByPath(ctx, 1, "/media/none.mp4"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing path: err = %v, want ErrNotFound", err)
	}
	byFp, err := repo.FindByFingerprint(ctx, 1, "fp2")
	if err != nil || byFp.ID != v.ID {
		t.Fatalf("FindByFingerprint = %+v (%v), want video %d", byFp, err, v.ID)
	}
	if _, err := repo.FindByFingerprint(ctx, 1, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing fingerprint: err = %v, want ErrNotFound", err)
	}

	// Update: move to no directory, clear the probe columns; whole row back.
	got.DirectoryID, got.Size, got.DurationMs, got.State = nil, nil, nil, library.VideoChanged
	if err := repo.Save(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Get(ctx, 1, v.ID); got.DirectoryID != nil || got.Size != nil || got.DurationMs != nil || got.State != library.VideoChanged {
		t.Fatalf("update not applied: %+v", got)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM videos`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("Save on existing video must update, not insert; rows=%d", n)
	}

	// List: by directory, by source, paged by id with the cursor.
	addVideo(t, db, 3)
	if list, next, err := repo.List(ctx, 1, library.VideoQuery{}, library.Cursor{}); err != nil || len(list) != 3 || next.Value != 3 {
		t.Fatalf("List all = %+v next=%+v (%v), want 3 videos, cursor 3", list, next, err)
	}
	if list, next, err := repo.List(ctx, 1, library.VideoQuery{}, library.Cursor{Value: 1}); err != nil || len(list) != 2 || list[0].ID != 2 || next.Value != 3 {
		t.Fatalf("List after 1 = %+v next=%+v (%v), want [2 3]", list, next, err)
	}
	if list, next, err := repo.List(ctx, 1, library.VideoQuery{}, library.Cursor{Value: 3}); err != nil || len(list) != 0 || next.Value != 3 {
		t.Fatalf("List past the end = %+v next=%+v (%v), want none and the cursor unchanged", list, next, err)
	}
	if list, _, err := repo.List(ctx, 1, library.VideoQuery{DirectoryID: &dir1}, library.Cursor{}); err != nil || len(list) != 2 {
		t.Fatalf("List by directory = %+v (%v), want 2 (video %d has no directory now)", list, err, v.ID)
	}
	if list, _, err := repo.List(ctx, 1, library.VideoQuery{Source: library.SourceLocal}, library.Cursor{}); err != nil || len(list) != 3 {
		t.Fatalf("List by source local = %+v (%v), want 3", list, err)
	}
	if list, _, err := repo.List(ctx, 1, library.VideoQuery{Path: "/media/v3.mp4"}, library.Cursor{}); err != nil || len(list) != 1 || list[0].ID != 3 {
		t.Fatalf("List by path = %+v (%v), want [3]", list, err)
	}
	if list, _, err := repo.List(ctx, 2, library.VideoQuery{}, library.Cursor{}); err != nil || len(list) != 0 {
		t.Fatalf("other owner List = %+v (%v), want none", list, err)
	}

	// DeleteByID / DeleteByDirectory count and isolate by owner.
	if n, err := repo.DeleteByID(ctx, 2, 1); err != nil || n != 0 {
		t.Fatalf("delete by another owner: n=%d err=%v, want 0", n, err)
	}
	if n, err := repo.DeleteByID(ctx, 1, 1); err != nil || n != 1 {
		t.Fatalf("DeleteByID: n=%d err=%v, want 1", n, err)
	}
	// Only video 3 is still under directory 1 (v was moved out above); v itself
	// has no directory, so DeleteByDirectory must leave it alone.
	if n, err := repo.DeleteByDirectory(ctx, 1, 1); err != nil || n != 1 {
		t.Fatalf("DeleteByDirectory: n=%d err=%v, want 1", n, err)
	}
	if list, _, _ := repo.List(ctx, 1, library.VideoQuery{}, library.Cursor{}); len(list) != 1 || list[0].ID != v.ID {
		t.Fatalf("only the directory-less video must survive, got %+v", list)
	}
}

// Both repositories take their executor from the ctx: creating a directory and
// its first video inside one transaction must not deadlock on the 1-connection
// pool, and a failure rolls both back.
func TestLibraryRepositoriesInsideTransaction(t *testing.T) {
	_, _, db := searchFixture(t)
	dirs := NewMediaDirectoryRepository(db)
	videos := NewVideoRepository(db)
	tx := NewTxManager(db)
	ctx := context.Background()

	var created *library.MediaDirectory
	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		created = newDirectory("/media/tx")
		if err := dirs.Create(tctx, created); err != nil {
			return err
		}
		// Read inside the same transaction sees the uncommitted row.
		if _, err := dirs.Get(tctx, 1, created.ID); err != nil {
			return err
		}
		return videos.Save(tctx, newVideo(&created.ID, "tx.mp4"))
	})
	if err != nil {
		t.Fatal(err)
	}
	if list, _, _ := videos.List(ctx, 1, library.VideoQuery{}, library.Cursor{}); len(list) != 2 {
		t.Fatalf("committed video missing: %+v", list)
	}

	err = tx.WithTx(ctx, func(tctx domain.Context) error {
		d := newDirectory("/media/tx2")
		if err := dirs.Create(tctx, d); err != nil {
			return err
		}
		if err := videos.Save(tctx, newVideo(&d.ID, "tx2.mp4")); err != nil {
			return err
		}
		return errors.New("abort")
	})
	if err == nil {
		t.Fatal("WithTx must propagate the error")
	}
	if _, err := dirs.FindByPath(ctx, 1, "/media/tx2"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("rollback must remove the directory, got err %v", err)
	}
	if list, _, _ := videos.List(ctx, 1, library.VideoQuery{}, library.Cursor{}); len(list) != 2 {
		t.Fatalf("rollback must remove the video, got %+v", list)
	}
}
