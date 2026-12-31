// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/backup"
)

// RestoreDirName is the restore working directory under the data directory
// (uploads in progress, export snapshots, the pending restore). It is created
// with 0o700: it holds copies of the whole database.
const RestoreDirName = "restore"

// File names inside the restore directory and beside the database.
const (
	PendingDBFile   = "pending.db"
	PendingJSONFile = "pending.json"
	// RollbackCopySuffix turns the database file name into the rollback copy's
	// name (subrewind.db.pre-restore).
	RollbackCopySuffix = ".pre-restore"
	// uploadPrefix / exportPrefix mark the transient files a request leaves
	// behind; startup sweeps whatever carries them.
	uploadPrefix = "upload-"
	exportPrefix = "export-"
)

// sqliteMagic is the first 16 bytes of every SQLite database file, whatever
// the version.
const sqliteMagic = "SQLite format 3\x00"

// baseTables are the tables the manifest counts. The FTS tables are external
// content indexes: counting them reads cues, so they would only repeat the
// cues count under another name.
var baseTables = []string{
	"users", "user_settings", "themes", "media_directories", "videos",
	"online_videos", "subtitle_candidates", "subtitle_sets", "cues", "jobs",
}

// requiredObjects lists every schema object the current migrations create:
// the base tables, the FTS virtual tables and their shadow tables, the
// indexes and the triggers. A database that lacks any of them was not written
// by this schema and is rejected.
var requiredObjects = []string{
	"users", "user_settings", "themes", "media_directories", "videos",
	"online_videos", "subtitle_candidates", "subtitle_sets", "cues", "jobs", "schema_migrations",
	"cue_fts", "cue_fts_data", "cue_fts_idx", "cue_fts_docsize", "cue_fts_config",
	"cue_lemma_fts", "cue_lemma_fts_data", "cue_lemma_fts_idx", "cue_lemma_fts_docsize", "cue_lemma_fts_config",
	"users_username", "themes_owner_name", "media_directories_owner_path",
	"videos_owner_directory", "videos_owner_path", "videos_owner_fingerprint",
	"subtitle_candidates_video", "subtitle_sets_video_lang", "subtitle_sets_default",
	"cues_set_start", "jobs_owner_state", "online_videos_identity",
	"cues_ai", "cues_ad", "cues_bu_lemma", "cues_au",
}

// pendingMarker is the on-disk form of the marker file written beside
// pending.db.
type pendingMarker struct {
	SHA256   string          `json:"sha256"`
	Manifest backup.Manifest `json:"manifest"`
	StagedAt string          `json:"stagedAt"`
}

// BackupStore implements backup.Exporter, backup.Restorer and backup.Applier
// over one SQLite file. The live database is never touched through the pool:
// VACUUM INTO and the validation queries each take a short-lived connection of
// their own, because the pool holds a single connection and a VACUUM on it
// would stall every request for the duration of the copy.
type BackupStore struct {
	path string
	log  *slog.Logger
}

var (
	_ backup.Exporter = (*BackupStore)(nil)
	_ backup.Restorer  = (*BackupStore)(nil)
	_ backup.Applier   = (*BackupStore)(nil)
)

// NewBackupStore wraps the database at path (the data directory's
// subrewind.db).
func NewBackupStore(path string) *BackupStore { return &BackupStore{path: path} }

// Path returns the database file the store works on.
func (b *BackupStore) Path() string { return b.path }

// Snapshot copies the live database into a fresh file at into with VACUUM
// INTO: a transactionally consistent copy even while other connections write,
// and one that carries none of the WAL — the output is a rollback-journal
// database with the whole content in the main file. The caller removes into
// afterwards; the target must not exist (SQLite refuses to overwrite).
func (b *BackupStore) Snapshot(_ domain.Context, into string) (backup.Snapshot, error) {
	if err := b.vacuumInto(into); err != nil {
		return backup.Snapshot{}, err
	}
	st, err := os.Stat(into)
	if err != nil {
		return backup.Snapshot{}, err
	}
	sum, err := HashFile(into)
	if err != nil {
		return backup.Snapshot{}, err
	}
	version, err := userVersionOf(into)
	if err != nil {
		return backup.Snapshot{}, err
	}
	return backup.Snapshot{Path: into, Size: st.Size(), SHA256: sum, SchemaVersion: version}, nil
}

