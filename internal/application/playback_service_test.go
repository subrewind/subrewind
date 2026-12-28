// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// memVideos is an in-memory video repository, isolated by owner (another
// owner's video is as good as absent). put overwrites by ID.
type memVideos struct {
	mu     sync.Mutex
	videos []library.Video
}

func (r *memVideos) put(v library.Video) library.Video {
	r.mu.Lock()
	defer r.mu.Unlock()
	v.ID = int64(len(r.videos)) + 1
	r.videos = append(r.videos, v)
	return v
}

func (r *memVideos) Get(_ domain.Context, owner domain.OwnerID, id int64) (*library.Video, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.videos {
		if r.videos[i].ID == id && r.videos[i].OwnerID == owner {
			v := r.videos[i]
			return &v, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memVideos) FindByPath(_ domain.Context, owner domain.OwnerID, path library.MediaPath) (*library.Video, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.videos {
		if r.videos[i].Path == path && r.videos[i].OwnerID == owner {
			v := r.videos[i]
			return &v, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memVideos) FindByFingerprint(_ domain.Context, _ domain.OwnerID, _ string) (*library.Video, error) {
	return nil, domain.ErrNotFound
}

func (r *memVideos) List(_ domain.Context, owner domain.OwnerID, _ library.VideoQuery, cur library.Cursor) ([]library.Video, library.Cursor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []library.Video
	for _, v := range r.videos {
		if v.OwnerID == owner && v.ID > cur.Value {
			out = append(out, v)
		}
	}
	return out, library.Cursor{}, nil
}

// Save overwrites by ID (appends when the ID is 0).
func (r *memVideos) Save(_ domain.Context, v *library.Video) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v.ID == 0 {
		v.ID = int64(len(r.videos)) + 1
		r.videos = append(r.videos, *v)
		return nil
	}
	for i := range r.videos {
		if r.videos[i].ID == v.ID {
			r.videos[i] = *v
		}
	}
	return nil
}

func (r *memVideos) DeleteByDirectory(_ domain.Context, _ domain.OwnerID, _ int64) (int64, error) {
	return 0, nil
}

func (r *memVideos) DeleteByID(_ domain.Context, owner domain.OwnerID, id int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.videos {
		if r.videos[i].ID == id && r.videos[i].OwnerID == owner {
			r.videos = append(r.videos[:i], r.videos[i+1:]...)
			return 1, nil
		}
	}
	return 0, nil
}

// fakeStreamSession is the underlying session of the StreamSessions tests:
// Stop counts and closes Done (in the real session the goroutine waiting on
// the process closes Done; the double has no process, so Stop is "the exit").
// exit simulates ffmpeg exiting by itself: a non-nil err is an abnormal exit
// (the manager treats it as a failed session and does not reuse it), nil is a
// normal completion.
type fakeStreamSession struct {
	originMs int64
	done     chan struct{}
	mu       sync.Mutex
	stops    int
	err      error // written by exit, read-only after Done is closed
}

func (s *fakeStreamSession) OriginMs() int64       { return s.originMs }
func (s *fakeStreamSession) Done() <-chan struct{} { return s.done }
func (s *fakeStreamSession) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
func (s *fakeStreamSession) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stops++
	select {
	case <-s.done:
	default:
		close(s.done)
	}
}

// exit simulates ffmpeg exiting: records the reason and closes Done.
func (s *fakeStreamSession) exit(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
	select {
	case <-s.done:
	default:
		close(s.done)
	}
}

// stopCount is how many times Stop was called (readable from any goroutine).
func (s *fakeStreamSession) stopCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stops
}

// fakeStreamer is the Streamer double: it records every request, lands the
// origin 5 s before the request for remux (the keyframe rule), and can block
// on the started channel as a barrier (the cap test uses it to keep the first
// session "still starting").
type fakeStreamer struct {
	mu       sync.Mutex
	requests []library.StreamRequest
	started  chan library.StreamRequest // may be nil
	nextErr  error                      // may be nil: the next Start returns it
}

func (f *fakeStreamer) Start(_ domain.Context, req library.StreamRequest) (library.StreamSession, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	err := f.nextErr
	f.nextErr = nil
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	origin := req.StartMs
	if req.Plan.Tier == library.TierRemux {
		origin -= 5000
	}
	if f.started != nil {
		f.started <- req
	}
	return &fakeStreamSession{originMs: origin, done: make(chan struct{})}, nil
}

func (f *fakeStreamer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// playbackFixture bundles the play use case with the session manager doubles.
// max defaults to 2.
type playbackFixture struct {
	t        *testing.T
	videos   *memVideos
	streamer *fakeStreamer
	sessions *StreamSessions
	svc      *PlaybackService
}

func newPlaybackFixture(t *testing.T, idle time.Duration, max int) *playbackFixture {
	t.Helper()
	f := &playbackFixture{t: t, videos: &memVideos{}, streamer: &fakeStreamer{}}
	sessions, err := NewStreamSessions(t.TempDir()+"/streams", f.streamer, idle, max, 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.Close)
	f.sessions = sessions
	f.svc = NewPlaybackService(f.videos, sessions)
	return f
}

func (f *playbackFixture) hevcMkv(owner domain.OwnerID, name string) library.Video {
	f.t.Helper()
	return f.videos.put(library.Video{
		OwnerID: owner, Source: library.SourceLocal, Path: library.MediaPath("/m/" + name),
		Filename: name, Container: "mkv", VideoCodec: "hevc", AudioCodec: "aac",
	})
}

var safariCaps = library.Capabilities{
	Containers:  map[string]bool{"mp4": true},
	VideoCodecs: map[string]bool{"h264": true, "hevc": true},
	AudioCodecs: map[string]bool{"aac": true},
}
var chromiumCaps = library.Capabilities{
	Containers:  map[string]bool{"mp4": true},
	VideoCodecs: map[string]bool{"h264": true},
	AudioCodecs: map[string]bool{"aac": true},
}

func (f *playbackFixture) play(owner domain.OwnerID, videoID, startMs int64, caps library.Capabilities) (*PlaybackTicket, error) {
	return f.svc.Play(context.Background(), owner, videoID, PlaybackInput{StartMs: startMs, Caps: caps})
}

// Unknown video, another owner's video, a record without a path: all ErrNotFound,
// no ffmpeg started.
func TestPlayNotFound(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	other := f.hevcMkv(2, "b.mkv")
	noPath := f.videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Filename: "n.mkv", Container: "mkv", VideoCodec: "hevc"})
	for name, id := range map[string]int64{"unknown": 999, "other owner": other.ID, "no path": noPath.ID} {
		if _, err := f.play(1, id, 0, chromiumCaps); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
	if f.streamer.count() != 0 {
		t.Errorf("ffmpeg must not start for unplayable videos, got %d call(s)", f.streamer.count())
	}
	if f.sessions.Count() != 0 {
		t.Errorf("no session may be open, got %d", f.sessions.Count())
	}
}

// original: the original-file URL, startMs = the request (negative → 0), no
// session.
func TestPlayOriginal(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	v := f.hevcMkv(1, "a.mkv")

	ticket, err := f.play(1, v.ID, -5, library.Capabilities{})
	if err != nil {
		t.Fatalf("play without caps: %v", err)
	}
	if ticket.Tier != library.TierOriginal || ticket.URL != "/api/v1/videos/"+itoa(v.ID)+"/stream" || ticket.StartMs != 0 || ticket.Created {
		t.Errorf("ticket = %+v", ticket)
	}
	// Fully satisfied caps are original too.
	ticket, err = f.play(1, v.ID, 12000, library.Capabilities{Containers: map[string]bool{"mkv": true}, VideoCodecs: map[string]bool{"hevc": true}, AudioCodecs: map[string]bool{"aac": true}})
	if err != nil || ticket.Tier != library.TierOriginal || ticket.StartMs != 12000 {
		t.Errorf("fully satisfied caps: ticket = %+v err = %v, want original at 12000", ticket, err)
	}
	if f.streamer.count() != 0 {
		t.Errorf("original must not start ffmpeg, got %d call(s)", f.streamer.count())
	}
}

// remux: the ticket's startMs is the real landing point (the keyframe before
// the request), not the request; the URL points at the playlist.
func TestPlayRemuxTicketCarriesWindowOrigin(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	v := f.hevcMkv(1, "a.mkv")

	ticket, err := f.play(1, v.ID, 600_000, safariCaps)
	if err != nil {
		t.Fatalf("play: %v", err)
	}
	if ticket.Tier != library.TierRemux {
		t.Fatalf("tier = %s, want remux", ticket.Tier)
	}
	if ticket.StartMs != 595_000 {
		t.Errorf("startMs = %d, want the keyframe landing point 595000 (not the request 600000)", ticket.StartMs)
	}
	wantURL := "/api/v1/videos/" + itoa(v.ID) + "/play/" + ticket.SessionID + "/index.m3u8"
	if ticket.URL != wantURL || ticket.SessionID == "" || !ticket.Created {
		t.Errorf("ticket = %+v, want url %s", ticket, wantURL)
	}
	// ffmpeg receives the requested start (it lands the keyframe itself) and
	// the session directory.
	req := f.streamer.requests[0]
	if req.StartMs != 600_000 || req.Plan.Tier != library.TierRemux || req.Src != string(v.Path) || req.Dir == "" {
		t.Errorf("stream request = %+v", req)
	}
	if _, err := os.Stat(req.Dir); err != nil {
		t.Errorf("session dir must exist before ffmpeg starts: %v", err)
	}
}

// transcode: startMs = the request (exact seek).
func TestPlayTranscodeTicketStartsAtRequest(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	v := f.hevcMkv(1, "a.mkv")

	ticket, err := f.play(1, v.ID, 600_000, chromiumCaps)
	if err != nil {
		t.Fatalf("play: %v", err)
	}
	if ticket.Tier != library.TierTranscode || ticket.StartMs != 600_000 {
		t.Errorf("ticket = %+v, want transcode at 600000", ticket)
	}
	if req := f.streamer.requests[0]; req.Plan.Tier != library.TierTranscode || req.Plan.CopyVideo || !req.Plan.CopyAudio || req.ReadAheadSec != 30 {
		t.Errorf("stream request = %+v, want video re-encoded, audio copied, read-ahead 30", req)
	}
}

// Idempotency: the same (owner, video, tier, start) reuses the session (no
// new ffmpeg, Created=false); a different tier or start opens another one.
func TestPlayIsIdempotentPerKey(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 3)
	v := f.hevcMkv(1, "a.mkv")

	first, err := f.play(1, v.ID, 600_000, safariCaps)
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.play(1, v.ID, 600_000, safariCaps)
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionID != first.SessionID || second.Created {
		t.Fatalf("second call: %+v, want the same session %s without Created", second, first.SessionID)
	}
	if f.streamer.count() != 1 || f.sessions.Count() != 1 {
		t.Errorf("ffmpeg calls = %d sessions = %d, want 1 / 1", f.streamer.count(), f.sessions.Count())
	}
	// A different start → a new session.
	other, err := f.play(1, v.ID, 700_000, safariCaps)
	if err != nil {
		t.Fatal(err)
	}
	if other.SessionID == first.SessionID || !other.Created {
		t.Errorf("a different start must open a new session: %+v", other)
	}
	// The same start, a different tier (different caps) → a new session.
	tc, err := f.play(1, v.ID, 600_000, chromiumCaps)
	if err != nil {
		t.Fatal(err)
	}
	if tc.SessionID == first.SessionID || tc.Tier != library.TierTranscode {
		t.Errorf("a different tier must open a new session: %+v", tc)
	}
	if f.streamer.count() != 3 {
		t.Errorf("ffmpeg calls = %d, want 3", f.streamer.count())
	}
}

