// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
	infmedia "github.com/subrewind/subrewind/internal/infrastructure/media"
)

// playFixture is the test fixture for play tickets / window sessions / media
// streams: a fully wired server (temporary database), sessions on a real ffmpeg
// (tests that need it skip when absent), and a bootstrapped account with a
// token (owner is always 1).
type playFixture struct {
	t     *testing.T
	s     *Server
	app   *application.App
	token string
	dir   string // temporary directory holding the source files
}

func newPlayFixture(t *testing.T) *playFixture {
	t.Helper()
	s, app, _ := newTestServerWithDB(t, domain.RealClock())
	token, _ := bootstrapAndGetToken(t, s.router)
	return &playFixture{t: t, s: s, app: app, token: token, dir: t.TempDir()}
}

// withRealStreamer wires real ffmpeg sessions (30 s idle, 2 concurrent); it
// returns false when ffmpeg is not installed.
func (f *playFixture) withRealStreamer() bool {
	f.t.Helper()
	ffmpeg, ffprobe, ok := lookPathFFmpeg()
	if !ok {
		return false
	}
	if err := f.app.SetPlayback(filepath.Join(f.t.TempDir(), "streams"),
		infmedia.NewStreamer(ffmpeg, infmedia.HWAccelNone, "").WithProbe(ffprobe), 30*time.Second, 2, 30); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(f.app.StreamSessions.Close)
	return true
}

func lookPathFFmpeg() (string, string, bool) {
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	return ffmpeg, ffprobe, true
}

// seedVideo writes a local video row and drops a same-named source file into
// dir (any content; it is not probed).
func (f *playFixture) seedVideo(name, container, videoCodec, audioCodec string) *library.Video {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte("source-bytes-"+name), 0o644); err != nil {
		f.t.Fatal(err)
	}
	v := &library.Video{
		OwnerID: 1, Source: library.SourceLocal, Path: library.MediaPath(filepath.Join(f.dir, name)),
		Filename: name, Container: container, VideoCodec: videoCodec, AudioCodec: audioCodec,
		State: library.VideoUnchanged, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	if err := f.app.Repos.Videos.Save(context.Background(), v); err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *playFixture) post(videoID int64, body any) (*httptest.ResponseRecorder, map[string]any) {
	f.t.Helper()
	return doJSON(f.t, f.s.router, "POST", "/api/v1/videos/"+strconv.FormatInt(videoID, 10)+"/play", f.token, body, nil, nil)
}

func (f *playFixture) get(path string) *httptest.ResponseRecorder {
	f.t.Helper()
	rec, _ := doJSON(f.t, f.s.router, "GET", path, f.token, nil, nil, nil)
	return rec
}

// postRaw sends a raw request body (to test broken JSON).
func (f *playFixture) postRaw(path, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest("POST", path, bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	f.s.router.ServeHTTP(rr, req)
	return rr
}

// No declared capabilities (empty body / only startMs): original, 200, the url
// is the original file stream, startMs is the requested value. No session.
func TestPlayEndpointOriginalWithoutCaps(t *testing.T) {
	f := newPlayFixture(t)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	if !f.withRealStreamer() {
		t.Log("ffmpeg not found; original path needs no ffmpeg, continuing")
	}

	rec, body := f.post(v.ID, map[string]any{"startMs": 12_000})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %v)", rec.Code, body)
	}
	if body["mode"] != "original" || body["url"] != "/api/v1/videos/"+strconv.FormatInt(v.ID, 10)+"/stream" {
		t.Errorf("body = %v", body)
	}
	if ms, _ := body["startMs"].(float64); int64(ms) != 12_000 {
		t.Errorf("startMs = %v, want 12000", body["startMs"])
	}
	// An empty body works too (startMs defaults to 0).
	rec, body = f.post(v.ID, nil)
	if rec.Code != http.StatusOK || body["startMs"] != float64(0) {
		t.Errorf("empty body: %d %v", rec.Code, body)
	}
	if f.app.StreamSessions != nil && f.app.StreamSessions.Count() != 0 {
		t.Errorf("original must not open a session, got %d", f.app.StreamSessions.Count())
	}
}

