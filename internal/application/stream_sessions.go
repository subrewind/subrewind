// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// ErrTooManyStreams means the concurrent session limit is reached. The server
// has no spare capacity for another playback window right now (a capacity
// problem, not a bad request and not a conflict); it maps to 503
// too_many_streams + Retry-After, and the client tells the user to retry later.
var ErrTooManyStreams = errors.New("too many concurrent streams; retry later")

// ErrStreamsClosed means the session manager is shut down (the server is
// exiting).
var ErrStreamsClosed = fmt.Errorf("%w: stream sessions are closed", domain.ErrForbidden)

// StreamSessions manages the lifecycle of HLS window sessions: one session =
// one ffmpeg process + one directory `<root>/<sessionId>/`. All three cleanup
// paths are needed (a leaked session is this chain's biggest operational risk):
//   - idle timeout: no request for idleTimeout ends the process and removes the
//     directory;
//   - server exit: Close ends every session and removes the whole root;
//   - startup leftovers: NewStreamSessions empties root first (directories left
//     by a hard-killed previous process are owned by nobody).
//
// Concurrency cap max: at most that many ffmpeg processes at any moment; a
// repeated request for the same (owner, video, tier, start) reuses the existing
// session and takes no new slot. Beyond the cap Open returns ErrTooManyStreams
// (503 + Retry-After): an explicit, retryable answer instead of an unbounded
// queue — queuing would hide ffmpeg's start-up cost inside a request that
// returns who knows when.
type StreamSessions struct {
	root         string
	streamer     library.Streamer
	idleTimeout  time.Duration
	max          int
	readAheadSec int
	logger       *slog.Logger

	mu       sync.Mutex
	sessions map[string]*StreamSession
	byKey    map[string]string // session key → sessionId
	// pending counts the sessions being started but not yet committed: they take
	// a slot too (otherwise N concurrent first plays could start N ffmpeg
	// processes over the cap).
	pending int
	closed  bool
}

// StreamSession is one running session and its management state. Exported
// fields are read-only; the rest is only touched under StreamSessions.mu.
type StreamSession struct {
	ID    string
	Owner domain.OwnerID
	Video *library.Video
	Tier  library.PlaybackTier
	// RequestedMs is the start the ticket asked for (part of the session key);
	// the actual window origin is proc.OriginMs().
	RequestedMs int64
	proc        library.StreamSession
	dir         string
	idleTimer   *time.Timer
}

// NewStreamSessions builds the manager. root is the session directory root
// (`<dataDir>/streams`), emptied first and then created: the directories a
// previous process left behind belong to ffmpeg processes long gone and are
// only orphan files. A non-positive idleTimeout falls back to 30s; max below 1
// is clamped to 1.
func NewStreamSessions(root string, streamer library.Streamer, idleTimeout time.Duration, max, readAheadSec int) (*StreamSessions, error) {
	if err := os.RemoveAll(root); err != nil {
		return nil, fmt.Errorf("clean stream dir: %w", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create stream dir: %w", err)
	}
	if idleTimeout <= 0 {
		idleTimeout = 30 * time.Second
	}
	if max < 1 {
		max = 1
	}
	return &StreamSessions{
		root: root, streamer: streamer, idleTimeout: idleTimeout, max: max, readAheadSec: readAheadSec,
		sessions: map[string]*StreamSession{}, byKey: map[string]string{},
	}, nil
}

// SetLogger injects the logger (at wiring time; silent when never injected).
func (m *StreamSessions) SetLogger(l *slog.Logger) { m.logger = l }

func (m *StreamSessions) logWarn(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Warn(msg, args...)
	}
}

// sessionKey is the idempotency key: (owner, video, tier, requested start).
func sessionKey(owner domain.OwnerID, videoID int64, tier library.PlaybackTier, startMs int64) string {
	return fmt.Sprintf("%d/%d/%s/%d", owner, videoID, tier, startMs)
}

