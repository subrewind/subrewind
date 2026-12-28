// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// The tests below target the session manager's lifecycle: idle cleanup /
// concurrency cap / shutdown cleanup. Nothing is distilled by sleeping: a
// short controlled timeout plus a barrier (poll until the state flips, with an
// upper bound) is used, and within that bound the tests also assert that what
// must NOT happen did not.

// waitUntil polls until cond is true or the timeout passes; false on timeout
// (the test fails with a readable message).
func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *playbackFixture) openSession(v library.Video, plan library.PlaybackPlan, startMs int64) (*StreamSession, bool, error) {
	return f.sessions.Open(context.Background(), 1, &v, plan, startMs)
}

// Construction empties root first: the directories a previous process left are
// orphan files.
func TestStreamSessionsCleansRootOnStart(t *testing.T) {
	root := t.TempDir() + "/streams"
	if err := os.MkdirAll(filepath.Join(root, "stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stale", "index.m3u8"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewStreamSessions(root, &fakeStreamer{}, time.Minute, 2, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Errorf("stale session dirs must be removed on start, got %v", entries)
	}
}

// Concurrency cap: the (max+1)-th distinct-key session is rejected
// (ErrTooManyStreams) without starting ffmpeg; reusing an existing key is not
// limited.
func TestStreamSessionsCap(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	a := f.hevcMkv(1, "a.mkv")
	b := f.hevcMkv(1, "b.mkv")
	c := f.hevcMkv(1, "c.mkv")
	remux := library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}

	if _, _, err := f.openSession(a, remux, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.openSession(b, remux, 0); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.openSession(c, remux, 0)
	if !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("third distinct session: err = %v, want ErrTooManyStreams", err)
	}
	if f.streamer.count() != 2 {
		t.Errorf("ffmpeg calls = %d, want 2 (the rejected request must not start one)", f.streamer.count())
	}
	// An existing key is reused at capacity as usual.
	s, created, err := f.openSession(a, remux, 0)
	if err != nil || created || s == nil {
		t.Errorf("reusing an existing key at capacity: session=%v created=%v err=%v", s, created, err)
	}
	// The same video at a different start is a different key: rejected at capacity too.
	if _, _, err := f.openSession(a, remux, 60_000); !errors.Is(err, ErrTooManyStreams) {
		t.Errorf("a different start at capacity: err = %v, want ErrTooManyStreams", err)
	}
	// A rejected request leaves no directory: root holds only the two accepted
	// sessions' directories.
	entries, _ := os.ReadDir(f.sessions.root)
	if len(entries) != 2 {
		t.Errorf("session dirs = %d, want exactly the 2 accepted sessions", len(entries))
	}
}

// gatingStreamer is a Streamer whose Start blocks until release is closed, and
// signals entered once it is blocked: it keeps a session in the pending state
// for as long as the test needs.
type gatingStreamer struct {
	fakeStreamer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gatingStreamer) Start(ctx context.Context, req library.StreamRequest) (library.StreamSession, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return g.fakeStreamer.Start(ctx, req)
}

// Pending sessions take a slot too: while the first ffmpeg is still starting,
// with max=1 the second distinct key must be rejected — otherwise N concurrent
// first plays could start N ffmpeg processes over the cap.
func TestStreamSessionsPendingCountsAgainstCap(t *testing.T) {
	streamer := &gatingStreamer{entered: make(chan struct{}), release: make(chan struct{})}
	sessions, err := NewStreamSessions(t.TempDir()+"/streams", streamer, time.Minute, 1, 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.Close)
	videos := &memVideos{}
	a := videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Path: "/m/a.mkv", Container: "mkv"})
	b := videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Path: "/m/b.mkv", Container: "mkv"})
	remux := library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}

	first := make(chan error, 1)
	go func() {
		_, _, err := sessions.Open(context.Background(), 1, &a, remux, 0)
		first <- err
	}()
	// The first Open is now inside Start, blocked: pending, not yet registered.
	<-streamer.entered
	if sessions.Count() != 0 {
		t.Fatalf("a pending session must not be registered yet, count = %d", sessions.Count())
	}
	_, _, err = sessions.Open(context.Background(), 1, &b, remux, 0)
	if !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("second key while the first is pending: err = %v, want ErrTooManyStreams", err)
	}
	// Release the first start: it completes and now holds the slot as a
	// registered session; the second key is still rejected.
	close(streamer.release)
	if err := <-first; err != nil {
		t.Fatalf("first open: %v", err)
	}
	if sessions.Count() != 1 {
		t.Fatalf("the released session must be registered, count = %d", sessions.Count())
	}
	if _, _, err := sessions.Open(context.Background(), 1, &b, remux, 0); !errors.Is(err, ErrTooManyStreams) {
		t.Errorf("second key after the first committed: err = %v, want ErrTooManyStreams", err)
	}
	if streamer.count() != 1 {
		t.Errorf("ffmpeg calls = %d, want 1 (the rejected request must not start one)", streamer.count())
	}
}

