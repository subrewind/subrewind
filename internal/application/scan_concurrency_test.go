// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// fakeProber records the concurrency peak and the call count. A path with an
// entry in failWith makes Probe return that error.
type fakeProber struct {
	inFlight int64
	maxSeen  int64
	calls    int64
	mu       sync.Mutex
	delays   map[string]time.Duration
	failWith map[string]error
}

func (p *fakeProber) Probe(ctx context.Context, path string) (*library.MediaProbe, error) {
	cur := atomic.AddInt64(&p.inFlight, 1)
	for {
		max := atomic.LoadInt64(&p.maxSeen)
		if cur <= max || atomic.CompareAndSwapInt64(&p.maxSeen, max, cur) {
			break
		}
	}
	defer atomic.AddInt64(&p.inFlight, -1)
	atomic.AddInt64(&p.calls, 1)
	p.mu.Lock()
	d := 20 * time.Millisecond
	if d2, ok := p.delays[path]; ok {
		d = d2
	}
	err := p.failWith[path]
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &library.MediaProbe{Container: "mp4"}, nil
}

// scanOneDirectory probes concurrently with a pool capped at
// App.ScanConcurrency: with more files than workers the concurrency peak never
// exceeds the pool, and every file is still probed exactly once (the results
// land on the right video).
func TestScanOneDirectoryProbePool(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	const n = 12
	paths := make([]string, n)
	for i := range paths {
		paths[i] = writeVideo(t, dir, "v"+string(rune('a'+i))+".mp4", []byte{byte(i)})
	}
	r.app.ScanConcurrency = 4
	prober := r.app.Prober.(*fakeProber)

	scanDirOnce(t, r, dir, defaultScanOptions())

	if calls := atomic.LoadInt64(&prober.calls); calls != n {
		t.Fatalf("probes = %d, want %d", calls, n)
	}
	if max := atomic.LoadInt64(&prober.maxSeen); max > 4 {
		t.Errorf("concurrency peak = %d, must not exceed the pool size 4", max)
	}
	if max := atomic.LoadInt64(&prober.maxSeen); max < 2 {
		t.Errorf("concurrency peak = %d: the probe phase is expected to run in parallel, not serially", max)
	}
	for i, p := range paths {
		v := getVideoByPath(t, videos, p)
		if v.Filename != "v"+string(rune('a'+i))+".mp4" || v.Container != "mp4" || v.Size == nil || *v.Size != int64(len([]byte{byte(i)})) {
			t.Errorf("probe result / stats landed on the wrong video: %s → %+v", p, v)
		}
	}
}

// A probe error aborts the directory: scanOneDirectory returns it instead of
// writing partial results for the other files.
func TestScanOneDirectoryProbeErrorAborts(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	writeVideo(t, dir, "ok.mp4", []byte("x"))
	bad := writeVideo(t, dir, "bad.mp4", []byte("y"))
	prober := r.app.Prober.(*fakeProber)
	prober.mu.Lock()
	prober.failWith = map[string]error{bad: context.DeadlineExceeded}
	prober.mu.Unlock()

	found, _, err := scanDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	d := library.MediaDirectory{ID: 1, Path: library.MediaPath(dir), Enabled: true}
	err = r.scanOneDirectory(context.Background(), scanQuietHandle{}, 1, d, found, defaultScanOptions())
	if err != context.DeadlineExceeded {
		t.Fatalf("a probe error must abort the directory, got %v", err)
	}
	for _, name := range []string{"ok.mp4", "bad.mp4"} {
		if _, err := videos.FindByPath(context.Background(), 1, library.MediaPath(dir+"/"+name)); err == nil {
			t.Errorf("%s must not be written when the probe phase failed", name)
		}
	}
}
