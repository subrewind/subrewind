// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// TestMigrateV4 opens a database migrated up to v3 with a real library in it,
// runs the real Migrate and checks what v4 promises:
//   - media_directories gains scan_started_at / scan_completed_at;
//   - a directory that already existed starts unscanned (both NULL), so its
//     derived state reads "not started" rather than "finished";
//   - the unfinished-work counts only see the target language: a cue without
//     lemmas in a zh set must not keep the directory unfinished forever,
//     because no lemma job ever processes that language.
func TestMigrateV4(t *testing.T) {
	db, err := Open(t.TempDir() + "/v4.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := migrateToForTest(db, 3); err != nil {
		t.Fatalf("migrate to v3: %v", err)
	}
	seedV2Library(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	cols := tableColumns(t, db, "media_directories")
	for _, c := range []string{"scan_started_at", "scan_completed_at"} {
		if !cols[c] {
			t.Fatalf("media_directories is missing %s after v4", c)
		}
	}

	var started, completed sql.NullString
	if err := db.QueryRow(`SELECT scan_started_at, scan_completed_at FROM media_directories WHERE id=1`).
		Scan(&started, &completed); err != nil {
		t.Fatalf("read scan columns: %v", err)
	}
	if started.Valid || completed.Valid {
		t.Errorf("a directory that existed before v4 must start unscanned, got started=%v completed=%v", started, completed)
	}

	// Leave two things undone in directory 1: a pending set on video 3 and a cue
	// without lemmas in the en set. A cue without lemmas in the zh set must not
	// count — only the target language is ever lemmatized.
	execResult(t, db, `INSERT INTO subtitle_sets(owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(1, 3, 'en', 'pending', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	execResult(t, db, `INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
		VALUES(1, 9000, 9900, 'no lemmas yet', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	execResult(t, db, `INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
		VALUES(2, 0, 900, 'zh cue', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)

	repo := NewMediaDirectoryRepository(db)
	ctx := context.Background()
	d, err := repo.Get(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d.PendingSets != 1 {
		t.Errorf("PendingSets = %d, want 1", d.PendingSets)
	}
	if d.NullLemmaCues != 1 {
		t.Errorf("NullLemmaCues = %d, want 1 (the zh cue must not count)", d.NullLemmaCues)
	}
	if d.ScanState() != library.ScanNotStarted {
		t.Errorf("ScanState = %q, want %q", d.ScanState(), library.ScanNotStarted)
	}

	// With the target language stored the counts must not change: the stored
	// value and the fallback default agree.
	execResult(t, db, `INSERT INTO user_settings(owner_id, key, value, updated_at)
		VALUES(1, 'targetLanguage', 'en', '2026-01-01T00:00:00Z')`)
	d, err = repo.Get(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d.PendingSets != 1 || d.NullLemmaCues != 1 {
		t.Errorf("with a stored target language: pending=%d nullLemma=%d, want 1/1", d.PendingSets, d.NullLemmaCues)
	}

	// Marking the directory scanned flips the state; it stays unfinished while
	// work remains, and only reads finished once nothing is left. The zh cue is
	// still without lemmas and must not hold it back.
	d.MarkScanStarted("2026-02-01T00:00:00Z")
	d.MarkScanCompleted("2026-02-02T00:00:00Z")
	if err := repo.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	d, err = repo.Get(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d.ScanStartedAt != "2026-02-01T00:00:00Z" || d.ScanCompletedAt != "2026-02-02T00:00:00Z" {
		t.Fatalf("scan stamps did not round-trip: started=%q completed=%q", d.ScanStartedAt, d.ScanCompletedAt)
	}
	if d.ScanState() != library.ScanUnfinished {
		t.Errorf("ScanState = %q, want %q while work remains", d.ScanState(), library.ScanUnfinished)
	}
	if _, err := db.Exec(`UPDATE cues SET lemma_text='x' WHERE lemma_text IS NULL AND set_id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE video_id=3`); err != nil {
		t.Fatal(err)
	}
	d, err = repo.Get(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d.ScanState() != library.ScanFinished {
		t.Errorf("ScanState = %q, want %q once nothing is left", d.ScanState(), library.ScanFinished)
	}
}