// Race: N goroutines request distinct keys with max=1 at the same time —
// exactly one succeeds, the rest are rejected, ffmpeg starts once. No sleep: a
// barrier makes every goroutine start together.
func TestStreamSessionsCapUnderRace(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 1)
	const n = 8
	start := make(chan struct{})
	results := make(chan error, n)
	for i := 0; i < n; i++ {
		v := f.hevcMkv(1, "v"+strconv.Itoa(i)+".mkv")
		go func(v library.Video) {
			<-start
			_, _, err := f.sessions.Open(context.Background(), 1, &v, library.PlaybackPlan{Tier: library.TierRemux}, int64(v.ID))
			results <- err
		}(v)
	}
	close(start)
	var ok, rejected int
	for i := 0; i < n; i++ {
		if err := <-results; err == nil {
			ok++
		} else if errors.Is(err, ErrTooManyStreams) {
			rejected++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || rejected != n-1 {
		t.Errorf("ok = %d rejected = %d, want exactly 1 / %d", ok, rejected, n-1)
	}
	if f.streamer.count() != 1 || f.sessions.Count() != 1 {
		t.Errorf("ffmpeg calls = %d sessions = %d, want 1 / 1", f.streamer.count(), f.sessions.Count())
	}
}

// Same key, concurrent, with room for two: with the lock released during
// Start, two Opens of the same key both reach Start (the second finds no
// committed session under the key and a free slot). The one that commits second
// must discard its own session and reuse the first — exactly one registered,
// the loser's process stopped, and both callers get the same session.
func TestStreamSessionsSameKeyConcurrentReusesFirst(t *testing.T) {
	streamer := &gatingStreamer{entered: make(chan struct{}), release: make(chan struct{})}
	sessions, err := NewStreamSessions(t.TempDir()+"/streams", streamer, time.Minute, 2, 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.Close)
	videos := &memVideos{}
	v := videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Path: "/m/a.mkv", Container: "mkv"})
	remux := library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}

	type outcome struct {
		sess    *StreamSession
		created bool
		err     error
	}
	out := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			s, created, err := sessions.Open(context.Background(), 1, &v, remux, 0)
			out <- outcome{s, created, err}
		}()
	}
	// Both Opens reach Start and block there; the first arrival closed entered.
	// Wait until both are inside Start, then release them together.
	<-streamer.entered
	if !waitUntil(time.Second, func() bool { return sessions.pendingCount() == 2 }) {
		t.Fatalf("both Opens must be pending inside Start, pending = %d", sessions.pendingCount())
	}
	close(streamer.release)
	results := make([]outcome, 0, 2)
	for i := 0; i < 2; i++ {
		o := <-out
		if o.err != nil {
			t.Fatalf("same-key Open with room for two must not be rejected: %v", o.err)
		}
		results = append(results, o)
	}
	if results[0].sess.ID != results[1].sess.ID {
		t.Errorf("both callers must get the same session, got %s and %s", results[0].sess.ID, results[1].sess.ID)
	}
	if results[0].created == results[1].created {
		t.Errorf("exactly one caller must see Created=true, got %v and %v", results[0].created, results[1].created)
	}
	if sessions.Count() != 1 || streamer.count() != 2 {
		t.Errorf("sessions = %d ffmpeg calls = %d, want 1 / 2 (the loser is discarded, not un-started)", sessions.Count(), streamer.count())
	}
	// Only the root directory of the surviving session remains.
	entries, _ := os.ReadDir(sessions.root)
	if len(entries) != 1 {
		t.Errorf("session dirs = %d, want exactly the surviving one", len(entries))
	}
}

// pendingCount is the number of sessions being started (test introspection).
func (m *StreamSessions) pendingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending
}

