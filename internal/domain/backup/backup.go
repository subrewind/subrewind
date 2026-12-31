// SPDX-License-Identifier: AGPL-3.0-only

// Package backup is the domain layer of data backup and restore: the backup
// archive's shape, the ports the use case drives, and the errors the interface
// layer maps to contract codes. It has zero dependencies beyond the domain
// package and imports no infrastructure.
//
// A backup archive holds exactly the database. Everything the server calls
// user data lives in one SQLite file (the library, cues, settings, themes,
// jobs, accounts, the lemma index); media files are referenced by absolute
// path and never copied into the data directory, so they are not the server's
// to back up. The archive contains account rows including password hashes and
// is therefore a sensitive file.
package backup

import (
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
)

// FormatVersion is the backup archive's own format version. It is independent
// of both the contract version and the database schema version: a change to
// the archive layout (another entry, a renamed manifest field) bumps this,
// while a new migration only shows up as a higher SchemaVersion inside the
// same archive. Only this program writes archives, so a value above
// CurrentFormatVersion can only come from a newer server.
type FormatVersion int

// CurrentFormatVersion is the archive format this server writes and the only
// one it accepts.
const CurrentFormatVersion FormatVersion = 1

// DatabaseFile is the name of the database entry inside the archive. The
// manifest entry is ManifestFile; the archive holds these two and nothing
// else, both at the root.
const (
	DatabaseFile = "subrewind.db"
	ManifestFile = "manifest.json"
)

// DefaultMaxUploadBytes bounds a restore upload when the deployment set no
// limit: 2 GiB, far above any database this server writes today and far
// below what a zip bomb would claim. The upload streams to disk, so the
// limit protects the disk rather than memory.
const DefaultMaxUploadBytes int64 = 2 << 30

// Manifest describes one archive: what it holds, when and by which contract it
// was written, and a digest the restore can verify the database against before
// trusting a single byte of it. Counts cover the base tables only — counting
// an external-content FTS table reads the content table and would only repeat
// the cues count under a misleading name.
type Manifest struct {
	FormatVersion   FormatVersion    `json:"formatVersion"`
	CreatedAt       string           `json:"createdAt"`
	ContractVersion string           `json:"contractVersion"`
	SchemaVersion   int              `json:"schemaVersion"`
	Database        ManifestDatabase `json:"database"`
	Counts          map[string]int64 `json:"counts"`
	Excluded        []string         `json:"excluded"`
}

// ManifestDatabase identifies the database entry of an archive.
type ManifestDatabase struct {
	File   string `json:"file"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Excluded lists what a backup deliberately leaves out, so the manifest states
// the archive's scope in the archive itself rather than only in the docs.
var Excluded = []string{
	"media files (referenced by absolute path, never copied into the data directory)",
	"secrets/ (the JWT signing key stays with the deployment)",
	"tts-cache/ (regenerable audio cache)",
	"streams/ (transient HLS session segments)",
	"logs/",
	"extension/",
}

// Snapshot is a consistent copy of the database on disk: the file, its size,
// its content digest and the schema version it was written at.
type Snapshot struct {
	Path          string
	Size          int64
	SHA256        string
	SchemaVersion int
}

// PendingRestore is a restore that passed validation and waits for the next
// startup to replace the live database. The marker is consumed before the
// database is swapped, so a crash mid-apply is never retried in a loop.
type PendingRestore struct {
	SHA256   string
	Manifest Manifest
	StagedAt string
}

// Exporter produces consistent snapshots of the live database and counts the
// base tables of such a snapshot. Snapshot runs on a short-lived connection
// of its own so the single-connection pool keeps serving.
type Exporter interface {
	// Snapshot writes a consistent copy of the database to into, which must
	// not exist yet.
	Snapshot(ctx domain.Context, into string) (Snapshot, error)
	// CountsOf returns the row count of every base table of the database at
	// path — the snapshot, so the manifest describes the archived bytes.
	CountsOf(path string) (map[string]int64, error)
}

// Restorer validates an uploaded archive and stages it, and keeps the one
// rollback copy the apply step falls back to.
type Restorer interface {
	// Stage streams r to disk under dir, validates the archive end to end and
	// on success leaves a PendingRestore behind. maxBytes bounds the upload;
	// an archive that fails any check is rejected and nothing is staged.
	Stage(ctx domain.Context, r io.Reader, maxBytes int64, dir string) (*PendingRestore, error)
	// RollbackCopy writes a consistent copy of the live database to into.
	RollbackCopy(ctx domain.Context, into string) error
	// Pending returns the staged restore under dir, or nil when none waits.
	Pending(dir string) (*PendingRestore, error)
}

// Applier swaps the staged database in at startup. It runs before the live
// database is opened and owns the rollback when the new database turns out
// unusable.
type Applier interface {
	Apply(dataDir string) error
}

// Errors. None of them is an alias of a generic domain error: each carries its
// own contract code and the interface layer tells them apart by identity, so
// the order of the mapping is what keeps a specific code from being swallowed.
var (
	// ErrInvalidBackup: the upload is not a backup archive this server accepts
	// (not a zip, wrong entries, unknown format version, a manifest that does
	// not describe the database it ships with).
	ErrInvalidBackup = errors.New("invalid backup")
	// ErrBackupCorrupt: the archive is well-formed but its database is not
	// (digest mismatch, bad file header, a failed integrity or foreign key
	// check, missing schema objects, row counts that disagree with the
	// manifest).
	ErrBackupCorrupt = errors.New("backup database is corrupt")
	// ErrBackupSchemaTooNew: the archive was written by a server with a newer
	// schema than this one can migrate.
	ErrBackupSchemaTooNew = errors.New("backup schema is newer than this server")
	// ErrRestorePending: a restore is already staged and waiting for the
	// restart; nothing else may be exported or staged until it is applied.
	ErrRestorePending = errors.New("a restore is already pending")
	// ErrRestoreBusy: a job is queued or running; restoring now would discard
	// its work and the shutdown would wait on it. Cancel it or let it finish.
	ErrRestoreBusy = errors.New("a job is running; cancel it or wait for it to finish")
	// ErrArchiveTooLarge: the upload exceeded the configured size limit.
	ErrArchiveTooLarge = errors.New("backup archive exceeds the size limit")
)

// InvalidBecause returns ErrInvalidBackup with a message naming what was wrong
// with the archive, so a caller bypassing the UI can act on it.
func InvalidBecause(reason string) error {
	return invalidBackup{reason: reason}
}

type invalidBackup struct{ reason string }

func (e invalidBackup) Error() string { return e.reason }
func (invalidBackup) Unwrap() error   { return ErrInvalidBackup }

// CorruptBecause returns ErrBackupCorrupt with a message naming the failed
// check.
func CorruptBecause(reason string) error {
	return corruptBackup{reason: reason}
}

type corruptBackup struct{ reason string }

func (e corruptBackup) Error() string { return e.reason }
func (corruptBackup) Unwrap() error   { return ErrBackupCorrupt }

// Now returns the manifest's createdAt stamp: UTC, RFC3339Nano, the same
// form every timestamp column in the database uses.
func Now(clock domain.Clock) string { return clock.Now().UTC().Format(time.RFC3339Nano) }

// DecodeManifest parses a manifest.json body.
func DecodeManifest(b []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return m, InvalidBecause("manifest is not valid JSON: " + err.Error())
	}
	return m, nil
}

// EncodeManifest renders a manifest the way it is stored in the archive.
func EncodeManifest(m Manifest) ([]byte, error) {
	return json.MarshalIndent(m, "", "  ")
}