// Sessions are isolated by owner: owner 2 cannot look up the same sessionId;
// owner 2's own request opens its own session.
func TestPlaySessionsAreOwnerScoped(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 3)
	a := f.hevcMkv(1, "a.mkv")
	first, err := f.play(1, a.ID, 0, safariCaps)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.sessions.Lookup(2, first.SessionID); ok {
		t.Error("another owner must not see the session")
	}
	if _, ok := f.sessions.Lookup(1, first.SessionID); !ok {
		t.Error("the owner must see its own session")
	}
	b := f.hevcMkv(2, "b.mkv")
	second, err := f.play(2, b.ID, 0, safariCaps)
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionID == first.SessionID {
		t.Error("each owner gets its own session")
	}
}

// Caps that cannot play "what this tier delivers" → ErrUnsupportedCapabilities,
// no ffmpeg. The decision is per tier: remux re-encodes nothing (needs no h264);
// an audio-only transcode needs no h264; a video transcode needs h264 + aac.
// The window stream's container is always fMP4 (judged as mp4).
func TestPlayRejectsUnsatisfiableCapabilities(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 4) // four satisfiable requests, one session each
	v := f.hevcMkv(1, "a.mkv")
	ac3 := f.videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Path: "/m/ac3.mkv", Filename: "ac3.mkv", Container: "mkv", VideoCodec: "h264", AudioCodec: "ac3"})
	silent := f.videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Path: "/m/silent.mkv", Filename: "silent.mkv", Container: "mkv", VideoCodec: "hevc"})

	// hevc-only video caps: mkv not accepted → remux, no h264 needed, served.
	ticket, err := f.play(1, v.ID, 0, library.Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"hevc": true}})
	if err != nil || ticket.Tier != library.TierRemux {
		t.Fatalf("hevc-only caps must still get a remux: %+v %v", ticket, err)
	}
	// h264 video accepted, ac3 not: only audio is re-encoded to aac, the client
	// accepts aac → satisfied.
	ticket, err = f.play(1, ac3.ID, 0, chromiumCaps)
	if err != nil || ticket.Tier != library.TierTranscode {
		t.Fatalf("ac3 source with aac caps: %+v %v", ticket, err)
	}
	// A video without an audio track is not judged on the audio set.
	if ticket, err = f.play(1, silent.ID, 0, library.Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"hevc": true}, AudioCodecs: map[string]bool{"opus": true}}); err != nil || ticket.Tier != library.TierRemux {
		t.Errorf("silent video must not be judged on audio: %+v %v", ticket, err)
	}

	unsatisfiable := map[string]struct {
		video int64
		caps  library.Capabilities
	}{
		// Only audio re-encoded (ac3 → aac), the client does not accept aac.
		"audio re-encode to aac not accepted": {ac3.ID, library.Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"h264": true}, AudioCodecs: map[string]bool{"opus": true}}},
		// Video re-encoded to h264, the client does not accept h264.
		"video re-encode to h264 not accepted": {v.ID, library.Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"vp9": true}, AudioCodecs: map[string]bool{"aac": true}}},
		// On a video re-encode the audio becomes aac too: no audio track → not
		// judged; an audio track the client does not accept → unsatisfiable.
		"full re-encode, aac not accepted": {v.ID, library.Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"h264": true}, AudioCodecs: map[string]bool{"opus": true}}},
		// mp4 not accepted: the HLS fMP4 segments cannot be served (remux included).
		"fMP4 container not accepted": {v.ID, library.Capabilities{Containers: map[string]bool{"webm": true}, VideoCodecs: map[string]bool{"h264": true, "hevc": true}, AudioCodecs: map[string]bool{"aac": true}}},
	}
	for name, tc := range unsatisfiable {
		if _, err := f.play(1, tc.video, 0, tc.caps); !errors.Is(err, ErrUnsupportedCapabilities) {
			t.Errorf("%s: err = %v, want ErrUnsupportedCapabilities", name, err)
		}
	}
	// Control: full re-encode on a video without audio, the client does not
	// accept aac — there is no audio to encode, satisfied.
	if ticket, err = f.play(1, silent.ID, 0, library.Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"h264": true}}); err != nil || ticket.Tier != library.TierTranscode {
		t.Errorf("silent video with h264-only caps: %+v %v, want transcode", ticket, err)
	}
	if f.streamer.count() != 4 {
		t.Errorf("ffmpeg calls = %d, want 4 (only the satisfiable requests)", f.streamer.count())
	}
}