// Idle timeout: watched (Touch) before the deadline it stays alive; after the
// deadline the process is stopped and the directory removed; a Lookup then
// finds nothing.
func TestStreamSessionsIdleTimeout(t *testing.T) {
	const idle = 120 * time.Millisecond
	f := newPlaybackFixture(t, idle, 2)
	v := f.hevcMkv(1, "a.mkv")
	s, _, err := f.openSession(v, library.PlaybackPlan{Tier: library.TierRemux}, 0)
	if err != nil {
		t.Fatal(err)
	}
	procDir := s.Path("index.m3u8")
	if _, err := os.Stat(filepath.Dir(procDir)); err != nil {
		t.Fatal(err)
	}
	// "Watch" every idle/2 for three periods (the interface layer's action =
	// Lookup + serve + Touch): it must stay alive throughout.
	for i := 0; i < 3; i++ {
		time.Sleep(idle / 2)
		if _, ok := f.sessions.Lookup(1, s.ID); !ok {
			t.Fatalf("session must stay alive while being watched (tick %d)", i)
		}
		f.sessions.Touch(1, s.ID)
	}
	// Stop watching: it must be gone within idle + margin.
	if !waitUntil(idle*4, func() bool { return f.sessions.Count() == 0 }) {
		t.Fatal("session must be closed after the idle timeout")
	}
	if _, ok := f.sessions.Lookup(1, s.ID); ok {
		t.Error("a closed session must no longer be found")
	}
	if _, err := os.Stat(procDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("session dir must be removed, stat err = %v", err)
	}
	// The process really was Stopped (the double counts the calls).
	if fs := s.proc.(*fakeStreamSession); fs.stopCount() != 1 {
		t.Errorf("ffmpeg Stop calls = %d, want exactly 1", fs.stopCount())
	}
}

