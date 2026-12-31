// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain/backup"
)

// Apply swaps a staged restore in for the live database. It runs at startup,
// before the live database is opened, and is the only step of a restore that
// touches the live file.
//
// The order is what makes a failed restore survivable:
//  1. The marker is consumed (renamed) first, so a crash mid-apply is never
//     retried: the next startup finds no marker and boots whatever database
//     is in place, with the rollback copy still beside it.
//  2. The staged file is verified against the digest the marker recorded —
//     it was validated before staging, but the disk between then and now is
//     not trusted.
//  3. The staged file replaces the live one (an atomic rename; the rollback
//     copy PUT made is the full pre-restore state) and the stale WAL / SHM
//     are deleted: the staged file is a rollback-journal database, and a WAL
//     left behind belongs to the database that was just replaced.
//  4. The new database is opened, migrated and validated. On failure it is
//     set aside under a .rejected name, the rollback copy is put back and
//     that one is opened and migrated instead. Nothing is deleted on a
//     failure path: the operator can inspect what went wrong. On success the
//     rollback copy is kept too (one copy, overwritten by the next restore).
//
// An error is returned only when even the rollback copy cannot be opened —
// the caller must then refuse to start rather than boot into an empty
// database.
func (b *BackupStore) Apply(dataDir string) error {
	dir := filepath.Join(dataDir, RestoreDirName)
	marker := filepath.Join(dir, PendingJSONFile)
	body, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return b.sweepTransients(dir)
	}
	if err != nil {
		return err
	}
	logger := b.logger()
	var m pendingMarker
	if err := json.Unmarshal(body, &m); err != nil {
		logger.Error("pending restore marker unreadable; discarding it", "err", err)
		return discard(marker)
	}
	// Consume the marker before anything else: from here on a crash boots the
	// database that is in place, it never re-applies.
	consumed := marker + ".consumed"
	if err := os.Rename(marker, consumed); err != nil {
		return err
	}

	pendingDB := filepath.Join(dir, PendingDBFile)
	sum, err := HashFile(pendingDB)
	if err != nil || sum != m.SHA256 {
		logger.Error("staged restore does not match its marker; keeping the current database",
			"err", err, "expected", m.SHA256, "actual", sum)
		_ = os.Remove(consumed)
		return b.setAside(pendingDB, "mismatched")
	}

	// The rollback copy PUT made is the complete pre-restore state, so the live
	// file is simply replaced (rename is atomic on POSIX) rather than set
	// aside a second time. The WAL / SHM belong to the replaced file and must
	// go before anything opens the new one.
	live := b.path
	rollback := live + RollbackCopySuffix
	if _, err := os.Stat(rollback); err != nil {
		return fmt.Errorf("rollback copy missing: %w", err)
	}
	if err := os.Rename(pendingDB, live); err != nil {
		return err
	}
	if err := removeWAL(live); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(live)); err != nil {
		return err
	}

	if err := b.openMigrateValidate(live, &m.Manifest); err == nil {
		logger.Info("restore applied", "stagedAt", m.StagedAt, "sha256", m.SHA256,
			"rollbackCopy", rollback)
		_ = os.Remove(consumed)
		return b.sweepTransients(dir)
	} else {
		logger.Error("restored database failed validation; rolling back", "err", err)
		if err := b.setAsideLive(live, "rejected"); err != nil {
			return fmt.Errorf("set the rejected database aside: %w", err)
		}
		// Copied, not moved: the rollback copy stays for the operator.
		if err := copyFile(rollback, live); err != nil {
			return fmt.Errorf("put the rollback copy back: %w", err)
		}
		if err := removeWAL(live); err != nil {
			return err
		}
		if err := b.openMigrateValidate(live, nil); err != nil {
			return fmt.Errorf("rollback copy could not be opened either: %w", err)
		}
		logger.Warn("restore rolled back to the previous database")
		_ = os.Remove(consumed)
		return b.sweepTransients(dir)
	}
}

// openMigrateValidate opens the database at path the way the live pool will
// (WAL), runs the migrations and, when m is given, validates the result
// against the manifest the way Stage did. The connection is closed
// afterwards; the live pool opens its own.
func (b *BackupStore) openMigrateValidate(path string, m *backup.Manifest) error {
	db, err := Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := Migrate(db); err != nil {
		return err
	}
	if m == nil {
		return nil
	}
	return validateCandidate(context.Background(), path, m)
}

// setAsideLive moves the live database and its WAL / SHM out of the way under
// a timestamped name, so an apply that goes wrong can still be inspected.
func (b *BackupStore) setAsideLive(live, label string) error {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := live + suffix
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Rename(src, src+"."+label+"-"+stamp); err != nil {
			return err
		}
	}
	return nil
}

// setAside renames a file under dir to a name recording why it was kept,
// leaving it for the operator to inspect.
func (b *BackupStore) setAside(path, label string) error {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	return os.Rename(path, path+"."+label+"-"+stamp)
}

// removeWAL deletes the WAL and SHM beside a database file. They belong to
// the database that was there before; left in place, SQLite would replay
// them into the new one.
func removeWAL(live string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(live + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// sweepTransients removes the upload / export leftovers a crashed request may
// have left in dir. A missing directory is fine: nothing was ever staged.
func (b *BackupStore) sweepTransients(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), uploadPrefix) || strings.HasPrefix(e.Name(), exportPrefix) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// discard removes a marker file that must not be honoured.
func discard(marker string) error {
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// copyFile copies src to dst (dst is overwritten).
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// logger returns the injected logger, or a discarding one when wiring set
// none (tests, the migrate subcommand).
func (b *BackupStore) logger() *slog.Logger {
	if b.log != nil {
		return b.log
	}
	return slog.New(slog.DiscardHandler)
}

// SetLogger injects the logger Apply reports through.
func (b *BackupStore) SetLogger(l *slog.Logger) { b.log = l }
