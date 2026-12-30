// SPDX-License-Identifier: AGPL-3.0-only

package logging

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// clock is a settable clock: the tests move it a day forward instead of
// waiting for one. The writer must hold the method value (c.now), not a frozen
// time, or it could never see the date change.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func (c *clock) set(y int, m time.Month, d int) {
	c.t = time.Date(y, m, d, 12, 0, 0, 0, time.Local)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// TestDailyWriterOneFilePerDay: writing on one day lands in that day's file,
// and the first write of the next day goes to a new one — the previous day's
// file stays as it was.
func TestDailyWriterOneFilePerDay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subrewind.log")
	c := &clock{}
	c.set(2026, time.December, 29)
	w, err := newDailyWriter(path, 7, c.now)
	if err != nil {
		t.Fatalf("newDailyWriter: %v", err)
	}

	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	c.set(2026, time.December, 30)
	if _, err := w.Write([]byte("second\n")); err != nil {
		t.Fatalf("write after date change: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if got := read(t, filepath.Join(dir, "subrewind-2026-12-29.log")); got != "first\n" {
		t.Errorf("2026-12-29 file = %q, want %q", got, "first\n")
	}
	if got := read(t, filepath.Join(dir, "subrewind-2026-12-30.log")); got != "second\n" {
		t.Errorf("2026-12-30 file = %q, want %q", got, "second\n")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the unrotated path %s must not be written", path)
	}
}

// TestDailyWriterAppendsToExistingFile: a restart on the same day continues
// the day's file instead of truncating it.
func TestDailyWriterAppendsToExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subrewind.log")
	c := &clock{}
	c.set(2026, time.December, 30)
	w, err := newDailyWriter(path, 7, c.now)
	if err != nil {
		t.Fatalf("newDailyWriter: %v", err)
	}
	if _, err := w.Write([]byte("before restart\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = w.Close()

	w2, err := newDailyWriter(path, 7, c.now)
	if err != nil {
		t.Fatalf("newDailyWriter after restart: %v", err)
	}
	if _, err := w2.Write([]byte("after restart\n")); err != nil {
		t.Fatalf("write after restart: %v", err)
	}
	_ = w2.Close()

	want := "before restart\nafter restart\n"
	if got := read(t, filepath.Join(dir, "subrewind-2026-12-30.log")); got != want {
		t.Errorf("file = %q, want %q", got, want)
	}
}

// TestDailyWriterPrunesBeyondRetention: with a seven day window the file of
// seven days ago is gone, the file of six days ago stays, and files that are
// not this writer's (another stem, a name that is not a date, the nohup log)
// are never touched.
func TestDailyWriterPrunesBeyondRetention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subrewind.log")
	seeded := []string{
		"subrewind-2026-12-30.log", // today
		"subrewind-2026-12-24.log", // six days ago: the oldest kept
		"subrewind-2026-12-23.log", // seven days ago: pruned
		"subrewind-2026-11-01.log", // long gone: pruned
	}
	untouched := []string{
		"subrewind.nohup.log",
		"other-2020-01-01.log",
		"subrewind-not-a-date.log",
	}
	for _, name := range append(append([]string{}, seeded...), untouched...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}

	c := &clock{}
	c.set(2026, time.December, 30)
	w, err := newDailyWriter(path, 7, c.now)
	if err != nil {
		t.Fatalf("newDailyWriter: %v", err)
	}
	_ = w.Close()

	for _, name := range []string{"subrewind-2026-12-30.log", "subrewind-2026-12-24.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s must be kept: %v", name, err)
		}
	}
	for _, name := range []string{"subrewind-2026-12-23.log", "subrewind-2026-11-01.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s must be pruned, stat err = %v", name, err)
		}
	}
	for _, name := range untouched {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s must not be touched: %v", name, err)
		}
	}
}

// TestDailyWriterPrunesOnDateRollover: a server that runs for weeks never
// restarts, so the cleanup has to happen at the day switch too — a file that
// was inside the window at startup and is outside it a day later must go.
func TestDailyWriterPrunesOnDateRollover(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subrewind.log")
	old := filepath.Join(dir, "subrewind-2026-12-24.log")
	if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	c := &clock{}
	c.set(2026, time.December, 30)
	w, err := newDailyWriter(path, 7, c.now)
	if err != nil {
		t.Fatalf("newDailyWriter: %v", err)
	}
	defer func() { _ = w.Close() }()

	if _, err := os.Stat(old); err != nil {
		t.Fatalf("the file is inside the window at startup and must survive: %v", err)
	}

	c.set(2026, time.December, 31)
	if _, err := w.Write([]byte("next day\n")); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("a file that fell out of the window must be pruned when the date rolls over, stat err = %v", err)
	}
}

// TestDailyWriterFileMode: the log holds request and response bodies, so the
// file must not be world readable.
func TestDailyWriterFileMode(t *testing.T) {
	dir := t.TempDir()
	c := &clock{}
	c.set(2026, time.December, 30)
	w, err := newDailyWriter(filepath.Join(dir, "subrewind.log"), 7, c.now)
	if err != nil {
		t.Fatalf("newDailyWriter: %v", err)
	}
	_ = w.Close()

	st, err := os.Stat(filepath.Join(dir, "subrewind-2026-12-30.log"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := st.Mode().Perm(); perm != fileMode {
		t.Errorf("log file mode = %o, want %o", perm, fileMode)
	}
}

// TestDailyWriterNameIsFixedToTheProject: the configured path chooses the
// directory only. Whatever it is called, the file must be subrewind-<date>.log
// — a log file has to say which project wrote it, and a path that ends in a
// separator must land in the directory instead of becoming a file named
// "-<date>.log".
func TestDailyWriterNameIsFixedToTheProject(t *testing.T) {
	for _, path := range []string{"app.log", "subrewind.log", "logs/"} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			c := &clock{}
			c.set(2026, time.December, 30)
			target := filepath.Join(dir, path)
			w, err := newDailyWriter(target, 7, c.now)
			if err != nil {
				t.Fatalf("newDailyWriter: %v", err)
			}
			if _, err := w.Write([]byte("x\n")); err != nil {
				t.Fatalf("write: %v", err)
			}
			_ = w.Close()

			if _, err := os.Stat(filepath.Join(dir, "subrewind-2026-12-30.log")); err != nil {
				t.Errorf("the file must be named after the project: %v", err)
			}
		})
	}
}

// TestNewDailyWriterRejectsEmptyRetention: keeping nothing would delete the
// file being written to; it is a wiring mistake, not a mode.
func TestNewDailyWriterRejectsEmptyRetention(t *testing.T) {
	if _, err := NewDailyWriter(filepath.Join(t.TempDir(), "subrewind.log"), 0); err == nil {
		t.Error("keep = 0 must be rejected")
	}
}
