// SPDX-License-Identifier: AGPL-3.0-only

// Package tts implements the audio cache on the filesystem: one directory, one
// file per key, evicted LRU by access time.
package tts

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	domaintts "github.com/subrewind/subrewind/internal/domain/tts"
)

var (
	_ domaintts.Cache       = (*FileCache)(nil)
	_ domaintts.CacheLimits = (*FileCache)(nil)
)

// FileCache is the audio cache directory (<data>/tts-cache/).
//
// Files are named <key>.wav; the key is computed by the use case layer (sha256
// hex, only [0-9a-f], safe by construction). Eviction orders by mtime: Get
// refreshes mtime to now on hit, and Put deletes from the oldest when the total
// size exceeds the limit. The directory is written by a single process, so no
// cross-process lock is taken; mu serializes eviction in-process to keep two
// concurrent evictions from stat-ing the same files twice.
type FileCache struct {
	dir     string
	logger  *slog.Logger
	nowFunc func() time.Time

	mu       sync.Mutex
	limitMB  int64
	disabled bool // directory unusable: never read or written, so no request pays for a broken dir
}

// NewFileCache creates the cache directory (including parents). A directory
// that cannot be created is not an error: the cache is an optional capability
// and a broken one only means every request goes upstream; disabled is then set.
func NewFileCache(dir string, logger *slog.Logger) *FileCache {
	c := &FileCache{dir: dir, logger: logger, nowFunc: time.Now}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.disabled = true
		c.warn("tts cache dir unusable; caching disabled", "dir", dir, "err", err)
	}
	return c
}

// SetLimitMB changes the capacity limit (called when settings change). Values
// below 0 are treated as 0.
func (c *FileCache) SetLimitMB(mb int64) {
	if mb < 0 {
		mb = 0
	}
	c.mu.Lock()
	c.limitMB = mb
	c.mu.Unlock()
	if mb > 0 {
		// Shrinkage evicts immediately rather than waiting for the next write.
		c.evict()
	}
}

// LimitMB returns the current limit, for tests and diagnostics.
func (c *FileCache) LimitMB() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limitMB
}

// Get reads a cached audio file. A limit of 0 means not configured: never read,
// because a user who turned caching off must not be served stale entries. A miss
// returns an error satisfying errors.Is(err, fs.ErrNotExist).
func (c *FileCache) Get(_ context.Context, key string) (io.ReadCloser, error) {
	c.mu.Lock()
	off := c.disabled || c.limitMB == 0
	c.mu.Unlock()
	if off {
		return nil, fs.ErrNotExist
	}
	path := c.path(key)
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	// Refresh the access time for eviction ordering; failure does not affect the
	// result (it would only skew eviction order slightly).
	now := c.nowFunc()
	_ = os.Chtimes(path, now, now)
	return f, nil
}

// Put writes a cached audio file via a temp file and rename, so readers never
// see a half-written file. Nothing is written when the limit is 0, and the cache
// is evicted after writing when over the limit. Any failure is logged and
// swallowed (nil return): the cache is an accelerator and must never take down
// speech synthesis.
func (c *FileCache) Put(_ context.Context, key string, audio []byte) error {
	c.mu.Lock()
	off := c.disabled || c.limitMB == 0
	c.mu.Unlock()
	if off {
		return nil
	}
	tmp, err := os.CreateTemp(c.dir, "*.tmp")
	if err != nil {
		c.warn("tts cache write failed", "err", err)
		return nil
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(audio)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		c.warn("tts cache write failed", "writeErr", werr, "closeErr", cerr)
		return nil
	}
	path := c.path(key)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		c.warn("tts cache rename failed", "err", err)
		return nil
	}
	// CreateTemp makes 0600 files; cache files use 0644 to match the rest of the
	// data directory so a user on the host can grab the audio directly (the
	// directory itself is already 0755).
	_ = os.Chmod(path, 0o644)
	// mtime is stamped on write too: it uniformly means "last used" (writing
	// counts as a use) and does not depend on when the filesystem flushed the
	// entry, otherwise a freshly written file and a freshly read file would order
	// unpredictably.
	now := c.nowFunc()
	_ = os.Chtimes(path, now, now)
	c.evict()
	return nil
}

// evict deletes .wav files from oldest to newest by access time until the total
// size is within the limit. It holds the lock: concurrent evictions would stat
// the same batch of files twice.
func (c *FileCache) evict() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disabled || c.limitMB == 0 {
		return
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		c.warn("tts cache list failed", "err", err)
		return
	}
	type item struct {
		name  string
		size  int64
		atime time.Time
	}
	items := make([]item, 0, len(entries))
	var total int64
	for _, e := range entries {
		// Temp files (.tmp) and foreign entries do not participate; the writer
		// cleans up its own temp files.
		if e.IsDir() || filepath.Ext(e.Name()) != ".wav" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{name: e.Name(), size: info.Size(), atime: info.ModTime()})
		total += info.Size()
	}
	limit := c.limitMB << 20
	if total <= limit {
		return
	}
	slices.SortFunc(items, func(a, b item) int { return a.atime.Compare(b.atime) })
	for _, it := range items {
		if total <= limit {
			break
		}
		if err := os.Remove(filepath.Join(c.dir, it.name)); err != nil {
			c.warn("tts cache evict failed", "file", it.name, "err", err)
			continue
		}
		total -= it.size
	}
}

// Size returns the total bytes of .wav files currently in the cache directory,
// for diagnostics and tests.
func (c *FileCache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sizeLocked()
}

func (c *FileCache) sizeLocked() int64 {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".wav" {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (c *FileCache) path(key string) string {
	return filepath.Join(c.dir, key+".wav")
}

func (c *FileCache) warn(msg string, args ...any) {
	if c.logger != nil {
		c.logger.Warn(msg, args...)
	}
}
