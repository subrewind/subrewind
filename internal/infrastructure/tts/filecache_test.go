// SPDX-License-Identifier: AGPL-3.0-only

package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newTestCache injects a controllable clock: eviction orders by mtime, and a
// fixed now makes "written earlier is older" deterministic.
func newTestCache(t *testing.T, limitMB int64, now *time.Time) *FileCache {
	t.Helper()
	c := NewFileCache(t.TempDir(), nil)
	c.nowFunc = func() time.Time { return *now }
	c.SetLimitMB(limitMB)
	return c
}

func TestFileCachePutGet(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newTestCache(t, 1, &now)
	ctx := context.Background()

	if _, err := c.Get(ctx, "k1"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("miss must be fs.ErrNotExist, got %v", err)
	}
	audio := []byte("RIFF....wav")
	if err := c.Put(ctx, "k1", audio); err != nil {
		t.Fatal(err)
	}
	f, err := c.Get(ctx, "k1")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if !bytes.Equal(got, audio) {
		t.Errorf("got %q, want %q", got, audio)
	}
	if c.Size() != int64(len(audio)) {
		t.Errorf("size = %d, want %d", c.Size(), len(audio))
	}
}

func TestFileCacheGetRefreshesAccessTime(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	now := base
	c := newTestCache(t, 10, &now)
	ctx := context.Background()
	_ = c.Put(ctx, "k", []byte("x"))
	st, _ := os.Stat(filepath.Join(c.dir, "k.wav"))
	if !st.ModTime().Equal(base) {
		t.Fatalf("after put mtime = %v, want %v", st.ModTime(), base)
	}
	// After the clock advances, reading must refresh mtime to the new time.
	now = base.Add(2 * time.Hour)
	f, err := c.Get(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	st, _ = os.Stat(filepath.Join(c.dir, "k.wav"))
	if !st.ModTime().Equal(now) {
		t.Errorf("after get mtime = %v, want %v", st.ModTime(), now)
	}
}

func TestFileCacheEvictsOldestFirst(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	now := base
	// With a 1 MB limit, three 400 KB files total 1.2 MB and the oldest must go.
	c := newTestCache(t, 1, &now)
	ctx := context.Background()
	chunk := bytes.Repeat([]byte("a"), 400*1024)

	now = base
	_ = c.Put(ctx, "old", chunk)
	now = base.Add(1 * time.Hour)
	_ = c.Put(ctx, "mid", chunk)
	// Refresh "mid" before writing the third file so it is newer than "old",
	// even if it is never read again.
	if f, err := c.Get(ctx, "mid"); err == nil {
		_ = f.Close()
	}
	now = base.Add(2 * time.Hour)
	_ = c.Put(ctx, "new", chunk)

	if c.Size() > 1<<20 {
		t.Errorf("size %d exceeds limit %d", c.Size(), 1<<20)
	}
	if _, err := c.Get(ctx, "old"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("oldest entry must be evicted, got err=%v", err)
	}
	for _, k := range []string{"mid", "new"} {
		f, err := c.Get(ctx, k)
		if err != nil {
			t.Errorf("%s must survive eviction: %v", k, err)
			continue
		}
		_ = f.Close()
	}
}

func TestFileCacheLimitZeroDisables(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newTestCache(t, 0, &now)
	ctx := context.Background()
	_ = c.Put(ctx, "k", []byte("x"))
	if _, err := os.Stat(filepath.Join(c.dir, "k.wav")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("limit 0 must not write files, stat err=%v", err)
	}
	if _, err := c.Get(ctx, "k"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("limit 0 must not read, got %v", err)
	}
}

// Lowering the limit to 0 keeps already cached files on disk (the user's disk
// content is not deleted) but Get must miss. "User disabled caching" means stop
// using it, not wipe it.
func TestFileCacheLowerLimitToZeroStopsServing(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newTestCache(t, 1024, &now)
	ctx := context.Background()
	_ = c.Put(ctx, "k", []byte("x"))
	c.SetLimitMB(0)
	if _, err := c.Get(ctx, "k"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after lowering the limit to 0 Get must miss, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.dir, "k.wav")); err != nil {
		t.Errorf("existing file should remain on disk: %v", err)
	}
}

// Shrinking the limit evicts immediately rather than waiting for the next write.
func TestFileCacheLowerLimitEvictsImmediately(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newTestCache(t, 10, &now)
	ctx := context.Background()
	_ = c.Put(ctx, "a", bytes.Repeat([]byte("a"), 600*1024))
	now = now.Add(time.Hour)
	_ = c.Put(ctx, "b", bytes.Repeat([]byte("b"), 600*1024))
	c.SetLimitMB(1) // 1 MB, below the 1.2 MB currently stored
	if c.Size() > 1<<20 {
		t.Errorf("size %d exceeds new limit", c.Size())
	}
	if _, err := c.Get(ctx, "a"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("oldest must be evicted on limit change, got %v", err)
	}
}

// Temp files and foreign entries must not count toward eviction and must never
// be served as cache hits.
func TestFileCacheIgnoresNonWavFiles(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newTestCache(t, 1, &now)
	if err := os.WriteFile(filepath.Join(c.dir, "junk.txt"), bytes.Repeat([]byte("x"), 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.dir, "abc.tmp"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c.Size() != 0 {
		t.Errorf("non-wav files must not count, size=%d", c.Size())
	}
	if _, err := c.Get(context.Background(), "abc"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf(".tmp must not be served as cache hit, got %v", err)
	}
}

func TestFileCacheUnusableDir(t *testing.T) {
	// A plain file occupying the directory path makes MkdirAll fail, disabling
	// the cache; Put/Get must still not error.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewFileCache(filepath.Join(blocker, "tts-cache"), nil)
	c.SetLimitMB(10)
	if err := c.Put(context.Background(), "k", []byte("x")); err != nil {
		t.Errorf("Put on disabled cache must not error, got %v", err)
	}
	if _, err := c.Get(context.Background(), "k"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Get on disabled cache must miss, got %v", err)
	}
}