// A key closed by the idle timeout, requested again later: a new session is
// opened (the old process is gone), never the dead one reused.
func TestStreamSessionsReopenAfterIdle(t *testing.T) {
	f := newPlaybackFixture(t, 80*time.Millisecond, 2)
	v := f.hevcMkv(1, "a.mkv")
	first, _, err := f.openSession(v, library.PlaybackPlan{Tier: library.TierRemux}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !waitUntil(time.Second, func() bool { return f.sessions.Count() == 0 }) {
		t.Fatal("session must be closed")
	}
	second, created, err := f.openSession(v, library.PlaybackPlan{Tier: library.TierRemux}, 0)
	if err != nil || !created || second.ID == first.ID {
		t.Errorf("reopen after idle: session=%+v created=%v err=%v, want a fresh session", second, created, err)
	}
}

// Server exit: Close stops every session and removes root; Open / Lookup are
// unusable afterwards. It may be called repeatedly.
func TestStreamSessionsClose(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	a := f.hevcMkv(1, "a.mkv")
	b := f.hevcMkv(1, "b.mkv")
	sa, _, err := f.openSession(a, library.PlaybackPlan{Tier: library.TierRemux}, 0)
	if err != nil {
		t.Fatal(err)
	}
	sb, _, err := f.openSession(b, library.PlaybackPlan{Tier: library.TierTranscode}, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.sessions.Close()
	f.sessions.Close() // idempotent
	if f.sessions.Count() != 0 {
		t.Errorf("sessions after Close = %d", f.sessions.Count())
	}
	if sa.proc.(*fakeStreamSession).stopCount() != 1 || sb.proc.(*fakeStreamSession).stopCount() != 1 {
		t.Error("every ffmpeg must be stopped exactly once on Close")
	}
	if _, err := os.Stat(f.sessions.root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("root must be removed on Close, stat err = %v", err)
	}
	if _, ok := f.sessions.Lookup(1, sa.ID); ok {
		t.Error("Lookup after Close must fail")
	}
	if _, _, err := f.openSession(a, library.PlaybackPlan{Tier: library.TierRemux}, 0); !errors.Is(err, ErrStreamsClosed) {
		t.Errorf("Open after Close: err = %v, want ErrStreamsClosed", err)
	}
	// The second Close in t.Cleanup must not panic either (Close was called
	// twice explicitly above; this only keeps Cleanup safe).
}

// Session ids: 32 hex characters, URL-safe, pairwise distinct.
func TestNewSessionID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := newSessionID()
		if len(id) != 32 {
			t.Fatalf("id %q has %d chars, want 32", id, len(id))
		}
		for _, c := range id {
			if !isHexDigit(byte(c)) {
				t.Fatalf("id %q contains non-hex %q", id, c)
			}
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

// isHexDigit reports whether the byte is a URL-safe lowercase hex digit.
func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
}

// A session whose ffmpeg exited with an error must not be reused: the next
// Open of the same key discards it (stops the process, removes the directory,
// frees the slot) and opens a new one. Otherwise a retried POST /play would
// get a session with a broken playlist / segments, holding a slot until the
// idle timeout.
func TestStreamSessionsDoesNotReuseFailedSession(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 1) // max=1: if the bad session kept the slot the second Open would be rejected
	v := f.hevcMkv(1, "a.mkv")
	plan := library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}

	first, created, err := f.openSession(v, plan, 0)
	if err != nil || !created {
		t.Fatalf("first open: created=%v err=%v", created, err)
	}
	broken := first.proc.(*fakeStreamSession)
	broken.exit(errors.New("ffmpeg: exit status 1: Unknown encoder 'libx264'"))
	oldDir := first.Path("index.m3u8")

	second, created, err := f.openSession(v, plan, 0)
	if err != nil {
		t.Fatalf("second open after failure: %v (the failed session must not hold the slot)", err)
	}
	if !created || second.ID == first.ID {
		t.Fatalf("second open: session=%s created=%v, want a fresh session", second.ID, created)
	}
	if second.proc.(*fakeStreamSession) == broken {
		t.Error("the new session must have a new process")
	}
	if broken.stopCount() != 1 {
		t.Errorf("the failed session's process must be stopped exactly once, got %d", broken.stopCount())
	}
	if _, err := os.Stat(filepath.Dir(oldDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the failed session's dir must be removed, stat err = %v", err)
	}
	if f.streamer.count() != 2 || f.sessions.Count() != 1 {
		t.Errorf("ffmpeg calls = %d sessions = %d, want 2 / 1", f.streamer.count(), f.sessions.Count())
	}
	// The discarded session is not found by id either.
	if _, ok := f.sessions.Lookup(1, first.ID); ok {
		t.Error("the discarded session must no longer be found")
	}
}

// Control: a session that ran to completion (Err == nil, playlist with
// ENDLIST, files complete) is reused as before.
func TestStreamSessionsReusesCompletedSession(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	v := f.hevcMkv(1, "a.mkv")
	plan := library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}
	first, _, err := f.openSession(v, plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := first.proc.(*fakeStreamSession)
	done.exit(nil) // ran to completion

	second, created, err := f.openSession(v, plan, 0)
	if err != nil || created || second.ID != first.ID {
		t.Errorf("completed session must be reused: session=%v created=%v err=%v", second, created, err)
	}
	if f.streamer.count() != 1 {
		t.Errorf("ffmpeg calls = %d, want 1 (no restart)", f.streamer.count())
	}
	if done.stopCount() != 0 {
		t.Error("a reused completed session must not be stopped")
	}
}

// Lookup does not keep a session alive: only Touch (after the interface layer
// actually served a file) refreshes the idle timer. Otherwise a client
// repeatedly requesting a segment that will never appear (out of range,
// misspelled) could keep the session and its ffmpeg alive forever.
func TestStreamSessionsLookupDoesNotKeepAlive(t *testing.T) {
	const idle = 120 * time.Millisecond
	f := newPlaybackFixture(t, idle, 2)
	v := f.hevcMkv(1, "a.mkv")
	s, _, err := f.openSession(v, library.PlaybackPlan{Tier: library.TierRemux}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Only Lookup, no Touch, every idle/3 for four periods: the session must be
	// gone within idle + margin.
	stop := time.Now().Add(idle * 4)
	for time.Now().Before(stop) {
		f.sessions.Lookup(1, s.ID)
		time.Sleep(idle / 3)
	}
	if f.sessions.Count() != 0 {
		t.Fatalf("Lookup alone must not keep the session alive (count = %d)", f.sessions.Count())
	}
	if _, ok := f.sessions.Lookup(1, s.ID); ok {
		t.Error("a closed session must not be found")
	}
	// Touch on a missing session is a no-op (no panic).
	f.sessions.Touch(1, s.ID)
	// Another owner's Touch does not keep it alive either.
	s2, _, err := f.openSession(v, library.PlaybackPlan{Tier: library.TierRemux}, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.sessions.Touch(2, s2.ID)
	if !waitUntil(idle*4, func() bool { return f.sessions.Count() == 0 }) {
		t.Fatal("another owner's Touch must not keep the session alive")
	}
}
