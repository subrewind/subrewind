// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/backup"
)

// openMigrated opens a fresh migrated database in a temporary directory and
// returns it with its path.
func openMigrated(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := t.TempDir() + "/subrewind.db"
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	return db, path
}

// seedBackupLibrary fills a migrated database with one row of everything,
// including a cue without lemmas — the shape the restore validation must
// accept, and the shape that breaks a rank=1 lemma integrity check.
func seedBackupLibrary(t *testing.T, db *sql.DB) {
	t.Helper()
	seedV2Library(t, db)
	execResult(t, db, `INSERT INTO cues(set_id, start_ms, end_ms, text, lemma_text, created_at, updated_at)
		VALUES(1, 9000, 9900, 'no lemmas here', NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
}

// assertSameIDs checks that a table's primary keys are identical in two
// databases.
func assertSameIDs(t *testing.T, a, b *sql.DB, table string) {
	t.Helper()
	ids := func(db *sql.DB) []int64 {
		rows, err := db.Query(`SELECT id FROM ` + table + ` ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	x, y := ids(a), ids(b)
	if len(x) != len(y) {
		t.Errorf("%s id count differs: %d vs %d", table, len(x), len(y))
		return
	}
	for i := range x {
		if x[i] != y[i] {
			t.Errorf("%s id[%d] = %d vs %d", table, i, x[i], y[i])
		}
	}
}

// sha256Hex hashes b.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// packArchive packs manifest and database bytes, in that order, as stored
// entries — the shape the use case writes.
func packArchive(t *testing.T, manifest, dbBytes []byte, extra ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name string, body []byte) {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	write(backup.ManifestFile, manifest)
	write(backup.DatabaseFile, dbBytes)
	for _, name := range extra {
		write(name, []byte("x"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// unpackArchive extracts every entry of an archive into a map.
func unpackArchive(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(tmp, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zr.Close() }()
	out := map[string][]byte{}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[zf.Name] = b
	}
	return out
}

// editManifest applies fn to an archive's manifest and repacks the archive
// with the same database bytes.
func editManifest(t *testing.T, archive []byte, fn func(m map[string]any)) []byte {
	t.Helper()
	entries := unpackArchive(t, archive)
	var m map[string]any
	if err := json.Unmarshal(entries[backup.ManifestFile], &m); err != nil {
		t.Fatal(err)
	}
	fn(m)
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return packArchive(t, body, entries[backup.DatabaseFile])
}

// goodArchive snapshots the seeded library and packs a valid archive around
// it, returning the archive bytes and the database bytes inside.
func goodArchive(t *testing.T, store *BackupStore, dir string) ([]byte, []byte) {
	t.Helper()
	snapPath := filepath.Join(dir, "good.db")
	snap, err := store.Snapshot(context.Background(), snapPath)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := store.CountsOf(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	dbBytes, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(snapPath)
	manifest, err := backup.EncodeManifest(backup.Manifest{
		FormatVersion:   backup.CurrentFormatVersion,
		CreatedAt:       "2026-12-31T00:00:00Z",
		ContractVersion: "test",
		SchemaVersion:   snap.SchemaVersion,
		Database:        backup.ManifestDatabase{File: backup.DatabaseFile, Bytes: snap.Size, SHA256: snap.SHA256},
		Counts:          counts,
	})
	if err != nil {
		t.Fatal(err)
	}
	return packArchive(t, manifest, dbBytes), dbBytes
}

// TestVacuumIntoSnapshot pins every property the backup relies on from
// VACUUM INTO: a consistent copy with the schema, the ids, the version
// markers and the indexes intact, in a rollback-journal file; the two FTS
// integrity checks that pass on a healthy database — and the one that must
// not be used.
func TestVacuumIntoSnapshot(t *testing.T) {
	db, path := openMigrated(t)
	seedBackupLibrary(t, db)
	out := filepath.Join(t.TempDir(), "snap.db")

	store := NewBackupStore(path)
	snap, err := store.Snapshot(context.Background(), out)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.SchemaVersion != len(migrations) {
		t.Errorf("snapshot schema version = %d, want %d", snap.SchemaVersion, len(migrations))
	}
	if snap.Size == 0 {
		t.Error("snapshot is empty")
	}
	if sum, _ := HashFile(out); sum != snap.SHA256 {
		t.Error("Snapshot digest does not match the file")
	}

	// Bare DSN, not Open: Open switches a file to WAL on first touch, which
	// would create the very sidecar the assertions above say is absent.
	snapDB, err := openReadOnly(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snapDB.Close() }()

	// The output is a self-contained file: VACUUM INTO writes the whole
	// content into the main file, with no -wal / -shm sidecar (the header's
	// WAL flag is carried over from the source, so the file *is* in WAL mode
	// — it just has nothing in a WAL). Apply still has to delete the live
	// database's old -wal / -shm: those belong to the file being replaced.
	if _, err := os.Stat(out + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("snapshot must not ship a WAL file, stat err = %v", err)
	}
	if _, err := os.Stat(out + "-shm"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("snapshot must not ship a SHM file, stat err = %v", err)
	}

	var uv int
	if err := snapDB.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		t.Fatal(err)
	}
	if uv != len(migrations) {
		t.Errorf("snapshot user_version = %d, want %d", uv, len(migrations))
	}
	var n int
	if err := snapDB.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(migrations) {
		t.Errorf("snapshot schema_migrations has %d rows, want %d", n, len(migrations))
	}
	for _, name := range requiredObjects {
		var one int
		if err := snapDB.QueryRow(`SELECT 1 FROM sqlite_master WHERE name=?`, name).Scan(&one); err != nil {
			t.Errorf("snapshot lacks schema object %s: %v", name, err)
		}
	}

	// Ids and row counts are identical: all tables use INTEGER PRIMARY KEY,
	// so VACUUM cannot renumber them.
	assertSameIDs(t, db, snapDB, "cues")
	assertSameIDs(t, db, snapDB, "videos")
	srcCounts, err := countBaseTables(db)
	if err != nil {
		t.Fatal(err)
	}
	snapCounts, err := countBaseTables(snapDB)
	if err != nil {
		t.Fatal(err)
	}
	for table, want := range srcCounts {
		if snapCounts[table] != want {
			t.Errorf("snapshot %s count = %d, want %d", table, snapCounts[table], want)
		}
	}

	// The checks the restore runs, on a file that must pass them.
	var integrity string
	if err := snapDB.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Errorf("integrity_check = %q, %v; want ok", integrity, err)
	}
	if v, err := foreignKeyViolations(snapDB); err != nil || len(v) > 0 {
		t.Errorf("foreign_key_check = %v, %v; want none", v, err)
	}
	if _, err := snapDB.Exec(`INSERT INTO cue_fts(cue_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Errorf("cue_fts rank=1 integrity check failed on a healthy snapshot: %v", err)
	}
	if _, err := snapDB.Exec(`INSERT INTO cue_lemma_fts(cue_lemma_fts) VALUES('integrity-check')`); err != nil {
		t.Errorf("cue_lemma_fts integrity check (no rank) failed on a healthy snapshot: %v", err)
	}
	// The assumption the whole validation chain rests on: because the
	// triggers skip cues whose lemma_text is NULL, the lemma index has no
	// docsize row for them, and rank=1 — which compares the index with the
	// content table — reports a healthy index as corrupt. If this ever starts
	// passing, the no-rank form is no longer the only correct one.
	if _, err := snapDB.Exec(`INSERT INTO cue_lemma_fts(cue_lemma_fts, rank) VALUES('integrity-check', 1)`); err == nil {
		t.Error("cue_lemma_fts rank=1 integrity check passed although a cue has no lemma; the no-rank requirement must be revisited")
	}

	// Search still works through the copied index.
	var hits int
	if err := snapDB.QueryRow(`SELECT COUNT(*) FROM cue_fts WHERE cue_fts MATCH 'text'`).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits != 3 {
		t.Errorf("snapshot cue_fts MATCH 'text' = %d hits, want 3", hits)
	}
}

// TestVacuumIntoWhileWriting proves the snapshot does not need the writer to
// stop: a second connection holding an open write transaction does not block
// the copy, and the copy reflects the committed state only.
func TestVacuumIntoWhileWriting(t *testing.T) {
	db, path := openMigrated(t)
	seedBackupLibrary(t, db)
	holder, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	tx, err := holder.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
		VALUES(1, 20000, 20900, 'uncommitted', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	store := NewBackupStore(path)
	snap, err := store.Snapshot(context.Background(), filepath.Join(t.TempDir(), "snap.db"))
	if err != nil {
		t.Fatalf("Snapshot while a write transaction is open: %v", err)
	}
	snapDB, err := Open(snap.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snapDB.Close() }()
	var n int
	if err := snapDB.QueryRow(`SELECT COUNT(*) FROM cues WHERE text='uncommitted'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("snapshot contains a row that was never committed")
	}
}

// TestStageAcceptsOwnExport runs the round trip at the store level: what the
// export packs, Stage accepts, and the staged file is byte-identical to what
// was snapshotted.
func TestStageAcceptsOwnExport(t *testing.T) {
	db, path := openMigrated(t)
	seedBackupLibrary(t, db)
	store := NewBackupStore(path)
	dir := filepath.Join(t.TempDir(), RestoreDirName)

	archive, dbBytes := goodArchive(t, store, t.TempDir())
	pending, err := store.Stage(context.Background(), bytes.NewReader(archive), 1<<30, dir)
	if err != nil {
		t.Fatalf("Stage rejected the server's own export: %v", err)
	}
	if pending.SHA256 == "" || pending.StagedAt == "" {
		t.Error("Stage returned an incomplete PendingRestore")
	}
	if pending.SHA256 != sha256Hex(dbBytes) {
		t.Error("staged digest differs from the snapshotted database")
	}
	staged, err := os.ReadFile(filepath.Join(dir, PendingDBFile))
	if err != nil {
		t.Errorf("staged database missing: %v", err)
	} else if !bytes.Equal(staged, dbBytes) {
		t.Error("staged database differs from the snapshotted bytes")
	}
	if _, err := os.Stat(filepath.Join(dir, PendingJSONFile)); err != nil {
		t.Errorf("staged marker missing: %v", err)
	}
	got, err := store.Pending(dir)
	if err != nil || got == nil || got.SHA256 != pending.SHA256 {
		t.Errorf("Pending = %v, %v; want the staged restore", got, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), uploadPrefix) {
			t.Errorf("upload transient %s left behind", e.Name())
		}
	}
}

// TestStageRejects pins every rejection of the validation chain with an
// archive that breaks exactly one thing each; nothing may be staged on a
// rejection.
func TestStageRejects(t *testing.T) {
	db, path := openMigrated(t)
	seedBackupLibrary(t, db)
	store := NewBackupStore(path)
	dir := filepath.Join(t.TempDir(), RestoreDirName)
	good, dbBytes := goodArchive(t, store, t.TempDir())

	stage := func(t *testing.T, body []byte, limit int64) error {
		t.Helper()
		_, err := store.Stage(context.Background(), bytes.NewReader(body), limit, dir)
		return err
	}
	check := func(t *testing.T, err, want error, sub string) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("Stage err = %v, want %v", err, want)
		}
		if sub != "" && !strings.Contains(err.Error(), sub) {
			t.Errorf("error %q does not name the cause %q", err, sub)
		}
		if p, _ := store.Pending(dir); p != nil {
			t.Error("a rejected archive left a staged restore behind")
		}
	}

	t.Run("not a zip", func(t *testing.T) {
		check(t, stage(t, []byte("not a zip at all"), 1<<30), backup.ErrInvalidBackup, "not a zip")
	})
	t.Run("extra entry", func(t *testing.T) {
		entries := unpackArchive(t, good)
		check(t, stage(t, packArchive(t, entries[backup.ManifestFile], dbBytes, "README.txt"), 1<<30),
			backup.ErrInvalidBackup, "unexpected archive entry")
	})
	t.Run("nested path", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, e := range []struct{ name string; body []byte }{
			{backup.ManifestFile, unpackArchive(t, good)[backup.ManifestFile]},
			{"sub/" + backup.DatabaseFile, dbBytes},
		} {
			w, _ := zw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store})
			_, _ = w.Write(e.body)
		}
		_ = zw.Close()
		check(t, stage(t, buf.Bytes(), 1<<30), backup.ErrInvalidBackup, "unexpected archive entry")
	})
	t.Run("missing database", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: backup.ManifestFile, Method: zip.Store})
		_, _ = w.Write(unpackArchive(t, good)[backup.ManifestFile])
		_ = zw.Close()
		check(t, stage(t, buf.Bytes(), 1<<30), backup.ErrInvalidBackup, "exactly")
	})
	t.Run("unknown format version", func(t *testing.T) {
		check(t, stage(t, editManifest(t, good, func(m map[string]any) { m["formatVersion"] = 99 }), 1<<30),
			backup.ErrInvalidBackup, "newer than this server")
	})
	t.Run("manifest names another file", func(t *testing.T) {
		check(t, stage(t, editManifest(t, good, func(m map[string]any) {
			m["database"].(map[string]any)["file"] = "other.db"
		}), 1<<30), backup.ErrInvalidBackup, "does not describe")
	})
	t.Run("database digest mismatch", func(t *testing.T) {
		check(t, stage(t, editManifest(t, good, func(m map[string]any) {
			m["database"].(map[string]any)["sha256"] = strings.Repeat("0", 64)
		}), 1<<30), backup.ErrBackupCorrupt, "digest")
	})
	t.Run("database size mismatch", func(t *testing.T) {
		check(t, stage(t, editManifest(t, good, func(m map[string]any) {
			m["database"].(map[string]any)["bytes"] = 1
		}), 1<<30), backup.ErrBackupCorrupt, "size")
	})
	t.Run("counts mismatch", func(t *testing.T) {
		check(t, stage(t, editManifest(t, good, func(m map[string]any) {
			m["counts"] = map[string]any{"cues": 999999}
		}), 1<<30), backup.ErrBackupCorrupt, "row count")
	})
	t.Run("schema version mismatch", func(t *testing.T) {
		check(t, stage(t, editManifest(t, good, func(m map[string]any) { m["schemaVersion"] = 2 }), 1<<30),
			backup.ErrBackupCorrupt, "schema version")
	})
	t.Run("too large", func(t *testing.T) {
		check(t, stage(t, good, 1024), backup.ErrArchiveTooLarge, "")
	})
	t.Run("database not sqlite", func(t *testing.T) {
		junk := bytes.Repeat([]byte{0x5a}, 4096)
		var manifest bytes.Buffer
		_ = json.NewEncoder(&manifest).Encode(map[string]any{
			"formatVersion": 1, "schemaVersion": len(migrations),
			"database": map[string]any{"file": backup.DatabaseFile, "bytes": len(junk), "sha256": sha256Hex(junk)},
		})
		check(t, stage(t, packArchive(t, manifest.Bytes(), junk), 1<<30), backup.ErrBackupCorrupt, "not a SQLite database")
	})
	t.Run("schema too new", func(t *testing.T) {
		// The same database with user_version and the ledger bumped past what
		// this server knows, checkpointed and re-hashed so the only failing
		// check is the version one.
		newerPath := filepath.Join(t.TempDir(), "newer.db")
		if err := os.WriteFile(newerPath, dbBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		newer, err := Open(newerPath)
		if err != nil {
			t.Fatal(err)
		}
		v := len(migrations) + 1
		if _, err := newer.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v)); err != nil {
			t.Fatal(err)
		}
		if _, err := newer.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, 'x')`, v); err != nil {
			t.Fatal(err)
		}
		if _, err := newer.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			t.Fatal(err)
		}
		_ = newer.Close()
		newerBytes, err := os.ReadFile(newerPath)
		if err != nil {
			t.Fatal(err)
		}
		manifest := editManifest(t, good, func(m map[string]any) {
			m["schemaVersion"] = v
			m["database"] = map[string]any{"file": backup.DatabaseFile, "bytes": len(newerBytes), "sha256": sha256Hex(newerBytes)}
		})
		entries := unpackArchive(t, manifest)
		check(t, stage(t, packArchive(t, entries[backup.ManifestFile], newerBytes), 1<<30), backup.ErrBackupSchemaTooNew, "")
	})
}

// TestStageAcceptsOlderSchema pins that an archive written by an older
// server is accepted as long as its schema is a prefix of this one's: the
// version checks only refuse what is *newer*, and Apply migrates the
// database on startup. A v3 database has every object the current schema
// requires (v4 only added columns), so it validates and stages.
func TestStageAcceptsOlderSchema(t *testing.T) {
	oldPath := t.TempDir() + "/old.db"
	old, err := Open(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateToForTest(old, 3); err != nil {
		t.Fatal(err)
	}
	seedV2Library(t, old)
	counts, err := countBaseTables(old)
	if err != nil {
		t.Fatal(err)
	}
	var uv int
	if err := old.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		t.Fatal(err)
	}
	if uv != 3 {
		t.Fatalf("old database user_version = %d, want 3", uv)
	}
	_ = old.Close()

	store := NewBackupStore(oldPath)
	snapPath := filepath.Join(t.TempDir(), "old-snap.db")
	snap, err := store.Snapshot(context.Background(), snapPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := backup.EncodeManifest(backup.Manifest{
		FormatVersion: backup.CurrentFormatVersion, ContractVersion: "test", SchemaVersion: uv,
		Database: backup.ManifestDatabase{File: backup.DatabaseFile, Bytes: snap.Size, SHA256: snap.SHA256},
		Counts:    counts,
	})
	archive := packArchive(t, manifest, mustRead(t, snapPath))
	_, livePath := openMigrated(t)
	dir := t.TempDir()
	pending, err := NewBackupStore(livePath).Stage(context.Background(), bytes.NewReader(archive), 1<<30, dir)
	if err != nil {
		t.Fatalf("older schema archive rejected: %v", err)
	}
	if pending.Manifest.SchemaVersion != 3 {
		t.Errorf("staged schema version = %d, want 3", pending.Manifest.SchemaVersion)
	}
}

// mustRead reads a file or fails the test.
func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