// Open returns an existing session for the key or starts a new one. A hit
// refreshes its idle timer and returns created=false.
//
// Liveness is checked before reuse: a session whose ffmpeg exited with an
// error (missing encoder, unreadable source …) must not be reused — its
// playlist / segments are incomplete and it holds a slot. A session whose
// process exited with Err() != nil is dropped on the spot (freeing the slot)
// and a new one is started; a session that ran to completion (Err() == nil,
// playlist carries ENDLIST) is reused as before.
//
// ctx is only used to start ffmpeg; once started, the session outlives the
// request (see library.Streamer.Start). ErrStreamsClosed when the manager is
// closed.
//
// Concurrency: starting ffmpeg (ffprobe included, 1–2 s on a NAS) happens
// outside the lock — holding the lock there would stall every other session's
// Lookup. The slot is reserved under the lock first (the pending count), so the
// cap still holds strictly; a second session started concurrently under the
// same key finds the key taken at commit time, stops itself and reuses the one
// that committed first.
func (m *StreamSessions) Open(ctx domain.Context, owner domain.OwnerID, v *library.Video,
	plan library.PlaybackPlan, startMs int64) (*StreamSession, bool, error) {
	key := sessionKey(owner, v.ID, plan.Tier, startMs)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false, ErrStreamsClosed
	}
	if s, ok := m.reusableLocked(key); ok {
		m.touchLocked(s)
		m.mu.Unlock()
		return s, false, nil
	}
	dead := m.evictFailedLocked(key)
	if len(m.sessions)+m.pending >= m.max {
		m.mu.Unlock()
		if dead != nil {
			m.stop(dead)
		}
		return nil, false, ErrTooManyStreams
	}
	m.pending++
	m.mu.Unlock()
	// Stopping the process and removing the directory happen outside the lock:
	// Stop waits for the process to exit, and waiting under the lock would stall
	// every other request (cleanup included).
	if dead != nil {
		m.stop(dead)
	}

	id := newSessionID()
	dir := filepath.Join(m.root, id)
	proc, err := m.startProc(ctx, owner, v, plan, startMs, id, dir)
	m.mu.Lock()
	m.pending--
	if err != nil {
		m.mu.Unlock()
		return nil, false, err
	}
	s := &StreamSession{
		ID: id, Owner: owner, Video: v, Tier: plan.Tier, RequestedMs: startMs,
		proc: proc, dir: dir,
	}
	if m.closed {
		m.mu.Unlock()
		m.stop(s)
		return nil, false, ErrStreamsClosed
	}
	if first, ok := m.reusableLocked(key); ok {
		// The key was committed while the lock was released: discard the one just
		// started and reuse the first.
		m.mu.Unlock()
		m.stop(s)
		return first, false, nil
	}
	m.sessions[id] = s
	m.byKey[key] = id
	m.touchLocked(s)
	m.mu.Unlock()
	return s, true, nil
}

// startProc creates the session directory and starts ffmpeg; a failure leaves
// no directory behind.
func (m *StreamSessions) startProc(ctx domain.Context, owner domain.OwnerID, v *library.Video,
	plan library.PlaybackPlan, startMs int64, id, dir string) (library.StreamSession, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create session dir: %w", err)
	}
	proc, err := m.streamer.Start(ctx, library.StreamRequest{
		VideoID: v.ID, Src: string(v.Path), Dir: dir, Plan: plan, StartMs: startMs, ReadAheadSec: m.readAheadSec,
	})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return proc, nil
}

// reusableLocked returns the session under key when it exists and has not
// exited with an error. The caller must hold mu.
func (m *StreamSessions) reusableLocked(key string) (*StreamSession, bool) {
	id, ok := m.byKey[key]
	if !ok {
		return nil, false
	}
	s, ok := m.sessions[id]
	if !ok {
		delete(m.byKey, key)
		return nil, false
	}
	if failed(s) {
		return nil, false
	}
	return s, true
}

// evictFailedLocked unmaps the session under key when it exited with an error
// and returns it (the caller stops it outside the lock); nil when there is no
// such session. The caller must hold mu.
func (m *StreamSessions) evictFailedLocked(key string) *StreamSession {
	id, ok := m.byKey[key]
	if !ok {
		return nil
	}
	s, ok := m.sessions[id]
	if !ok {
		delete(m.byKey, key)
		return nil
	}
	if !failed(s) {
		return nil
	}
	m.unlockedRemove(s)
	return s
}