// Fully covered capabilities (mkv + hevc + aac): original as well.
func TestPlayEndpointOriginalWhenFullySatisfied(t *testing.T) {
	f := newPlayFixture(t)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	rec, body := f.post(v.ID, map[string]any{"containers": []string{"mkv"}, "videoCodecs": []string{"hevc"}, "audioCodecs": []string{"aac"}})
	if rec.Code != http.StatusOK || body["mode"] != "original" {
		t.Fatalf("fully satisfied caps: %d %v", rec.Code, body)
	}
}

// remux (Safari's declaration): 201 + manifest url + window origin (keyframe
// landing); the repeated request is 200 reusing the same session; manifest /
// init / segment are served with no-store, auth is enforced, someone else's
// sessionId is 404, an unknown session is 404.
func TestPlayEndpointRemuxSession(t *testing.T) {
	f := newPlayFixture(t)
	if !f.withRealStreamer() {
		t.Skip("ffmpeg / ffprobe not found")
	}
	v := f.seedVideo("src.mkv", "mkv", "hevc", "aac")
	// A real sample for ffmpeg to read: one keyframe per second, 12 s total.
	if err := makeFFmpegSample(filepath.Join(f.dir, "src.mkv")); err != nil {
		t.Skipf("cannot make sample: %v", err)
	}
	safari := map[string]any{"startMs": 3600, "containers": []string{"MP4"}, "videoCodecs": []string{"h264", " HEVC "}, "audioCodecs": []string{"aac"}}

	rec, body := f.post(v.ID, safari)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 for a new session (body %v)", rec.Code, body)
	}
	if body["mode"] != "remux" {
		t.Fatalf("mode = %v, want remux", body["mode"])
	}
	if ms, _ := body["startMs"].(float64); int64(ms) != 3000 {
		t.Errorf("startMs = %v, want the keyframe landing 3000 (request 3600)", body["startMs"])
	}
	url, _ := body["url"].(string)
	wantPrefix := "/api/v1/videos/" + strconv.FormatInt(v.ID, 10) + "/play/"
	if !strings.HasPrefix(url, wantPrefix) || !strings.HasSuffix(url, "/index.m3u8") {
		t.Fatalf("url = %q", url)
	}
	sessionID := strings.TrimSuffix(strings.TrimPrefix(url, wantPrefix), "/index.m3u8")
	if len(sessionID) != 32 {
		t.Errorf("sessionId = %q", sessionID)
	}
	// Idempotent: the same key is reused → 200.
	rec, again := f.post(v.ID, safari)
	if rec.Code != http.StatusOK || again["url"] != url {
		t.Fatalf("repeat: %d %v, want 200 with the same url %q", rec.Code, again, url)
	}
	if f.app.StreamSessions.Count() != 1 {
		t.Errorf("sessions = %d, want 1", f.app.StreamSessions.Count())
	}

	// Manifest: available once the first segment exists, HLS Content-Type, no-store.
	base := "/api/v1/videos/" + strconv.FormatInt(v.ID, 10) + "/play/" + sessionID
	rec = f.get(base + "/index.m3u8")
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/vnd.apple.mpegurl") {
		t.Errorf("playlist Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("playlist Cache-Control = %q", cc)
	}
	if !strings.Contains(rec.Body.String(), "#EXT-X-PLAYLIST-TYPE:EVENT") {
		t.Errorf("playlist body = %s", rec.Body.String())
	}
	// init and the first segment.
	rec = f.get(base + "/init.mp4")
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "video/mp4") {
		t.Errorf("init: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = f.get(base + "/seg_000.m4s")
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "video/iso.segment") {
		t.Errorf("segment 0: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	// A segment not produced: ffmpeg finishes the 12 s source, so segment 100
	// never appears → short wait, then 404.
	rec = f.get(base + "/seg_100.m4s")
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing segment: %d, want 404", rec.Code)
	}
	// Auth: no token → 401; unknown session → 404.
	req := httptest.NewRequest("GET", base+"/index.m3u8", nil)
	rr := httptest.NewRecorder()
	f.s.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("without token: %d, want 401", rr.Code)
	}
	rec = f.get("/api/v1/videos/" + strconv.FormatInt(v.ID, 10) + "/play/" + strings.Repeat("0", 32) + "/index.m3u8")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown session: %d, want 404", rec.Code)
	}
	// A file name outside the contract is 404 (no route matches).
	rec = f.get(base + "/index.m3u8.bak")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown file name: %d, want 404", rec.Code)
	}
}