// Without the session manager wired: original works, the other tiers report an
// error instead of panicking.
func TestPlayWithoutSessions(t *testing.T) {
	videos := &memVideos{}
	svc := NewPlaybackService(videos, nil)
	v := videos.put(library.Video{OwnerID: 1, Source: library.SourceLocal, Path: "/m/a.mkv", Filename: "a.mkv", Container: "mkv", VideoCodec: "hevc", AudioCodec: "aac"})
	if _, err := svc.Play(context.Background(), 1, v.ID, PlaybackInput{}); err != nil {
		t.Fatalf("original without sessions: %v", err)
	}
	if _, err := svc.Play(context.Background(), 1, v.ID, PlaybackInput{Caps: safariCaps}); err == nil {
		t.Fatal("remux without sessions must fail")
	}
}

// ffmpeg fails to start: the error is returned as is, no session is registered
// and no directory is left behind.
func TestPlayStreamerFailureLeavesNoSession(t *testing.T) {
	f := newPlaybackFixture(t, time.Minute, 2)
	v := f.hevcMkv(1, "a.mkv")
	f.streamer.nextErr = errors.New("start ffmpeg: no such file")

	if _, err := f.play(1, v.ID, 0, safariCaps); err == nil {
		t.Fatal("streamer failure must fail the ticket")
	}
	if f.sessions.Count() != 0 {
		t.Errorf("no session may remain, got %d", f.sessions.Count())
	}
	entries, _ := os.ReadDir(f.sessions.root)
	if len(entries) != 0 {
		t.Errorf("no session dir may remain, got %d entries", len(entries))
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
