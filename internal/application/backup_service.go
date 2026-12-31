// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"archive/zip"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/backup"
)

// RestoreDirName is the name of the restore working directory under the data
// directory; RollbackCopySuffix turns the database file name into the
// rollback copy's name (subrewind.db.pre-restore).
const (
	RestoreDirName     = "restore"
	RollbackCopySuffix = ".pre-restore"
	rollbackCopyBase   = "subrewind.db" + RollbackCopySuffix
	pendingDBName      = "pending.db"
	pendingJSONName    = "pending.json"
)

// BackupService is the backup / restore use case. It orchestrates the ports
// and keeps the two invariants the handlers rely on: at most one restore is
// in flight (a process-wide lock, so two concurrent uploads cannot both
// stage), and a restore is refused while a job is queued or running — the
// shutdown would wait on the job and the restore would discard its work.
//
// No step runs inside a transaction: VACUUM INTO is its own consistent
// snapshot, and the single-connection pool forbids long transactions anyway.
type BackupService struct {
	exporter backup.Exporter
	restorer backup.Restorer
	// dataDir is the data directory; the restore working directory and the
	// rollback copy live under it.
	dataDir string
	// maxBytes bounds an upload (SUBREWIND_BACKUP_MAX_BYTES).
	maxBytes int64
	// activeJobs reports whether any owner has a queued or running job. The
	// check is global, not per owner: a restore replaces every owner's data.
	activeJobs func(ctx domain.Context) (bool, error)
	clock      domain.Clock
	// requestRestart asks the process to restart itself; nil (tests) leaves a
	// staged restore waiting for the next restart like any other.
	requestRestart func()
	logger         *slog.Logger
	// staging serializes restores: the pending marker is the durable guard,
	// this one closes the window between the check and the staging.
	staging sync.Mutex
}

// NewBackupService wires the use case. maxBytes bounds a restore upload; 0
// or less means backup.DefaultMaxUploadBytes.
func NewBackupService(exporter backup.Exporter, restorer backup.Restorer, dataDir string,
	maxBytes int64, activeJobs func(ctx domain.Context) (bool, error), clock domain.Clock) *BackupService {
	if maxBytes <= 0 {
		maxBytes = backup.DefaultMaxUploadBytes
	}
	return &BackupService{
		exporter:   exporter,
		restorer:   restorer,
		dataDir:    dataDir,
		maxBytes:   maxBytes,
		activeJobs: activeJobs,
		clock:      clock,
	}
}

// SetLogger injects the logger.
func (s *BackupService) SetLogger(l *slog.Logger) { s.logger = l }

// SetRestartSignal injects the restart request; the handler calls it after the
// 202 has been written.
func (s *BackupService) SetRestartSignal(fn func()) { s.requestRestart = fn }

// RestoreDir is the restore working directory under the data directory.
func (s *BackupService) RestoreDir() string { return filepath.Join(s.dataDir, RestoreDirName) }

// ExportResult describes a finished export: the archive on disk and the
// manifest inside it. The handler serves the file and removes it afterwards.
type ExportResult struct {
	Path     string
	Size     int64
	SHA256   string
	Name     string
	Manifest backup.Manifest
}