// Session files are served on the cookie channel too (what <video> / hls.js
// send same-origin).
func TestPlaySessionFilesViaCookie(t *testing.T) {
	f := newPlayFixture(t)
	if !f.withRealStreamer() {
		t.Skip("ffmpeg / ffprobe not found")
	}
	v := f.seedVideo("src.mkv", "mkv", "hevc", "aac")
	if err := makeFFmpegSample(filepath.Join(f.dir, "src.mkv")); err != nil {
		t.Skipf("cannot make sample: %v", err)
	}
	_, body := f.post(v.ID, map[string]any{"containers": []string{"mp4"}, "videoCodecs": []string{"h264", "hevc"}, "audioCodecs": []string{"aac"}})
	url, _ := body["url"].(string)
	if url == "" {
		t.Fatalf("no url: %v", body)
	}
	req := httptest.NewRequest("GET", url, nil)
	req.AddCookie(&http.Cookie{Name: "sr_token", Value: f.token})
	rr := httptest.NewRecorder()
	f.s.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("playlist via cookie: %d %s", rr.Code, rr.Body.String())
	}
}

// transcode (Chromium's declaration): 201, startMs is the requested value
// (exact seek).
func TestPlayEndpointTranscodeExactStart(t *testing.T) {
	f := newPlayFixture(t)
	if !f.withRealStreamer() {
		t.Skip("ffmpeg / ffprobe not found")
	}
	v := f.seedVideo("src.mkv", "mkv", "hevc", "aac")
	if err := makeFFmpegSample(filepath.Join(f.dir, "src.mkv")); err != nil {
		t.Skipf("cannot make sample: %v", err)
	}
	rec, body := f.post(v.ID, map[string]any{"startMs": 3600, "containers": []string{"mp4"}, "videoCodecs": []string{"h264"}, "audioCodecs": []string{"aac"}})
	if rec.Code != http.StatusCreated || body["mode"] != "transcode" {
		t.Fatalf("transcode: %d %v", rec.Code, body)
	}
	if ms, _ := body["startMs"].(float64); int64(ms) != 3600 {
		t.Errorf("startMs = %v, want the exact request 3600", body["startMs"])
	}
}

// Unsatisfiable capabilities → 422 unsupported_capabilities; broken JSON →
// 422; unknown video → 404.
func TestPlayEndpointRejects(t *testing.T) {
	f := newPlayFixture(t)
	f.withRealStreamer()
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")

	rec, body := f.post(v.ID, map[string]any{"containers": []string{"webm"}, "videoCodecs": []string{"h264"}, "audioCodecs": []string{"aac"}})
	if rec.Code != http.StatusUnprocessableEntity || body["code"] != "unsupported_capabilities" {
		t.Errorf("unsatisfiable: %d %v, want 422 unsupported_capabilities", rec.Code, body)
	}
	rec = f.postRaw("/api/v1/videos/"+strconv.FormatInt(v.ID, 10)+"/play", "{not json")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("bad json: %d, want 422", rec.Code)
	}
	rec, body = f.post(999, nil)
	if rec.Code != http.StatusNotFound || body["code"] != "not_found" {
		t.Errorf("unknown video: %d %v", rec.Code, body)
	}
}