// failed reports whether the session's ffmpeg exited with an error (Done closed
// and Err non-nil). Done not closed (still running) or a normal end (stopped /
// completed) are both false.
func failed(s *StreamSession) bool {
	select {
	case <-s.proc.Done():
		return s.proc.Err() != nil
	default:
		return false
	}
}

// unlockedRemove drops the session from both maps (without stopping the process
// or removing the directory). The caller must hold mu.
func (m *StreamSessions) unlockedRemove(s *StreamSession) {
	delete(m.sessions, s.ID)
	delete(m.byKey, sessionKey(s.Owner, s.Video.ID, s.Tier, s.RequestedMs))
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
}

// touchLocked restarts the session's idle timer; when it fires the session is
// closed. The caller must hold mu.
func (m *StreamSessions) touchLocked(s *StreamSession) {
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.idleTimer = time.AfterFunc(m.idleTimeout, func() { m.close(s.ID) })
}

// Lookup returns the session of an owner by id: false when it does not exist or
// belongs to another owner (authorization as usual — a sessionId leaks no
// existence). It is read-only and does NOT refresh the idle timer: only Touch
// does, after a session file was actually served — otherwise a client repeatedly
// requesting a segment that will never appear (out of range, misspelled) could
// keep the session and its ffmpeg alive forever, burning CPU on transcode.
func (m *StreamSessions) Lookup(owner domain.OwnerID, id string) (*StreamSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || s.Owner != owner {
		return nil, false
	}
	return s, true
}

// Touch refreshes the idle timer of a session: the caller invokes it after a
// session file was actually sent to the client (after Lookup). No effect when
// the session no longer exists.
func (m *StreamSessions) Touch(owner domain.OwnerID, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || s.Owner != owner {
		return
	}
	m.touchLocked(s)
}

// Close ends every session and removes root (called on server exit). It may be
// called repeatedly.
func (m *StreamSessions) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	sessions := make([]*StreamSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.sessions = map[string]*StreamSession{}
	m.byKey = map[string]string{}
	m.mu.Unlock()
	for _, s := range sessions {
		m.stop(s)
	}
	if err := os.RemoveAll(m.root); err != nil {
		m.logWarn("streams: remove root failed", "err", err)
	}
}

// close ends one session (idle timeout). Idempotent: a session somebody else
// already ended is not processed again.
func (m *StreamSessions) close(id string) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		m.unlockedRemove(s)
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	m.stop(s)
}

// stop stops the process and removes the directory; the log carries the
// process's exit reason (a non-zero ffmpeg exit is the diagnostic entry point).
func (m *StreamSessions) stop(s *StreamSession) {
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.proc.Stop()
	if err := s.proc.Err(); err != nil {
		m.logWarn("streams: ffmpeg exited with error", "session", s.ID, "video", s.Video.ID, "err", err)
	}
	if err := os.RemoveAll(s.dir); err != nil {
		m.logWarn("streams: remove session dir failed", "session", s.ID, "err", err)
	}
}

// Count returns the number of live sessions (tests and diagnostics).
func (m *StreamSessions) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// Path returns the path of a file inside the session directory (it only joins
// the path; existence is not checked).
func (s *StreamSession) Path(name string) string { return filepath.Join(s.dir, name) }

// OriginMs is the window origin (original timeline, milliseconds), taken from
// the underlying stream session.
func (s *StreamSession) OriginMs() int64 { return s.proc.OriginMs() }

// Done closes when ffmpeg exits (source exhausted, stopped, or error).
func (s *StreamSession) Done() <-chan struct{} { return s.proc.Done() }

// newSessionID returns a URL-safe session id from 16 random bytes (hex, 32
// characters): it appears in the contract's URL path, so it must not contain
// characters that need escaping such as / and +, and it must be unguessable
// (the owner check in Lookup is the second line of defense).
func newSessionID() string {
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		// A failing crypto/rand means the entropy source is broken on a modern
		// system; fall back to a timestamp only so playback is not unavailable
		// as a whole.
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