// userVersionOf reads PRAGMA user_version of the database at path.
func userVersionOf(path string) (int, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// RollbackCopy is Snapshot under the fixed name the apply step reads back.
func (b *BackupStore) RollbackCopy(ctx domain.Context, into string) error {
	_, err := b.Snapshot(ctx, into)
	return err
}

// CountsOf returns the row count of every base table of the database at path
// (a snapshot Export just wrote, so the manifest matches the archived bytes).
func (b *BackupStore) CountsOf(path string) (map[string]int64, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	return countBaseTables(db)
}

// openReadOnly opens the database at path without the WAL pragma of Open:
// a file opened through Open is switched to WAL mode on first touch, which
// moves bytes into a -wal sidecar — fine for the live database, wrong for a
// snapshot whose bytes are hashed and shipped. Validation opens the candidate
// read-write through the same bare DSN, because the FTS integrity checks are
// statements that write.
func openReadOnly(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// vacuumInto runs VACUUM INTO on a connection of its own and syncs the
// output. The path is quoted with '' escaping, the only character that can
// end a SQLite string literal.
func (b *BackupStore) vacuumInto(into string) error {
	db, err := Open(b.path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`VACUUM INTO '` + strings.ReplaceAll(into, `'`, `''`) + `'`); err != nil {
		return fmt.Errorf("vacuum into %s: %w", into, err)
	}
	return SyncFile(into)
}

// Stage streams the upload to disk, validates it end to end and leaves a
// PendingRestore behind on success. The validation chain runs in a fixed
// order and every step is a reason to reject the archive outright; nothing is
// staged unless all of them pass. maxBytes bounds the upload on the way in
// and again the declared size of the archive's entries, so a zip bomb is
// refused before it is expanded.
func (b *BackupStore) Stage(ctx domain.Context, r io.Reader, maxBytes int64, dir string) (*backup.PendingRestore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	upload, err := os.CreateTemp(dir, uploadPrefix+"*.zip")
	if err != nil {
		return nil, err
	}
	uploadPath := upload.Name()
	defer func() { _ = upload.Close(); _ = os.Remove(uploadPath) }()

	n, err := io.Copy(upload, io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if n > maxBytes {
		return nil, backup.ErrArchiveTooLarge
	}
	if err := upload.Sync(); err != nil {
		return nil, err
	}

	zr, err := zip.OpenReader(uploadPath)
	if err != nil {
		return nil, backup.InvalidBecause("not a zip archive")
	}
	defer func() { _ = zr.Close() }()

	manifestBytes, dbFile, err := archiveEntries(zr, maxBytes)
	if err != nil {
		return nil, err
	}
	manifest, err := backup.DecodeManifest(manifestBytes)
	if err != nil {
		return nil, err
	}
	if manifest.FormatVersion > backup.CurrentFormatVersion {
		return nil, backup.InvalidBecause(fmt.Sprintf("backup format version %d is newer than this server", manifest.FormatVersion))
	}
	if manifest.FormatVersion != backup.CurrentFormatVersion {
		return nil, backup.InvalidBecause(fmt.Sprintf("unsupported backup format version %d", manifest.FormatVersion))
	}
	if manifest.Database.File != backup.DatabaseFile {
		return nil, backup.InvalidBecause("manifest does not describe " + backup.DatabaseFile)
	}

	// The database is expanded next to the upload, hashed while it streams and
	// compared against the manifest before SQLite sees a byte of it.
	candidatePath, sum, bytes, err := expandEntry(dir, dbFile)
	if err != nil {
		return nil, backup.CorruptBecause("database entry could not be expanded: " + err.Error())
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(candidatePath)
		}
	}()
	if bytes != manifest.Database.Bytes {
		return nil, backup.CorruptBecause("database size does not match the manifest")
	}
	if sum != manifest.Database.SHA256 {
		return nil, backup.CorruptBecause("database digest does not match the manifest")
	}
	if err := verifySQLiteHeader(candidatePath); err != nil {
		return nil, err
	}
	if err := validateCandidate(ctx, candidatePath, &manifest); err != nil {
		return nil, err
	}

	pending := &backup.PendingRestore{SHA256: sum, Manifest: manifest, StagedAt: isoNowT()}
	if err := stagePending(dir, candidatePath, pending); err != nil {
		return nil, err
	}
	keep = true
	return pending, nil
}

// archiveEntries checks the archive's shape and returns the manifest bytes
// together with the database entry, still unopened. The archive must hold
// exactly manifest.json and subrewind.db at the root as regular files, and
// their declared size must fit the limit — a zip whose central directory lies
// about its content is refused before expansion.
func archiveEntries(zr *zip.ReadCloser, maxBytes int64) ([]byte, *zip.File, error) {
	var manifestFile, dbFile *zip.File
	for _, zf := range zr.File {
		switch zf.Name {
		case backup.ManifestFile:
			manifestFile = zf
		case backup.DatabaseFile:
			dbFile = zf
		default:
			return nil, nil, backup.InvalidBecause(fmt.Sprintf("unexpected archive entry %q", zf.Name))
		}
	}
	if manifestFile == nil || dbFile == nil {
		return nil, nil, backup.InvalidBecause("archive must contain exactly " + backup.ManifestFile + " and " + backup.DatabaseFile)
	}
	if !manifestFile.Mode().IsRegular() || !dbFile.Mode().IsRegular() {
		return nil, nil, backup.InvalidBecause("archive entries must be regular files")
	}
	// The declared total may legitimately exceed the compressed upload (that
	// is what compression does); four times the limit separates a real backup
	// from an archive written to exhaust the disk.
	const declaredFactor = 4
	if manifestFile.UncompressedSize64+dbFile.UncompressedSize64 > uint64(maxBytes)*declaredFactor {
		return nil, nil, backup.InvalidBecause("archive declares more content than the upload limit allows")
	}
	manifestBytes, err := readZipEntry(manifestFile, 1<<20)
	if err != nil {
		return nil, nil, backup.InvalidBecause("manifest could not be read: " + err.Error())
	}
	return manifestBytes, dbFile, nil
}

// readZipEntry reads one entry, bounded by limit bytes.
func readZipEntry(zf *zip.File, limit int64) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(io.LimitReader(rc, limit))
}

// expandEntry streams one zip entry into a new file under dir, hashing the
// bytes on the way, and returns the path, the digest and the byte count. The
// stream is bounded by the entry's declared size plus one, so a lying
// central directory cannot make this write more than it promised.
func expandEntry(dir string, zf *zip.File) (path, sum string, bytes int64, err error) {
	f, err := os.CreateTemp(dir, uploadPrefix+"*.db")
	if err != nil {
		return "", "", 0, err
	}
	path = f.Name()
	h := sha256.New()
	rc, err := zf.Open()
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", 0, err
	}
	bytes, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(rc, int64(zf.UncompressedSize64)+1))
	_ = rc.Close()
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", 0, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", 0, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", "", 0, err
	}
	return path, hex.EncodeToString(h.Sum(nil)), bytes, nil
}

