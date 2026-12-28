// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/online"
)

// onlineFixture opens a database, migrates it to the latest version and seeds
// owner 1 / owner 2 (foreign keys need them). No video is seeded: an online
// video's Save has to create the videos row itself, and a pre-existing row would
// hide whether it does.
func onlineFixture(t *testing.T) (*OnlineRepository, TxManager, *sql.DB) {
	t.Helper()
	db, err := Open(t.TempDir() + "/online.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u1','h','2026','2026')`,
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(2,'u2','h','2026','2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return NewOnlineRepository(db), NewTxManager(db), db
}

func newOnlineVideo(t *testing.T, owner domain.OwnerID, platform, platformID string, part int, title string) online.Video {
	t.Helper()
	v, err := online.NewVideo(owner, platform, platformID, part,
		"https://www.bilibili.com/video/"+platformID+"?p="+string(rune('0'+part)), title)
	if err != nil {
		t.Fatalf("NewVideo: %v", err)
	}
	return v
}

// assertOnlineRows checks that the two rows agree with the aggregate: the videos
// row has the online shape (source / no directory / no path / state / filename =
// title), the online_videos row carries the platform identity. The tables are
// queried directly — the repository's read methods may be wrong together with
// its write methods, the tables are the truth.
func assertOnlineRows(t *testing.T, db *sql.DB, v online.Video) {
	t.Helper()
	var (
		source, filename, state string
		dirID                   sql.NullInt64
		path                    sql.NullString
	)
	err := db.QueryRow(`SELECT source, directory_id, path, filename, state FROM videos WHERE id=?`, v.ID).
		Scan(&source, &dirID, &path, &filename, &state)
	if err != nil {
		t.Fatalf("videos row %d: %v", v.ID, err)
	}
	if source != "online" || dirID.Valid || path.Valid || filename != v.Title || state != "added" {
		t.Errorf("videos row %d = source %q dir %v path %v filename %q state %q, want online/NULL/NULL/title/added",
			v.ID, source, dirID, path, filename, state)
	}
	var (
		owner                                         int64
		platform, platformID, pageURL, title, created string
		part                                          int
	)
	err = db.QueryRow(`SELECT owner_id, platform, platform_video_id, part, page_url, title, created_at FROM online_videos WHERE video_id=?`, v.ID).
		Scan(&owner, &platform, &platformID, &part, &pageURL, &title, &created)
	if err != nil {
		t.Fatalf("online_videos row for video %d: %v", v.ID, err)
	}
	if owner != int64(v.OwnerID) || platform != v.Platform || platformID != v.PlatformVideoID || part != v.Part ||
		pageURL != v.PageURL || title != v.Title || created == "" {
		t.Errorf("online_videos row = owner %d %s %s p%d %q %q created %q, want %+v",
			owner, platform, platformID, part, pageURL, title, created, v)
	}
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Save on a new aggregate: one row in each table, the right shape, id and
// timestamps backfilled; GetByID / FindByIdentity / List read the full
// aggregate back.
func TestOnlineRepositorySaveInsertsBothRows(t *testing.T) {
	repo, _, db := onlineFixture(t)
	ctx := context.Background()

	v := newOnlineVideo(t, 1, "bilibili", "BV1", 1, "episode one")
	if err := repo.Save(ctx, &v); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if v.ID == 0 {
		t.Fatal("Save must backfill ID")
	}
	if v.CreatedAt == "" || v.UpdatedAt == "" {
		t.Fatalf("Save must stamp timestamps, got %q / %q", v.CreatedAt, v.UpdatedAt)
	}
	assertOnlineRows(t, db, v)
	if countRows(t, db, "videos") != 1 || countRows(t, db, "online_videos") != 1 {
		t.Fatalf("rows: videos=%d online_videos=%d, want 1/1", countRows(t, db, "videos"), countRows(t, db, "online_videos"))
	}

	got, err := repo.GetByID(ctx, 1, v.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got != v {
		t.Fatalf("GetByID = %+v, want %+v", got, v)
	}
	found, ok, err := repo.FindByIdentity(ctx, 1, "bilibili", "BV1", 1)
	if err != nil || !ok || found != v {
		t.Fatalf("FindByIdentity = %+v ok=%v err=%v, want the saved video", found, ok, err)
	}

	// Second entry: another part of the same video is a different identity; List
	// is by ascending id and isolated per owner.
	v2 := newOnlineVideo(t, 1, "bilibili", "BV1", 2, "episode two")
	if err := repo.Save(ctx, &v2); err != nil {
		t.Fatal(err)
	}
	other := newOnlineVideo(t, 2, "youtube", "dQw4w9WgXcQ", 1, "owner 2's video")
	if err := repo.Save(ctx, &other); err != nil {
		t.Fatal(err)
	}
	list, err := repo.List(ctx, 1)
	if err != nil || len(list) != 2 || list[0] != v || list[1] != v2 {
		t.Fatalf("List(owner 1) = %+v (%v), want [v v2] by id", list, err)
	}
	if list, err := repo.List(ctx, 2); err != nil || len(list) != 1 || list[0] != other {
		t.Fatalf("List(owner 2) = %+v (%v), want only other", list, err)
	}
	// Not found: false by identity; ErrNotFound by id, also across owners.
	if _, ok, err := repo.FindByIdentity(ctx, 1, "bilibili", "BV1", 3); err != nil || ok {
		t.Fatalf("missing identity: ok=%v err=%v, want false/nil", ok, err)
	}
	if _, ok, err := repo.FindByIdentity(ctx, 2, "bilibili", "BV1", 1); err != nil || ok {
		t.Fatalf("other owner's identity: ok=%v err=%v, want false/nil", ok, err)
	}
	if _, err := repo.GetByID(ctx, 2, v.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner GetByID = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetByID(ctx, 1, 9999); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing GetByID = %v, want ErrNotFound", err)
	}
}

// Save on an existing aggregate: only the two title columns change
// (videos.filename, online_videos.title); nothing else moves, no row is added.
func TestOnlineRepositorySaveUpdatesTitleOnly(t *testing.T) {
	repo, _, db := onlineFixture(t)
	ctx := context.Background()

	v := newOnlineVideo(t, 1, "youtube", "abc", 1, "old title")
	if err := repo.Save(ctx, &v); err != nil {
		t.Fatal(err)
	}
	var created string
	if err := db.QueryRow(`SELECT created_at FROM online_videos WHERE video_id=?`, v.ID).Scan(&created); err != nil {
		t.Fatal(err)
	}
	// The capture use case's shape: identity unchanged, title from the platform.
	if err := v.Rename("  new title  "); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, &v); err != nil {
		t.Fatalf("Save update: %v", err)
	}
	assertOnlineRows(t, db, v)
	if v.Title != "new title" {
		t.Fatalf("title = %q", v.Title)
	}
	if n := countRows(t, db, "videos"); n != 1 {
		t.Fatalf("Save on existing must update, not insert; videos=%d", n)
	}
	if n := countRows(t, db, "online_videos"); n != 1 {
		t.Fatalf("online_videos rows = %d, want 1", n)
	}
	var gotCreated string
	if err := db.QueryRow(`SELECT created_at FROM online_videos WHERE video_id=?`, v.ID).Scan(&gotCreated); err != nil {
		t.Fatal(err)
	}
	if gotCreated != created {
		t.Errorf("update must not touch created_at: %q → %q", created, gotCreated)
	}
	// Should the caller change the identity in memory (bypassing the aggregate
	// contract), the update path must not write it either: WHERE knows only id
	// and owner, SET only the title.
	v.PlatformVideoID = "tampered"
	if err := repo.Save(ctx, &v); err != nil {
		t.Fatal(err)
	}
	var pid string
	if err := db.QueryRow(`SELECT platform_video_id FROM online_videos WHERE video_id=?`, v.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if pid != "abc" {
		t.Fatalf("Save update leaked an identity change: platform_video_id=%q", pid)
	}
}

// Duplicate identity: a second aggregate (ID = 0) hits the unique index →
// domain.ErrConflict. The caller invokes Save inside a transaction, per the
// interface contract: when the conflict escapes the transaction, the videos row
// Save already inserted rolls back with it — **no half row is left**.
func TestOnlineRepositorySaveDuplicateIdentityConflicts(t *testing.T) {
	repo, tx, db := onlineFixture(t)
	ctx := context.Background()

	v := newOnlineVideo(t, 1, "bilibili", "BV1", 1, "a")
	if err := tx.WithTx(ctx, func(tctx domain.Context) error { return repo.Save(tctx, &v) }); err != nil {
		t.Fatal(err)
	}
	dup := newOnlineVideo(t, 1, "bilibili", "BV1", 1, "b")
	err := tx.WithTx(ctx, func(tctx domain.Context) error { return repo.Save(tctx, &dup) })
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate identity err = %v, want domain.ErrConflict", err)
	}
	if n := countRows(t, db, "videos"); n != 1 {
		t.Fatalf("failed insert must not leave a dangling videos row; videos=%d", n)
	}
	if n := countRows(t, db, "online_videos"); n != 1 {
		t.Fatalf("online_videos rows = %d, want 1", n)
	}
	// The caller follows FindByIdentity's result down the update path: take the
	// existing row, rename it, Save → success.
	err = tx.WithTx(ctx, func(tctx domain.Context) error {
		existing, ok, err := repo.FindByIdentity(tctx, 1, "bilibili", "BV1", 1)
		if err != nil || !ok {
			t.Fatalf("FindByIdentity ok=%v err=%v", ok, err)
		}
		if err := existing.Rename("b"); err != nil {
			t.Fatal(err)
		}
		return repo.Save(tctx, &existing)
	})
	if err != nil {
		t.Fatalf("Save after conflict: %v", err)
	}
	// The same identity under another owner does not conflict.
	other := newOnlineVideo(t, 2, "bilibili", "BV1", 1, "owner 2")
	if err := repo.Save(ctx, &other); err != nil {
		t.Fatalf("same identity under another owner must be allowed: %v", err)
	}
	if n := countRows(t, db, "online_videos"); n != 2 {
		t.Fatalf("online_videos rows = %d, want 2", n)
	}
}

// Transaction awareness: the repository opens no transaction of its own; a ctx
// carrying one is used. A failure after Save inside WithTx → both tables' writes
// roll back together. The pool has a single connection, so a repository
// bypassing ctx and hitting *sql.DB directly deadlocks here (the test hangs
// rather than fails).
func TestOnlineRepositorySaveJoinsCallerTransaction(t *testing.T) {
	repo, tx, db := onlineFixture(t)
	ctx := context.Background()

	boom := errors.New("capture failed")
	v := newOnlineVideo(t, 1, "bilibili", "BV9", 1, "rolled back")
	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		if err := repo.Save(tctx, &v); err != nil {
			return err
		}
		// Inside the transaction the row just written is visible.
		if _, ok, err := repo.FindByIdentity(tctx, 1, "bilibili", "BV9", 1); err != nil || !ok {
			t.Fatalf("inside tx FindByIdentity ok=%v err=%v, want found", ok, err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx must return fn's error, got %v", err)
	}
	if n := countRows(t, db, "videos"); n != 0 {
		t.Fatalf("videos insert must roll back with the caller's tx; rows=%d", n)
	}
	if n := countRows(t, db, "online_videos"); n != 0 {
		t.Fatalf("online_videos insert must roll back with the caller's tx; rows=%d", n)
	}
	if _, ok, _ := repo.FindByIdentity(ctx, 1, "bilibili", "BV9", 1); ok {
		t.Fatal("rolled-back video must not be visible")
	}
	// The backfilled id was a transaction-local value and the transaction is
	// gone; the caller must zero the id before reusing the aggregate. The
	// repository does not do it here (it cannot know whether the caller
	// retries) — that is the caller's job.
	v.ID = 0
	if err := tx.WithTx(ctx, func(tctx domain.Context) error { return repo.Save(tctx, &v) }); err != nil {
		t.Fatalf("committed Save: %v", err)
	}
	if n := countRows(t, db, "online_videos"); n != 1 {
		t.Fatalf("committed Save must persist; rows=%d", n)
	}
}

// DeleteByID: deletes the videos row; online_videos / subtitle_sets / cues go
// through the foreign key cascade; isolated per owner; a missing id returns nil
// (idempotent).
func TestOnlineRepositoryDeleteCascades(t *testing.T) {
	repo, _, db := onlineFixture(t)
	ctx := context.Background()
	cueRepo := NewCueRepository(db)
	setRepo := NewSubtitleSetRepository(db)

	// Precondition: foreign keys are on for this connection — otherwise the
	// cascade assertions below test "silently not deleted" rather than "deleted".
	var fk int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Fatalf("precondition: PRAGMA foreign_keys = %d, cascade assertions below would not test cascading", fk)
	}

	v := newOnlineVideo(t, 1, "bilibili", "BV1", 1, "with subtitles")
	if err := repo.Save(ctx, &v); err != nil {
		t.Fatal(err)
	}
	keep := newOnlineVideo(t, 1, "youtube", "keep", 1, "untouched")
	if err := repo.Save(ctx, &keep); err != nil {
		t.Fatal(err)
	}
	set := &library.SubtitleSet{OwnerID: 1, VideoID: v.ID, Lang: "zh", ImportState: library.ImportImported,
		CreatedAt: "2026", UpdatedAt: "2026"}
	if err := setRepo.Save(ctx, set); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(ctx, set.ID, []indexing.Cue{{StartMs: 0, EndMs: 1000, Text: "cascade me"}}); err != nil {
		t.Fatal(err)
	}
	// The kept video has its own set and cue too: the cascade must remove only
	// the deleted video's, never anybody else's.
	keepSet := &library.SubtitleSet{OwnerID: 1, VideoID: keep.ID, Lang: "en", ImportState: library.ImportImported,
		CreatedAt: "2026", UpdatedAt: "2026"}
	if err := setRepo.Save(ctx, keepSet); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(ctx, keepSet.ID, []indexing.Cue{{StartMs: 0, EndMs: 1000, Text: "keep me"}}); err != nil {
		t.Fatal(err)
	}
	if n, _ := cueRepo.CountBySet(ctx, set.ID); n != 1 {
		t.Fatalf("precondition: cue seeded, got %d", n)
	}

	// Another owner cannot delete it.
	if err := repo.DeleteByID(ctx, 2, v.ID); err != nil {
		t.Fatalf("other owner's delete must be a no-op nil, got %v", err)
	}
	if _, err := repo.GetByID(ctx, 1, v.ID); err != nil {
		t.Fatalf("other owner's delete must not remove the video: %v", err)
	}

	if err := repo.DeleteByID(ctx, 1, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetByID(ctx, 1, v.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted video must be ErrNotFound, got %v", err)
	}
	// online_videos / subtitle_sets keep exactly the kept video's row; cues
	// keep exactly the kept video's cue.
	for _, table := range []string{"online_videos", "subtitle_sets", "cues"} {
		if n := countRows(t, db, table); n != 1 {
			t.Errorf("%s rows = %d, want 1 (only the kept video)", table, n)
		}
	}
	if n, _ := cueRepo.CountBySet(ctx, set.ID); n != 0 {
		t.Errorf("cues must cascade on video deletion, got %d", n)
	}
	if n, _ := cueRepo.CountBySet(ctx, keepSet.ID); n != 1 {
		t.Errorf("kept video's cues must survive, got %d", n)
	}
	var sets int
	if err := db.QueryRow(`SELECT COUNT(*) FROM subtitle_sets WHERE video_id=?`, v.ID).Scan(&sets); err != nil {
		t.Fatal(err)
	}
	if sets != 0 {
		t.Errorf("subtitle_sets for deleted video = %d, want 0 (FK cascade)", sets)
	}
	// The other video is untouched; deleting a missing / already deleted id
	// returns nil.
	if got, err := repo.GetByID(ctx, 1, keep.ID); err != nil || got.Title != "untouched" {
		t.Fatalf("kept video = %+v (%v)", got, err)
	}
	if err := repo.DeleteByID(ctx, 1, v.ID); err != nil {
		t.Fatalf("deleting a missing id must return nil, got %v", err)
	}
	if err := repo.DeleteByID(ctx, 1, 424242); err != nil {
		t.Fatalf("deleting an unknown id must return nil, got %v", err)
	}
}

// DeleteByID deletes online videos only: a local video's id cannot be removed
// through this entry point (the source guard).
func TestOnlineRepositoryDeleteLeavesLocalVideosAlone(t *testing.T) {
	repo, _, db := onlineFixture(t)
	ctx := context.Background()
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, source, path, filename, state, created_at, updated_at)
		VALUES(50, 1, 'local', '/m/v.mp4', 'v.mp4', 'unchanged', '2026', '2026')`); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteByID(ctx, 1, 50); err != nil {
		t.Fatalf("deleting a local video through the online repository must be a no-op nil, got %v", err)
	}
	if n := countRows(t, db, "videos"); n != 1 {
		t.Fatalf("local video must survive, videos=%d", n)
	}
	var source string
	if err := db.QueryRow(`SELECT source FROM videos WHERE id=50`).Scan(&source); err != nil || source != "local" {
		t.Fatalf("surviving row = %q (%v), want the local one", source, err)
	}
}

// Quotes, semicolons and newlines in a title round-trip verbatim (parameterized
// queries, no string concatenation).
func TestOnlineRepositoryTitleRoundTripsVerbatim(t *testing.T) {
	repo, _, _ := onlineFixture(t)
	ctx := context.Background()
	title := "it's; \"quoted\"\nsecond line -- not a comment"
	v := newOnlineVideo(t, 1, "bilibili", "BV1", 1, title)
	if err := repo.Save(ctx, &v); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetByID(ctx, 1, v.ID)
	if err != nil || got.Title != title {
		t.Fatalf("title = %q (%v), want %q", got.Title, err, title)
	}
	if !strings.Contains(got.Title, "\n") {
		t.Fatal("precondition: title must contain a newline to exercise this")
	}
}