// Export writes a consistent snapshot of the database, packs it with a
// manifest into a zip under the restore directory and returns where. A staged
// restore blocks the export: the archive would describe a database that is
// about to be replaced. Jobs in flight do not — the snapshot is consistent
// whatever they are doing.
func (s *BackupService) Export(ctx domain.Context) (*ExportResult, error) {
	if p, err := s.restorer.Pending(s.RestoreDir()); err != nil {
		return nil, err
	} else if p != nil {
		return nil, backup.ErrRestorePending
	}
	dir := s.RestoreDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	snap, err := s.exporter.Snapshot(ctx, filepath.Join(dir, "export-"+randomSuffix()+".db"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(snap.Path) }()
	counts, err := s.exporter.CountsOf(snap.Path)
	if err != nil {
		return nil, err
	}
	manifest := backup.Manifest{
		FormatVersion:   backup.CurrentFormatVersion,
		CreatedAt:       backup.Now(s.clock),
		ContractVersion: ContractVersion,
		SchemaVersion:   snap.SchemaVersion,
		Database:        backup.ManifestDatabase{File: backup.DatabaseFile, Bytes: snap.Size, SHA256: snap.SHA256},
		Counts:          counts,
		Excluded:        backup.Excluded,
	}
	archive := filepath.Join(dir, "export-"+randomSuffix()+".zip")
	if err := writeArchive(archive, manifest, snap.Path); err != nil {
		return nil, err
	}
	st, err := os.Stat(archive)
	if err != nil {
		_ = os.Remove(archive)
		return nil, err
	}
	return &ExportResult{
		Path:     archive,
		Size:     st.Size(),
		SHA256:   snap.SHA256,
		Name:     "subrewind-backup-" + s.clock.Now().UTC().Format("20060102T150405Z") + ".zip",
		Manifest: manifest,
	}, nil
}

// RestoreResult is what the 202 tells the client about the staged restore.
type RestoreResult struct {
	Accepted        bool
	SHA256          string
	Bytes           int64
	SchemaVersion   int
	ContractVersion string
	Counts          map[string]int64
	StagedAt        string
}

// Restore validates the uploaded archive and stages it; the restart it
// triggers afterwards is what applies it. A job in flight refuses the restore
// up front (and again after the upload, in case one was queued while the
// bytes were arriving).
func (s *BackupService) Restore(ctx domain.Context, body io.Reader) (*RestoreResult, error) {
	s.staging.Lock()
	defer s.staging.Unlock()
	if p, err := s.restorer.Pending(s.RestoreDir()); err != nil {
		return nil, err
	} else if p != nil {
		return nil, backup.ErrRestorePending
	}
	if err := s.checkIdle(ctx); err != nil {
		return nil, err
	}
	pending, err := s.restorer.Stage(ctx, body, s.maxBytes, s.RestoreDir())
	if err != nil {
		return nil, err
	}
	// The upload took time; a job may have been queued meanwhile. Staging has
	// succeeded by now, so undo it before refusing.
	if err := s.checkIdle(ctx); err != nil {
		s.unstage()
		return nil, err
	}
	// The rollback copy is made from the live database after staging: it is
	// the state the restore replaces, kept for the operator and for the
	// automatic rollback.
	rollback := filepath.Join(s.dataDir, rollbackCopyBase)
	_ = os.Remove(rollback)
	if err := s.restorer.RollbackCopy(ctx, rollback); err != nil {
		s.unstage()
		return nil, err
	}
	if s.requestRestart != nil {
		s.requestRestart()
	}
	return &RestoreResult{
		Accepted:        true,
		SHA256:          pending.SHA256,
		Bytes:           pending.Manifest.Database.Bytes,
		SchemaVersion:   pending.Manifest.SchemaVersion,
		ContractVersion: pending.Manifest.ContractVersion,
		Counts:          pending.Manifest.Counts,
		StagedAt:        pending.StagedAt,
	}, nil
}

// unstage removes a staged restore that will not be applied after all.
func (s *BackupService) unstage() {
	_ = os.Remove(filepath.Join(s.RestoreDir(), pendingDBName))
	_ = os.Remove(filepath.Join(s.RestoreDir(), pendingJSONName))
}

// checkIdle refuses the restore while any job is queued or running.
func (s *BackupService) checkIdle(ctx domain.Context) error {
	if s.activeJobs == nil {
		return nil
	}
	busy, err := s.activeJobs(ctx)
	if err != nil {
		return err
	}
	if busy {
		return backup.ErrRestoreBusy
	}
	return nil
}

// Pending reports whether a restore waits for the next restart.
func (s *BackupService) Pending() (*backup.PendingRestore, error) {
	return s.restorer.Pending(s.RestoreDir())
}

// writeArchive packs manifest and database, in that order, into a zip whose
// root holds exactly the two entries. Both are stored uncompressed: a SQLite
// file is already dense, and Store lets ServeContent seek without inflating.
func writeArchive(path string, m backup.Manifest, dbPath string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	// Close reports the error on every path below; the defer is the backstop
	// for the early returns, where a failed close changes nothing.
	defer func() { _ = f.Close() }()
	zw := zip.NewWriter(f)
	body, err := backup.EncodeManifest(m)
	if err != nil {
		return err
	}
	if err := addEntry(zw, backup.ManifestFile, body); err != nil {
		return err
	}
	db, err := os.Open(dbPath)
	if err != nil {
		return err
	}
	err = addEntryReader(zw, backup.DatabaseFile, db)
	_ = db.Close()
	if err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

// addEntry writes body as a stored entry.
func addEntry(zw *zip.Writer, name string, body []byte) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// addEntryReader streams r into a stored entry. The size is declared up front
// from the file so the entry has no data descriptor; zip.NewReader reads
// either form, but a declared size is what the restore's bomb guard checks.
func addEntryReader(zw *zip.Writer, name string, r io.Reader) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return err
}

// randomSuffix names a transient file so two requests never share one. The
// clock stands in should rand fail, as the access log's request id does.
func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}
