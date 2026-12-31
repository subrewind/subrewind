// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// applyFixture is a data directory with a live database (the "current"
// state). A staged restore is built from a different data directory (the
// "archived" state); the two differ in their cue texts so a test can tell
// which database is live.
type applyFixture struct {
	dataDir  string
	live     *sql.DB
	livePath string
}

// newApplyFixture creates a data directory with a live database carrying the
// given cue texts, and a rollback copy of it beside the database (what PUT
// makes before staging).
func newApplyFixture(t *testing.T, liveCues []string) *applyFixture {
	t.Helper()
	dataDir := t.TempDir()
	livePath := filepath.Join(dataDir, "subrewind.db")
	live := openAt(t, livePath, liveCues)
	return &applyFixture{dataDir: dataDir, live: live, livePath: livePath}
}

// openAt opens a migrated database at path with one set and the given cues,
// leaving a WAL beside it so Apply has something stale to delete.
func openAt(t *testing.T, path string, cues []string) *sql.DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	seedCues(t, db, cues)
	// Force a WAL file: the live database normally has one while the server
	// runs, and Apply must delete it along with the replaced file.
	execResult(t, db, `PRAGMA wal_checkpoint(PASSIVE)`)
	execResult(t, db, `INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
		VALUES(1, 999000, 999900, 'wal marker', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	return db
}

// seedCues writes one user, directory, video, set and the given cues.
func seedCues(t *testing.T, db *sql.DB, cues []string) {
	t.Helper()
	const ts = "'2026-01-01T00:00:00Z'"
	execResult(t, db, `INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1, 'u', 'h', `+ts+`, `+ts+`)`)
	execResult(t, db, `INSERT INTO media_directories(id, owner_id, path, created_at, updated_at) VALUES(1, 1, '/media', `+ts+`, `+ts+`)`)
	execResult(t, db, `INSERT INTO videos(id, owner_id, directory_id, source, path, filename, created_at, updated_at)
		VALUES(1, 1, 1, 'local', '/media/a.mp4', 'a.mp4', `+ts+`, `+ts+`)`)
	execResult(t, db, `INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(1, 1, 1, 'en', 'imported', `+ts+`, `+ts+`)`)
	for i, text := range cues {
		execResult(t, db, `INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
			VALUES(1, ?, ?, ?, `+ts+`, `+ts+`)`, i*1000, i*1000+900, text)
	}
}

// cueTexts reads every cue text of the database at path, in id order.
func cueTexts(t *testing.T, path string) []string {
	t.Helper()
	db, err := openReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT text FROM cues ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// stageArchive snapshots the database at from and stages it as a pending
// restore under dataDir, the way PUT does — marker, pending.db, rollback copy.
func stageArchive(t *testing.T, from, dataDir string) {
	t.Helper()
	dir := filepath.Join(dataDir, RestoreDirName)
	store := NewBackupStore(from)
	archive, _ := goodArchiveFrom(t, store, t.TempDir())
	if _, err := store.Stage(context.Background(), bytes.NewReader(archive), 1<<30, dir); err != nil {
		t.Fatalf("stage: %v", err)
	}
	// The rollback copy is of the *live* database, made by the use case.
	live := filepath.Join(dataDir, "subrewind.db")
	if err := NewBackupStore(live).RollbackCopy(context.Background(), live+RollbackCopySuffix); err != nil {
		t.Fatalf("rollback copy: %v", err)
	}
}

// goodArchiveFrom is goodArchive under another name for callers that stage
// an archive built from a different store than the live one.
func goodArchiveFrom(t *testing.T, store *BackupStore, dir string) ([]byte, []byte) {
	t.Helper()
	return goodArchive(t, store, dir)
}

// TestApplySwapsStagedDatabase: a staged restore replaces the live database,
// the stale WAL / SHM are gone, the marker is consumed and the rollback copy
// stays for the operator.
func TestApplySwapsStagedDatabase(t *testing.T) {
	f := newApplyFixture(t, []string{"live one", "live two"})
	// A second data directory plays the archived state.
	archivedDir := t.TempDir()
	archivedPath := filepath.Join(archivedDir, "subrewind.db")
	archived := openAt(t, archivedPath, []string{"archived one", "archived two", "archived three"})
	// The archive must carry a user / directory / video / set too, which
	// seedCues wrote; close it so the snapshot reads a settled file.
	_ = archived.Close()
	// seedCues leaves a WAL; the snapshot reads through it, so nothing to do.

	stageArchive(t, archivedPath, f.dataDir)
	_ = f.live.Close()

	// A stale WAL beside the live database is the hazard Apply removes.
	staleWAL := f.livePath + "-wal"
	if err := os.WriteFile(staleWAL, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := NewBackupStore(f.livePath).Apply(f.dataDir); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Stat(staleWAL); !os.IsNotExist(err) {
		t.Error("stale WAL survived the apply")
	}
	if _, err := os.Stat(filepath.Join(f.dataDir, RestoreDirName, PendingJSONFile)); !os.IsNotExist(err) {
		t.Error("marker was not consumed")
	}
	if _, err := os.Stat(filepath.Join(f.dataDir, RestoreDirName, PendingDBFile)); !os.IsNotExist(err) {
		t.Error("pending database was not moved into place")
	}
	if _, err := os.Stat(f.livePath + RollbackCopySuffix); err != nil {
		t.Error("rollback copy must be kept after a successful apply")
	}
	got := cueTexts(t, f.livePath)
	want := []string{"archived one", "archived two", "archived three", "wal marker"}
	if len(got) != len(want) {
		t.Fatalf("live cues after apply = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("live cue[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestApplyIsNotRetried: once the marker is consumed a second Apply must do
// nothing — a crash mid-apply is never retried in a loop.
func TestApplyIsNotRetried(t *testing.T) {
	f := newApplyFixture(t, []string{"live one"})
	archivedDir := t.TempDir()
	archivedPath := filepath.Join(archivedDir, "subrewind.db")
	_ = openAt(t, archivedPath, []string{"archived one"})
	stageArchive(t, archivedPath, f.dataDir)
	_ = f.live.Close()

	if err := NewBackupStore(f.livePath).Apply(f.dataDir); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	// Tamper with the live database so a second apply would be visible.
	execResult(t, mustOpen(t, f.livePath), `DELETE FROM cues WHERE text='archived one'`)
	if err := NewBackupStore(f.livePath).Apply(f.dataDir); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if got := cueTexts(t, f.livePath); len(got) != 1 {
		t.Errorf("second Apply touched the database: cues = %v", got)
	}
}

// TestApplyRollsBackWhenRestoredDatabaseFails: the staged file passes the
// digest check but is unusable after that — here its schema object set is
// incomplete, which validation at apply time refuses. The previous database
// is put back and the rejected file is kept for inspection.
func TestApplyRollsBackWhenRestoredDatabaseFails(t *testing.T) {
	f := newApplyFixture(t, []string{"live one", "live two"})
	archivedDir := t.TempDir()
	archivedPath := filepath.Join(archivedDir, "subrewind.db")
	_ = openAt(t, archivedPath, []string{"archived one"})
	stageArchive(t, archivedPath, f.dataDir)
	_ = f.live.Close()

	// Break the staged database after it was validated: drop an index so the
	// object set check at apply time fails. The digest no longer matches, so
	// also rewrite the marker to the new digest — the point is to defeat the
	// digest check and reach validation.
	pendingDB := filepath.Join(f.dataDir, RestoreDirName, PendingDBFile)
	db := mustOpen(t, pendingDB)
	execResult(t, db, `DROP INDEX cues_set_start`)
	execResult(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	_ = db.Close()
	sum, err := HashFile(pendingDB)
	if err != nil {
		t.Fatal(err)
	}
	rewriteMarkerDigest(t, filepath.Join(f.dataDir, RestoreDirName, PendingJSONFile), sum)

	if err := NewBackupStore(f.livePath).Apply(f.dataDir); err != nil {
		t.Fatalf("Apply must roll back, not fail: %v", err)
	}
	got := cueTexts(t, f.livePath)
	if len(got) != 3 || got[0] != "live one" {
		t.Errorf("live database after rollback = %v, want the previous cues", got)
	}
	if rejected := globOne(t, f.livePath+".rejected-*"); rejected == "" {
		t.Error("the rejected database must be kept for inspection")
	}
	if _, err := os.Stat(f.livePath + RollbackCopySuffix); err != nil {
		t.Error("rollback copy must survive a rollback")
	}
}

// TestApplyWithoutMarkerSweepsTransients: with nothing staged Apply only
// removes the leftovers of a crashed request.
func TestApplyWithoutMarkerSweepsTransients(t *testing.T) {
	f := newApplyFixture(t, []string{"live one"})
	_ = f.live.Close()
	dir := filepath.Join(f.dataDir, RestoreDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"upload-abc.zip", "export-def.db", "pending.db"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewBackupStore(f.livePath).Apply(f.dataDir); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	for _, name := range []string{"upload-abc.zip", "export-def.db"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("transient %s survived the sweep", name)
		}
	}
	// pending.db without a marker is not a restore; it is left alone, since
	// nothing distinguishes it from an operator's file.
	if _, err := os.Stat(filepath.Join(dir, "pending.db")); err != nil {
		t.Error("an orphan pending.db must not be deleted by the sweep")
	}
	if got := cueTexts(t, f.livePath); len(got) != 2 {
		t.Errorf("live database changed: cues = %v", got)
	}
}

// TestApplyRejectsMismatchedDigest: a staged file whose digest disagrees with
// the marker is set aside and the current database stays.
func TestApplyRejectsMismatchedDigest(t *testing.T) {
	f := newApplyFixture(t, []string{"live one", "live two"})
	archivedDir := t.TempDir()
	archivedPath := filepath.Join(archivedDir, "subrewind.db")
	_ = openAt(t, archivedPath, []string{"archived one"})
	stageArchive(t, archivedPath, f.dataDir)
	_ = f.live.Close()

	pendingDB := filepath.Join(f.dataDir, RestoreDirName, PendingDBFile)
	if err := os.WriteFile(pendingDB, append(mustRead(t, pendingDB), 0), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewBackupStore(f.livePath).Apply(f.dataDir); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got := cueTexts(t, f.livePath)
	if len(got) != 3 || got[0] != "live one" {
		t.Errorf("live database must be untouched, cues = %v", got)
	}
	if mismatched := globOne(t, pendingDB+".mismatched-*"); mismatched == "" {
		t.Error("the mismatched file must be kept for inspection")
	}
}

// rewriteMarkerDigest sets the marker's sha256.
func rewriteMarkerDigest(t *testing.T, markerPath, sum string) {
	t.Helper()
	body := mustRead(t, markerPath)
	var m pendingMarker
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	m.SHA256 = sum
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// mustOpen opens a database through Open (WAL) or fails the test.
func mustOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// globOne returns the first match of pattern, or "".
func globOne(t *testing.T, pattern string) string {
	t.Helper()
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		return ""
	}
	return matches[0]
}