// Concurrency cap: a third session with a different key → 503
// too_many_streams + Retry-After; reusing an existing session is not limited.
func TestPlayEndpointCapacityIs503(t *testing.T) {
	f := newPlayFixture(t)
	if !f.withRealStreamer() {
		t.Skip("ffmpeg / ffprobe not found")
	}
	a := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	b := f.seedVideo("b.mkv", "mkv", "hevc", "aac")
	if err := makeFFmpegSample(filepath.Join(f.dir, "a.mkv")); err != nil {
		t.Skipf("cannot make sample: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "b.mkv"), mustRead(filepath.Join(f.dir, "a.mkv")), 0o644); err != nil {
		t.Fatal(err)
	}
	caps := map[string]any{"containers": []string{"mp4"}, "videoCodecs": []string{"h264", "hevc"}, "audioCodecs": []string{"aac"}}
	for _, id := range []int64{a.ID, b.ID} {
		if rec, body := f.post(id, caps); rec.Code != http.StatusCreated {
			t.Fatalf("video %d: %d %v", id, rec.Code, body)
		}
	}
	// The third key (same video, different start).
	rec, body := f.post(a.ID, map[string]any{"startMs": 5000, "containers": []string{"mp4"}, "videoCodecs": []string{"h264", "hevc"}, "audioCodecs": []string{"aac"}})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("third session: %d, want 503 (body %v)", rec.Code, body)
	}
	if body["code"] != "too_many_streams" || rec.Header().Get("Retry-After") == "" {
		t.Errorf("body = %v Retry-After = %q", body, rec.Header().Get("Retry-After"))
	}
	// Reusing the first key works as usual.
	if rec, _ := f.post(a.ID, caps); rec.Code != http.StatusOK {
		t.Errorf("reuse at capacity: %d, want 200", rec.Code)
	}
}

// Without window sessions wired (a build with no ffmpeg): original works; a
// tier that needs a session is 500; the session file endpoints are 500.
func TestPlayEndpointWithoutSessions(t *testing.T) {
	f := newPlayFixture(t)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	if rec, _ := f.post(v.ID, nil); rec.Code != http.StatusOK {
		t.Errorf("original without sessions: %d", rec.Code)
	}
	rec, _ := f.post(v.ID, map[string]any{"containers": []string{"mp4"}, "videoCodecs": []string{"h264", "hevc"}})
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("remux without sessions: %d, want 500", rec.Code)
	}
	if rec := f.get("/api/v1/videos/" + strconv.FormatInt(v.ID, 10) + "/play/" + strings.Repeat("0", 32) + "/index.m3u8"); rec.Code != http.StatusInternalServerError {
		t.Errorf("session file without sessions: %d, want 500", rec.Code)
	}
}

