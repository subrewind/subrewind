// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/settings"
	domaintts "github.com/subrewind/subrewind/internal/domain/tts"
)

// memCache is an in-memory Cache implementation: it counts puts and can inject
// a "corrupt file" scenario.
type memCache struct {
	store   map[string][]byte
	puts    atomic.Int32
	limits  []int64 // values received by SetLimitMB
	getFail error   // when non-nil, Get returns it (simulates a cache read failure)
}

func newMemCache() *memCache { return &memCache{store: map[string][]byte{}} }

func (c *memCache) Get(_ context.Context, key string) (io.ReadCloser, error) {
	if c.getFail != nil {
		return nil, c.getFail
	}
	b, ok := c.store[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (c *memCache) Put(_ context.Context, key string, audio []byte) error {
	c.puts.Add(1)
	c.store[key] = append([]byte(nil), audio...)
	return nil
}

func (c *memCache) SetLimitMB(mb int64) { c.limits = append(c.limits, mb) }

// fakeSettings is a stub for ttsSettings with a fixed map.
type fakeSettings struct {
	m map[string]string
}

func (f fakeSettings) LoadMap(domain.Context, domain.OwnerID) (map[string]string, error) {
	return f.m, nil
}

func ttsSettingsMap(url string, cacheMB int) map[string]string {
	return map[string]string{
		string(settings.KeyTTSURL):        url,
		string(settings.KeyTTSCacheMaxMB): strconv.Itoa(cacheMB),
	}
}

// wavBytes builds a minimal valid RIFF/WAVE header plus a payload.
func wavBytes(payload string) []byte {
	b := []byte("RIFF\x04\x00\x00\x00WAVE")
	return append(b, []byte(payload)...)
}

func ptr(v float64) *float64 { return &v }

func ptrStr(v string) *string { return &v }

// fakeUpstream runs a fake OpenAI-compatible TTS service, records the request
// bodies it receives, and answers with the configured status / body. Raw keeps
// the original JSON: to assert "the request body has no voice field"
// (omitempty), use Raw rather than the struct — a zero value cannot distinguish
// absent from empty string.
func fakeUpstream(t *testing.T, status int, body []byte) (*httptest.Server, *atomic.Int32, *upstreamReq) {
	t.Helper()
	var calls atomic.Int32
	var got upstreamReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/audio/speech" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		_ = json.Unmarshal(raw, &got.Raw)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &got
}

func TestTTSSpeakProxiesAndCaches(t *testing.T) {
	srv, calls, got := fakeUpstream(t, 200, wavBytes("audio-A"))
	cache := newMemCache()
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, cache, nil)
	ctx := context.Background()

	res, err := svc.Speak(ctx, 1, SpeakInput{Text: "  Hello world.  "})
	if err != nil {
		t.Fatal(err)
	}
	if res.Cached {
		t.Error("first call must not be cached")
	}
	if !looksLikeWAV(res.Audio) || !strings.HasSuffix(string(res.Audio), "audio-A") {
		t.Errorf("audio = %q", res.Audio)
	}
	if calls.Load() != 1 {
		t.Errorf("upstream calls = %d, want 1", calls.Load())
	}
	// Forwarded body: trimmed text, default speed, fixed wav; with no voice the
	// request body carries no voice field.
	if got.Input != "Hello world." || got.Voice != "" || got.Speed != 1 || got.ResponseFormat != "wav" {
		t.Errorf("upstream req = %+v", *got)
	}
	if _, ok := got.Raw["voice"]; ok {
		t.Errorf("voice omitted from request must not appear in upstream body, got %q", got.Raw["voice"])
	}
	// The cache limit must be pushed to the cache.
	if len(cache.limits) == 0 || cache.limits[0] != 1024 {
		t.Errorf("cache limits = %v, want [1024]", cache.limits)
	}

	// Same sentence again: cache hit, upstream untouched.
	res2, err := svc.Speak(ctx, 1, SpeakInput{Text: "Hello world."})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Cached {
		t.Error("second call must hit cache")
	}
	if calls.Load() != 1 {
		t.Errorf("upstream calls = %d after cache hit, want 1", calls.Load())
	}
	if string(res2.Audio) != string(res.Audio) {
		t.Error("cached audio differs from first")
	}

	// Different speed: different cache key, upstream called again.
	if _, err := svc.Speak(ctx, 1, SpeakInput{Text: "Hello world.", Speed: ptr(1.5)}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("speed change must miss cache, calls=%d", calls.Load())
	}
}

// With a voice in the request the upstream receives it; with none (nil) the
// forwarded body omits the field (upstream default voice). Cache keys split by
// the voice actually used: two voices (including "no voice") each hit upstream
// once for the same sentence, then each read hits its own entry.
func TestTTSSpeakRequestVoice(t *testing.T) {
	srv, calls, got := fakeUpstream(t, 200, wavBytes("audio-V"))
	cache := newMemCache()
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, cache, nil)
	ctx := context.Background()

	// No voice (nil): the request body has no voice field (upstream synthesizes
	// with its default).
	if _, err := svc.Speak(ctx, 1, SpeakInput{Text: "Hello."}); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Raw["voice"]; ok {
		t.Errorf("nil voice must omit the field from upstream body, got %q", got.Raw["voice"])
	}
	// With a voice: upstream receives bf_emma.
	if _, err := svc.Speak(ctx, 1, SpeakInput{Text: "Hello.", Voice: ptrStr("bf_emma")}); err != nil {
		t.Fatal(err)
	}
	if got.Voice != "bf_emma" || got.Raw["voice"] != "bf_emma" {
		t.Errorf("with voice: upstream got %q, want bf_emma", got.Voice)
	}
	if calls.Load() != 2 {
		t.Errorf("two voices must both reach upstream, calls=%d", calls.Load())
	}

	// Each voice has its own cache entry, no cross-talk: both reads hit, the
	// upstream is not called again.
	for name, v := range map[string]*string{"default": nil, "bf_emma": ptrStr("bf_emma")} {
		res, err := svc.Speak(ctx, 1, SpeakInput{Text: "Hello.", Voice: v})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Cached {
			t.Errorf("voice %s: second read must hit its own cache entry", name)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("cache must serve both voices, calls=%d", calls.Load())
	}
	// The keys really differ: two entries.
	if len(cache.store) != 2 {
		t.Errorf("cache entries = %d, want 2 (one per voice)", len(cache.store))
	}
	if k1, k2 := cacheKey("", "Hello.", 1), cacheKey("bf_emma", "Hello.", 1); k1 == k2 {
		t.Error("cache key must differ between voices")
	}

	// Invalid voices (including an explicit empty string): ErrInvalid
	// (interfaces layer → 422), upstream untouched.
	for name, v := range map[string]string{
		"empty":    "",
		"space":    "af heart",
		"slash":    "af/heart",
		"newline":  "af_heart\n",
		"too long": strings.Repeat("a", 65),
		"unicode":  "音色",
	} {
		before := calls.Load()
		if _, err := svc.Speak(ctx, 1, SpeakInput{Text: "Hello.", Voice: ptrStr(v)}); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
		if calls.Load() != before {
			t.Errorf("%s: invalid voice must not reach upstream", name)
		}
	}
}

func TestTTSSpeakValidation(t *testing.T) {
	srv, calls, _ := fakeUpstream(t, 200, wavBytes("x"))
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, nil, nil)
	ctx := context.Background()
	cases := map[string]SpeakInput{
		"blank":      {Text: "   "},
		"too long":   {Text: strings.Repeat("a", domaintts.MaxTextChars+1)},
		"speed low":  {Text: "hi", Speed: ptr(0.4)},
		"speed high": {Text: "hi", Speed: ptr(2.1)},
	}
	for name, in := range cases {
		if _, err := svc.Speak(ctx, 1, in); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("invalid input must not reach upstream, calls=%d", calls.Load())
	}
	// 500 han characters are legal (counted per character).
	if _, err := svc.Speak(ctx, 1, SpeakInput{Text: strings.Repeat("字", domaintts.MaxTextChars)}); err != nil {
		t.Errorf("500 CJK chars must be valid: %v", err)
	}
}