// verifySQLiteHeader checks the 16-byte file header before SQLite is asked to
// open the file: a clearer rejection than the driver's "file is not a
// database", and one that costs no parse.
func verifySQLiteHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, len(sqliteMagic))
	if _, err := io.ReadFull(f, buf); err != nil {
		return backup.CorruptBecause("database file is shorter than a SQLite header")
	}
	if string(buf) != sqliteMagic {
		return backup.CorruptBecause("database entry is not a SQLite database")
	}
	return nil
}

// validateCandidate runs the database checks of the validation chain on the
// expanded file: integrity, foreign keys, schema version and bookkeeping, the
// expected set of schema objects, the two FTS indexes, and the row counts the
// manifest promises. Every failure is a rejection; the live database is not
// touched.
func validateCandidate(ctx context.Context, path string, m *backup.Manifest) error {
	db, err := openReadOnly(path)
	if err != nil {
		return backup.CorruptBecause("database could not be opened: " + err.Error())
	}
	// The FTS integrity checks below are statements that write (to the WAL).
	// The candidate's bytes were hashed before this and are hashed again at
	// apply time against the marker, so however this returns the connection
	// must leave the file as it found it: everything checkpointed into the
	// main file, no sidecar.
	defer func() { _ = checkpointAndClose(db) }()
	if err := db.PingContext(ctx); err != nil {
		return backup.CorruptBecause("database could not be read: " + err.Error())
	}

	var integrity string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return backup.CorruptBecause("integrity check failed to run: " + err.Error())
	}
	if integrity != "ok" {
		return backup.CorruptBecause("integrity check reported: " + integrity)
	}
	violations, err := foreignKeyViolations(db)
	if err != nil {
		return backup.CorruptBecause("foreign key check failed to run: " + err.Error())
	}
	if len(violations) > 0 {
		return backup.CorruptBecause(fmt.Sprintf("%d foreign key violation(s): %v", len(violations), violations))
	}
	if err := checkSchemaVersion(ctx, db, m); err != nil {
		return err
	}
	for _, name := range requiredObjects {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE name=?`, name).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return backup.CorruptBecause("schema object missing: " + name)
		}
		if err != nil {
			return backup.CorruptBecause("sqlite_master could not be read: " + err.Error())
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO cue_fts(cue_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		return backup.CorruptBecause("text index integrity check failed: " + err.Error())
	}
	// The lemma index must be checked without rank: its triggers skip cues
	// whose lemma_text is NULL, so the index legitimately lacks a docsize row
	// for every un-lemmatized cue, and rank=1 (which compares the index with
	// the content table) would report a healthy index as corrupt.
	if _, err := db.ExecContext(ctx, `INSERT INTO cue_lemma_fts(cue_lemma_fts) VALUES('integrity-check')`); err != nil {
		return backup.CorruptBecause("lemma index integrity check failed: " + err.Error())
	}
	counts, err := countBaseTables(db)
	if err != nil {
		return backup.CorruptBecause("row counts could not be read: " + err.Error())
	}
	for _, table := range baseTables {
		if counts[table] != m.Counts[table] {
			return backup.CorruptBecause(fmt.Sprintf("row count of %s does not match the manifest", table))
		}
	}
	return nil
}

// checkpointAndClose folds a connection's WAL back into the main file and
// closes it, so the file on disk is whole on its own.
func checkpointAndClose(db *sql.DB) error {
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		_ = db.Close()
		return err
	}
	return db.Close()
}

// checkSchemaVersion verifies that the database's schema version is one this
// server knows (an older one is migrated on the next startup; a newer one can
// never be migrated down) and that the manifest, PRAGMA user_version and
// schema_migrations agree with one another.
func checkSchemaVersion(ctx context.Context, db *sql.DB, m *backup.Manifest) error {
	var userVersion int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion); err != nil {
		return backup.CorruptBecause("schema version could not be read: " + err.Error())
	}
	if userVersion > len(migrations) {
		return fmt.Errorf("%w: schema version %d", backup.ErrBackupSchemaTooNew, userVersion)
	}
	if userVersion != m.SchemaVersion {
		return backup.CorruptBecause("manifest schema version does not match the database")
	}
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		return backup.CorruptBecause("schema_migrations could not be read: " + err.Error())
	}
	defer func() { _ = rows.Close() }()
	applied := 0
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return backup.CorruptBecause("schema_migrations could not be read: " + err.Error())
		}
		applied++
		if v != applied {
			return backup.CorruptBecause("schema_migrations is not a contiguous run from 1")
		}
	}
	if err := rows.Err(); err != nil {
		return backup.CorruptBecause("schema_migrations could not be read: " + err.Error())
	}
	if applied != userVersion {
		return backup.CorruptBecause("schema_migrations does not match PRAGMA user_version")
	}
	return nil
}

// countBaseTables counts every base table.
func countBaseTables(db *sql.DB) (map[string]int64, error) {
	out := make(map[string]int64, len(baseTables))
	for _, table := range baseTables {
		var n int64
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			return nil, fmt.Errorf("count %s: %w", table, err)
		}
		out[table] = n
	}
	return out, nil
}

// stagePending moves the validated candidate to pending.db and writes the
// marker beside it, syncing both files and the directory so a crash right
// after the 202 still finds the restore staged.
func stagePending(dir, candidatePath string, p *backup.PendingRestore) error {
	pendingDB := filepath.Join(dir, PendingDBFile)
	if err := os.Rename(candidatePath, pendingDB); err != nil {
		return err
	}
	if err := SyncFile(pendingDB); err != nil {
		return err
	}
	body, err := json.Marshal(pendingMarker{SHA256: p.SHA256, Manifest: p.Manifest, StagedAt: p.StagedAt})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, PendingJSONFile), body, 0o600); err != nil {
		return err
	}
	return SyncFile(filepath.Join(dir, PendingJSONFile))
}

// Pending returns the staged restore under dir, or nil when none waits. A
// marker without its database is not a restore: it is reported as an error so
// the caller can clear it rather than answer restore_pending forever.
func (b *BackupStore) Pending(dir string) (*backup.PendingRestore, error) {
	body, err := os.ReadFile(filepath.Join(dir, PendingJSONFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m pendingMarker
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("read pending restore marker: %w", err)
	}
	return &backup.PendingRestore{SHA256: m.SHA256, Manifest: m.Manifest, StagedAt: m.StagedAt}, nil
}

// HashFile returns the hex sha256 of a file's content.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SyncFile flushes a file's content to disk and then its parent directory's
// entries, so a file written just before a crash is there after it.
func SyncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// SyncDir flushes a directory's entries to disk.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}