// The video DTO carries no playback; stream returns the original file for any
// local video (Range supported).
func TestVideoDTOAndStreamWithoutPlayback(t *testing.T) {
	f := newPlayFixture(t)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")

	rec, body := doJSON(f.t, f.s.router, "GET", "/api/v1/videos/"+strconv.FormatInt(v.ID, 10), f.token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("GET video: %d", rec.Code)
	}
	if _, ok := body["playback"]; ok {
		t.Errorf("playback must be gone from the video DTO: %v", body)
	}
	rec, list := doJSON(f.t, f.s.router, "GET", "/api/v1/videos", f.token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("list: %d", rec.Code)
	}
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	if _, ok := items[0].(map[string]any)["playback"]; ok {
		t.Errorf("list item must not carry playback: %v", items[0])
	}

	rec = f.get("/api/v1/videos/" + strconv.FormatInt(v.ID, 10) + "/stream")
	if rec.Code != 200 || rec.Body.String() != "source-bytes-a.mkv" {
		t.Errorf("stream: %d %q, want the original file", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest("GET", "/api/v1/videos/"+strconv.FormatInt(v.ID, 10)+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Range", "bytes=0-5")
	rr := httptest.NewRecorder()
	f.s.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "source" {
		t.Errorf("range: %d %q, want 206 'source'", rr.Code, rr.Body.String())
	}
}

func mustRead(p string) []byte {
	b, _ := os.ReadFile(p)
	return b
}

// makeFFmpegSample builds an h264 + aac sample with one keyframe per second
// for 12 s (keyframes at 0, 1, 2, … s), so "requesting 3600 ms lands on
// 3000 ms" can be asserted up front.
func makeFFmpegSample(path string) error {
	ffmpeg, _ := exec.LookPath("ffmpeg")
	cmd := exec.Command(ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=12:size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-c:v", "libx264", "-g", "25", "-keyint_min", "25", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "96k", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

// The tests below need no ffmpeg: a Streamer stand-in that starts no process
// and lets the test place files into the session directory directly.

// staticStreamer is a Streamer stand-in: no process, the session "runs
// forever" (Done never closes), and the directory contents are up to the test.
// It verifies the "servable" decision (half-written files are not served) and
// the idle-timer refresh rule.
type staticStreamer struct {
	sessions []*staticProc
}

type staticProc struct {
	originMs int64
	done     chan struct{}
}

func (p *staticProc) OriginMs() int64       { return p.originMs }
func (p *staticProc) Done() <-chan struct{} { return p.done }
func (p *staticProc) Err() error            { return nil }
func (p *staticProc) Stop() {
	select {
	case <-p.done:
	default:
		close(p.done)
	}
}

func (s *staticStreamer) Start(ctx context.Context, req library.StreamRequest) (library.StreamSession, error) {
	p := &staticProc{originMs: req.StartMs, done: make(chan struct{})}
	s.sessions = append(s.sessions, p)
	return p, nil
}

// withStaticStreamer wires the stand-in (given idle timeout, 4 concurrent) and
// returns it together with the session root directory.
func (f *playFixture) withStaticStreamer(idle time.Duration) (*staticStreamer, string) {
	f.t.Helper()
	st := &staticStreamer{}
	root := f.t.TempDir()
	if err := f.app.SetPlayback(root, st, idle, 4, 30); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(f.app.StreamSessions.Close)
	return st, root
}

// remuxTicket obtains a remux ticket with a Safari-style declaration and
// returns the session id and the base path.
func (f *playFixture) remuxTicket(v *library.Video, startMs int64) (sessionID, base string) {
	f.t.Helper()
	_, body := f.post(v.ID, map[string]any{"startMs": startMs, "containers": []string{"mp4"}, "videoCodecs": []string{"h264", "hevc"}, "audioCodecs": []string{"aac"}})
	url, _ := body["url"].(string)
	if url == "" {
		f.t.Fatalf("no url: %v", body)
	}
	base = strings.TrimSuffix(url, "/index.m3u8")
	return base[strings.LastIndex(base, "/")+1:], base
}

const completePlaylist = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:10.4,\nseg_000.m4s\n"

// A half-written init / manifest must not be served: init is served only once
// the manifest is complete (at least one segment written); a truncated manifest
// (no segment line / last line not a complete URI) waits and then 404s.
func TestStreamFilesWaitForCompleteWrites(t *testing.T) {
	f := newPlayFixture(t)
	_, root := f.withStaticStreamer(time.Minute)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	id, base := f.remuxTicket(v, 0)
	dir := filepath.Join(root, id)

	// 1) Manifest still empty, init half-written: neither is servable (waits the
	// 3 s cap, then 404).
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), []byte("\x00\x00\x00\x18ftypmp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"init.mp4", "index.m3u8"} {
		started := time.Now()
		if rec := f.get(base + "/" + name); rec.Code != http.StatusNotFound {
			t.Errorf("half-written %s must not be served: %d", name, rec.Code)
		}
		// It keeps waiting until servable, giving up only at the 3 s cap.
		if elapsed := time.Since(started); elapsed < streamReadyWait || elapsed > streamReadyWait+2*time.Second {
			t.Errorf("%s: an unready request should wait about the %v cap, took %v", name, streamReadyWait, elapsed)
		}
	}

	// 2) Truncated manifest: written up to EXTINF but the last line is not a
	// complete URI yet (ffmpeg is rewriting).
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:10.4,\nseg_0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := f.get(base + "/index.m3u8"); rec.Code != http.StatusNotFound {
		t.Errorf("truncated playlist must not be served: %d", rec.Code)
	}

	// 3) Manifest complete (one segment written): manifest and init are served
	// verbatim.
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(completePlaylist), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), []byte("INIT-BYTES"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := f.get(base + "/index.m3u8")
	if rec.Code != http.StatusOK || rec.Body.String() != completePlaylist {
		t.Errorf("complete playlist: %d %q", rec.Code, rec.Body.String())
	}
	rec = f.get(base + "/init.mp4")
	if rec.Code != http.StatusOK || rec.Body.String() != "INIT-BYTES" {
		t.Errorf("init after a complete playlist: %d %q", rec.Code, rec.Body.String())
	}
	if rec := f.get(base + "/seg_000.m4s"); rec.Code != http.StatusNotFound {
		t.Errorf("segment listed in the playlist but not on disk yet: %d, want 404", rec.Code)
	}
	// 4) Segment: temp_file guarantees existence means complete — served as
	// soon as the file appears.
	if err := os.WriteFile(filepath.Join(dir, "seg_000.m4s"), []byte("SEGMENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := f.get(base + "/seg_000.m4s"); rec.Code != http.StatusOK || rec.Body.String() != "SEGMENT" {
		t.Errorf("segment: %d %q", rec.Code, rec.Body.String())
	}
}

// ffmpeg has exited (finished) and the requested file does not exist: 404 at
// once, no 3 s wait.
func TestStreamFilesDoneSessionReturnsImmediately(t *testing.T) {
	f := newPlayFixture(t)
	st, root := f.withStaticStreamer(time.Minute)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	id, base := f.remuxTicket(v, 0)
	if err := os.WriteFile(filepath.Join(root, id, "index.m3u8"), []byte(completePlaylist+"#EXT-X-ENDLIST\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st.sessions[0].Stop() // finished
	started := time.Now()
	if rec := f.get(base + "/seg_100.m4s"); rec.Code != http.StatusNotFound {
		t.Errorf("missing segment on a finished session: %d, want 404", rec.Code)
	}
	if time.Since(started) > time.Second {
		t.Errorf("a finished session must answer immediately, took %v", time.Since(started))
	}
	// Produced files are still served (a finished session is not a closed one;
	// the idle timeout closes it).
	if rec := f.get(base + "/index.m3u8"); rec.Code != http.StatusOK {
		t.Errorf("playlist of a finished session must still be served: %d", rec.Code)
	}
}

// The idle timer is refreshed only when a file was actually sent: repeated 404s
// (an out-of-range segment) do not keep the session alive, and it is cleared by
// the idle timeout as usual.
func TestStreamFilesNotFoundDoesNotKeepSessionAlive(t *testing.T) {
	const idle = 300 * time.Millisecond
	f := newPlayFixture(t)
	f.withStaticStreamer(idle)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	id, base := f.remuxTicket(v, 0)
	// Keep requesting a missing segment across the whole idle period (each
	// request waits up to 3 s, so a few requests span far more than idle).
	for i := 0; i < 3; i++ {
		if rec := f.get(base + "/seg_999.m4s"); rec.Code != http.StatusNotFound {
			t.Fatalf("missing segment: %d, want 404", rec.Code)
		}
	}
	// 3 × 3 s = 9 s ≫ idle: no file was ever served, the session must be gone.
	if _, ok := f.app.StreamSessions.Lookup(1, id); ok {
		t.Fatal("404 responses must not refresh the idle timer")
	}
	if f.app.StreamSessions.Count() != 0 {
		t.Errorf("sessions = %d, want 0", f.app.StreamSessions.Count())
	}
}

// Counterpart: served responses refresh the idle timer — fetching the manifest
// periodically keeps the session alive.
func TestStreamFilesServedKeepSessionAlive(t *testing.T) {
	const idle = 300 * time.Millisecond
	f := newPlayFixture(t)
	_, root := f.withStaticStreamer(idle)
	v := f.seedVideo("a.mkv", "mkv", "hevc", "aac")
	id, base := f.remuxTicket(v, 0)
	if err := os.WriteFile(filepath.Join(root, id, "index.m3u8"), []byte(completePlaylist), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ { // 6 × idle/3 = 2 × idle, well past one idle period
		if rec := f.get(base + "/index.m3u8"); rec.Code != http.StatusOK {
			t.Fatalf("playlist: %d", rec.Code)
		}
		time.Sleep(idle / 3)
	}
	if _, ok := f.app.StreamSessions.Lookup(1, id); !ok {
		t.Fatal("served responses must refresh the idle timer")
	}
}