func TestTTSSpeakNotConfigured(t *testing.T) {
	svc := NewTTSService(fakeSettings{ttsSettingsMap("", 1024)}, nil, nil)
	_, err := svc.Speak(context.Background(), 1, SpeakInput{Text: "hi"})
	if !errors.Is(err, domaintts.ErrNotConfigured) {
		t.Fatalf("want ErrNotConfigured, got %v", err)
	}
	// Not-configured ranks below input validation: blank text is still
	// ErrInvalid.
	if _, err := svc.Speak(context.Background(), 1, SpeakInput{Text: ""}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("blank text must be ErrInvalid even when not configured, got %v", err)
	}
}

func TestTTSSpeakUpstreamErrors(t *testing.T) {
	ctx := context.Background()
	// Upstream 404 (unknown voice) → UpstreamError with 404 and a body snippet.
	// The body is the OpenAI error shape the upstream answers with; the snippet
	// is kept verbatim, so the nesting must survive into Detail.
	srv, _, _ := fakeUpstream(t, 404, []byte(`{"error":{"message":"voice 'nope' not found","type":"invalid_request_error","code":null}}`))
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, nil, nil)
	_, err := svc.Speak(ctx, 1, SpeakInput{Text: "hi"})
	var ue *domaintts.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UpstreamError, got %v", err)
	}
	if ue.StatusCode != 404 || !strings.Contains(ue.Detail, "not found") {
		t.Errorf("upstream error = %+v", *ue)
	}
	// Failures are not cached.
	cache := newMemCache()
	svc = NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, cache, nil)
	_, _ = svc.Speak(ctx, 1, SpeakInput{Text: "hi"})
	if cache.puts.Load() != 0 {
		t.Errorf("failed synthesis must not be cached, puts=%d", cache.puts.Load())
	}

	// Upstream 200 but JSON (not WAV) → still an upstream error; the error body
	// must not be stored as audio.
	srv2, _, _ := fakeUpstream(t, 200, []byte(`{"error":{"message":"oops","type":"server_error","code":null}}`))
	cache2 := newMemCache()
	svc2 := NewTTSService(fakeSettings{ttsSettingsMap(srv2.URL, 1024)}, cache2, nil)
	_, err = svc2.Speak(ctx, 1, SpeakInput{Text: "hi"})
	if !errors.As(err, &ue) || ue.StatusCode != 200 {
		t.Errorf("non-WAV 200 must be UpstreamError{200}, got %v", err)
	}
	if cache2.puts.Load() != 0 {
		t.Errorf("non-WAV body must not be cached, puts=%d", cache2.puts.Load())
	}
}

