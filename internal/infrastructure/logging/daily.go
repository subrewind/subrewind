// SPDX-License-Identifier: AGPL-3.0-only

// Package logging provides the server's log file sink: a writer that keeps one
// file per calendar day and deletes the files of days outside the retention
// window, so a long-running instance cannot fill the disk.
package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// dateLayout is the file name suffix of one day's file (subrewind-2026-12-30.log).
// Fixed-width ISO dates sort lexicographically in chronological order, which is
// what prune relies on.
const dateLayout = "2006-01-02"

// fileMode is the permission of a log file. The access log carries request and
// response bodies — subtitles, search terms, whatever a client sent — so a log
// file is readable by the account that runs the server and by nobody else on
// the host.
const fileMode = 0o600

// DailyWriter appends to <dir>/subrewind-<date>.log: the name is fixed (see
// fileStem), and the configured path chooses the directory only.
// The file is switched when the local date changes, at the first write of the
// new day, and the files outside the retention window are deleted at that
// moment as well as at startup — a server that runs for months without a
// restart must not accumulate a file per day forever. Nothing is rotated by
// size.
//
// A date change is noticed by Write, so a process that writes nothing for days
// keeps its old file open until the next record — which is exactly when it
// matters. Write is safe for concurrent use, and Close is what releases the
// file.
//
// A writer that cannot open the day's file (disk full, directory removed,
// permissions changed) has nowhere to put a record, and slog discards a
// handler's error. It therefore says so on stderr, where the process's own
// output is redirected, at most once a minute.
type DailyWriter struct {
	mu   sync.Mutex
	dir  string
	stem string
	ext  string
	keep int
	now  func() time.Time

	day        string   // date of the file currently open
	f          *os.File // nil until the first successful rotate, and again after a failed one
	lastReport time.Time
}

// fileStem and fileExt fix the log file name to subrewind-<date>.log. A log
// file has to say which project wrote it whatever the configured path is
// called, and a fixed name is what makes SUBREWIND_LOG_FILE a directory
// choice only: its own file name is ignored, so a path that ends in a
// separator ("logs/") is a legal value rather than a file called "-<date>.log".
const (
	fileStem = "subrewind"
	fileExt  = ".log"
)

// NewDailyWriter opens today's file for path and prunes the files older than
// the retention window. path's directory is where the files go; its file name
// is ignored (see fileStem). keep counts days of files to hold, today
// included: 7 keeps today and the six before it. The directory is created when
// missing.
func NewDailyWriter(path string, keep int) (*DailyWriter, error) {
	return newDailyWriter(path, keep, time.Now)
}

// newDailyWriter is NewDailyWriter with the clock injected, so the rotation and
// the pruning can be tested without waiting a day.
func newDailyWriter(path string, keep int, now func() time.Time) (*DailyWriter, error) {
	if keep < 1 {
		return nil, fmt.Errorf("log retention must be at least one day, got %d", keep)
	}
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	w := &DailyWriter{dir: dir, stem: fileStem, ext: fileExt, keep: keep, now: now}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	w.mu.Lock()
	err := w.rotateLocked(now().Format(dateLayout))
	w.mu.Unlock()
	if err != nil {
		return nil, err
	}
	w.prune()
	return w, nil
}

// Write appends p to today's file, switching files first when the date has
// changed since the last write — and pruning the files that just fell out of
// the retention window, since that switch is the only moment a running instance
// notices that a day has passed.
func (w *DailyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if day := w.now().Format(dateLayout); day != w.day {
		if err := w.rotateLocked(day); err != nil {
			w.reportFailure(err)
			return 0, err
		}
		w.prune()
	}
	return w.f.Write(p)
}

// reportFailure says on stderr that no log file could be opened. slog drops a
// handler's error, so without this a server whose log directory vanished would
// look healthy while writing nothing at all. The rate limit keeps a failing
// directory from turning every record into a line on stderr.
func (w *DailyWriter) reportFailure(err error) {
	now := time.Now()
	if now.Sub(w.lastReport) < time.Minute {
		return
	}
	w.lastReport = now
	fmt.Fprintf(os.Stderr, "subrewind: log file unavailable: %v\n", err)
}

// Close releases the current file. Writing after Close fails, as it does for
// any closed file.
func (w *DailyWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// rotateLocked opens the file of day and closes the previous one. The caller
// holds the mutex.
func (w *DailyWriter) rotateLocked(day string) error {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	f, err := os.OpenFile(w.path(day), os.O_CREATE|os.O_APPEND|os.O_WRONLY, fileMode)
	if err != nil {
		return err
	}
	w.f, w.day = f, day
	return nil
}

// prune deletes this writer's files whose date is older than the retention
// window. Only names of the form <stem>-<ISO date><ext> are considered, so a
// foreign file in the same directory (the nohup log, a stray upload) is never
// touched, and a file whose date cannot be parsed is left alone rather than
// guessed at. A removal that fails is not fatal: the next day or the next
// startup tries again.
//
// The caller holds the mutex, or runs before the writer is shared.
func (w *DailyWriter) prune() {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	cutoff := w.now().AddDate(0, 0, -(w.keep - 1)).Format(dateLayout)
	prefix := w.stem + "-"
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, w.ext) {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, prefix), w.ext)
		if _, err := time.Parse(dateLayout, day); err != nil || day >= cutoff {
			continue
		}
		_ = os.Remove(filepath.Join(w.dir, name))
	}
}

func (w *DailyWriter) path(day string) string {
	return filepath.Join(w.dir, w.stem+"-"+day+w.ext)
}