func TestTTSSpeakCorruptCacheEntry(t *testing.T) {
	// A truncated entry in the cache: treated as a miss, re-synthesized and
	// overwritten.
	srv, calls, _ := fakeUpstream(t, 200, wavBytes("fresh"))
	cache := newMemCache()
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, cache, nil)
	// Compute the key first: same parameters, request carries no voice so the
	// voice segment is the empty string.
	key := cacheKey("", "hi", 1)
	cache.store[key] = []byte("RIFF\x04\x00\x00\x00WAV") // truncated header (one byte short)
	res, err := svc.Speak(context.Background(), 1, SpeakInput{Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Cached {
		t.Error("corrupt entry must not count as a hit")
	}
	if calls.Load() != 1 {
		t.Errorf("upstream calls = %d, want 1", calls.Load())
	}
	if string(cache.store[key]) != string(wavBytes("fresh")) {
		t.Error("corrupt entry must be overwritten with fresh audio")
	}
}

// Upstream unreachable (connection refused): a plain error (interfaces layer →
// 504), not an UpstreamError.
func TestTTSSpeakUpstreamUnreachable(t *testing.T) {
	svc := NewTTSService(fakeSettings{ttsSettingsMap("http://127.0.0.1:1", 1024)}, nil, nil)
	svc.client = &http.Client{Timeout: 2 * 1e9}
	_, err := svc.Speak(context.Background(), 1, SpeakInput{Text: "hi"})
	if err == nil {
		t.Fatal("unreachable upstream must error")
	}
	var ue *domaintts.UpstreamError
	if errors.As(err, &ue) {
		t.Errorf("connection failure must not be UpstreamError: %v", err)
	}
}

// Cache read failure (other than not-exist): skip the cache and go upstream;
// speaking is unaffected.
func TestTTSSpeakCacheReadFailureFallsThrough(t *testing.T) {
	srv, calls, _ := fakeUpstream(t, 200, wavBytes("ok"))
	cache := newMemCache()
	cache.getFail = errors.New("disk on fire")
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, cache, nil)
	res, err := svc.Speak(context.Background(), 1, SpeakInput{Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Cached || calls.Load() != 1 {
		t.Errorf("cache read failure must fall through to upstream: cached=%v calls=%d", res.Cached, calls.Load())
	}
}

// Every synthesis leaves one Info record of the exchange with the user's TTS
// service: the URL (base + /v1/audio/speech, nothing from the request), the
// status, the elapsed time and the audio size. A cache hit is its own record,
// marked cached, with no upstream call.
func TestTTSSpeakLogsUpstreamExchange(t *testing.T) {
	srv, calls, _ := fakeUpstream(t, 200, wavBytes("audio-A"))
	cache := newMemCache()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewTTSService(fakeSettings{ttsSettingsMap(srv.URL, 1024)}, cache, logger)
	ctx := context.Background()
	in := SpeakInput{Text: "Hello there"}

	// Miss: one exchange record with the URL and the audio size.
	if _, err := svc.Speak(ctx, 1, in); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"level=INFO", "tts upstream exchange", "url=" + srv.URL + "/v1/audio/speech", "cached=false", "status=200", "bytes=", "elapsedMs="} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the upstream exchange record; log: %s", want, out)
		}
	}
	if strings.Contains(out, "Hello there") {
		t.Errorf("the spoken text must not be logged; log: %s", out)
	}

	// Hit: a cache record, and the upstream is not called again.
	buf.Reset()
	if _, err := svc.Speak(ctx, 1, in); err != nil {
		t.Fatal(err)
	}
	out = buf.String()
	if !strings.Contains(out, "tts cache hit") || !strings.Contains(out, "cached=true") {
		t.Errorf("cache hit must leave a cached record; log: %s", out)
	}
	if strings.Contains(out, "tts upstream exchange") || calls.Load() != 1 {
		t.Errorf("a cache hit must not reach upstream; calls=%d log: %s", calls.Load(), out)
	}
}

// A failed exchange is still one Info record, with the error class that tells
// a wrong URL (unreachable) from a slow service (timeout).
func TestTTSSpeakLogsFailedExchange(t *testing.T) {
	// Nothing listens on port 1: unreachable, not a timeout.
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewTTSService(fakeSettings{ttsSettingsMap("http://127.0.0.1:1", 1024)}, nil, logger)

	if _, err := svc.Speak(context.Background(), 1, SpeakInput{Text: "Hi"}); err == nil {
		t.Fatal("unreachable upstream must error")
	}
	out := buf.String()
	for _, want := range []string{"level=INFO", "tts upstream exchange failed", "unreachable", "status=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the failed exchange record; log: %s", want, out)
		}
	}

	// A hanging upstream is a timeout (504), classified as such. The handler
	// waits on the request context with a ceiling: a client-side timeout does
	// not reliably cancel the server's request context (the server only notices
	// the dropped connection when it next reads or writes), and without the
	// ceiling httptest.Server.Close would wait on the handler forever.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	buf.Reset()
	svc = NewTTSServiceForTest(fakeSettings{ttsSettingsMap(slow.URL, 1024)}, nil, &http.Client{Timeout: 100 * time.Millisecond})
	svc.logger = logger
	if _, err := svc.Speak(context.Background(), 1, SpeakInput{Text: "Hi"}); err == nil {
		t.Fatal("a hanging upstream must time out")
	}
	if out = buf.String(); !strings.Contains(out, "outcome=timeout") {
		t.Errorf("a timeout must be classified as timeout; log: %s", out)
	}
}
