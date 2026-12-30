// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/application"
	inftts "github.com/subrewind/subrewind/internal/infrastructure/tts"
)

// wavBody builds a minimal valid WAV (RIFF/WAVE header plus payload).
func wavBody(payload string) []byte {
	return append([]byte("RIFF\x04\x00\x00\x00WAVE"), []byte(payload)...)
}

// fakeTTS runs a fake OpenAI-compatible TTS upstream that returns fixed audio and
// counts calls; the voice of the last request body is stored in the third return
// value (asserting which voice the server forwarded).
func fakeTTS(t *testing.T, status int, body []byte) (*httptest.Server, *atomic.Int32, *atomic.Value) {
	t.Helper()
	var calls atomic.Int32
	var last atomic.Value // the voice of the upstream request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		var req struct {
			Voice string `json:"voice"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		last.Store(req.Voice)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &last
}

// rawPost sends a JSON request and returns the raw response body (audio is
// binary, so doJSON does not apply).
func rawPost(t *testing.T, s *Server, token, path string, body any) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec, rec.Body.Bytes()
}

// setTTS writes the TTS settings through the real PATCH /settings endpoint, so the
// full validation and storage path is exercised.
func setTTS(t *testing.T, s *Server, token string, tts map[string]any) {
	t.Helper()
	rec, body := doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{"tts": tts}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch settings: %d %v", rec.Code, body)
	}
}

func TestTTSSpeakEndpoint(t *testing.T) {
	s, app := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	app.SetTTS(nil) // no cache: protocol behavior only

	t.Run("422 when tts.url not configured", func(t *testing.T) {
		rec, body := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": "Hello."})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", rec.Code, body)
		}
		var e map[string]any
		_ = json.Unmarshal(body, &e)
		if e["code"] != "tts_not_configured" {
			t.Errorf("code = %v", e["code"])
		}
	})

	t.Run("200 audio/wav, omits voice when request has none", func(t *testing.T) {
		up, calls, voice := fakeTTS(t, 200, wavBody("pcm-data"))
		setTTS(t, s, token, map[string]any{"url": up.URL + "/"})
		rec, body := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": " Hello world. "})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, body)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "audio/wav" {
			t.Errorf("Content-Type = %q", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if rec.Header().Get("X-TTS-Cached") != "false" {
			t.Errorf("X-TTS-Cached = %q, want false", rec.Header().Get("X-TTS-Cached"))
		}
		if !bytes.Equal(body, wavBody("pcm-data")) {
			t.Errorf("body = %q", body)
		}
		if calls.Load() != 1 {
			t.Errorf("upstream calls = %d", calls.Load())
		}
		// The request had no voice: the forwarded body omits the field, which
		// decodes to the zero empty string on the fake upstream.
		if loaded := voice.Load(); loaded != "" {
			t.Errorf("upstream voice = %v, want empty (field omitted)", loaded)
		}
	})

	t.Run("request voice is forwarded", func(t *testing.T) {
		up, calls, voice := fakeTTS(t, 200, wavBody("pcm-data"))
		setTTS(t, s, token, map[string]any{"url": up.URL})
		rec, body := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": "Hello.", "voice": "bf_emma"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, body)
		}
		if calls.Load() != 1 {
			t.Errorf("upstream calls = %d", calls.Load())
		}
		if voice.Load() != "bf_emma" {
			t.Errorf("upstream voice = %v, want request voice bf_emma", voice.Load())
		}
		// A speech request must not touch settings (the GET response has no voice
		// field to inspect, so this only confirms the settings API is unaffected).
		getRec, settingsBody := doJSON(t, s.router, "GET", "/api/v1/settings", token, nil, nil, nil)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET settings: %d %v", getRec.Code, settingsBody)
		}
		if tts, _ := settingsBody["tts"].(map[string]any); tts["url"] != up.URL {
			t.Errorf("settings url must stay %s, got %v", up.URL, tts["url"])
		}
	})

	t.Run("502 tts_upstream_error when upstream rejects", func(t *testing.T) {
		up, _, _ := fakeTTS(t, 404, []byte(`{"error":{"message":"voice not found","type":"invalid_request_error","code":null}}`))
		setTTS(t, s, token, map[string]any{"url": up.URL})
		rec, body := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": "Hi"})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: %s", rec.Code, body)
		}
		var e map[string]any
		_ = json.Unmarshal(body, &e)
		if e["code"] != "tts_upstream_error" {
			t.Errorf("code = %v", e["code"])
		}
		// The body says which system failed, not what it answered: the 404 and
		// the upstream's own text belong in the log.
		if m, _ := e["message"].(string); m != "tts service returned an error" {
			t.Errorf("message = %q, want the generic upstream wording", m)
		}
	})

	t.Run("504 tts_upstream_timeout when upstream hangs", func(t *testing.T) {
		// A hanging upstream plus a 300ms client timeout must yield 504, not 502.
		hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(2 * time.Second)
		}))
		defer hang.Close()
		app.TTS = application.NewTTSServiceForTest(app.Settings, nil, &http.Client{Timeout: 300 * time.Millisecond})
		setTTS(t, s, token, map[string]any{"url": hang.URL})
		rec, body := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": "Hi"})
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504: %s", rec.Code, body)
		}
		var e map[string]any
		_ = json.Unmarshal(body, &e)
		if e["code"] != "tts_upstream_timeout" {
			t.Errorf("code = %v", e["code"])
		}
	})

	t.Run("422 validation before upstream", func(t *testing.T) {
		up, calls, _ := fakeTTS(t, 200, wavBody("x"))
		setTTS(t, s, token, map[string]any{"url": up.URL})
		for name, body := range map[string]map[string]any{
			"blank":       {"text": "  "},
			"speed 0":     {"text": "hi", "speed": 0},
			"speed 2.5":   {"text": "hi", "speed": 2.5},
			"speed 0.3":   {"text": "hi", "speed": 0.3},
			"too long":    {"text": string(bytes.Repeat([]byte("a"), 501))},
			"missing":     {},
			"voice space": {"text": "hi", "voice": "af heart"},
			"voice slash": {"text": "hi", "voice": "af/heart"},
			"voice long":  {"text": "hi", "voice": string(bytes.Repeat([]byte("a"), 65))},
			"voice empty": {"text": "hi", "voice": ""},
		} {
			rec, _ := rawPost(t, s, token, "/api/v1/tts/speech", body)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: status = %d, want 422", name, rec.Code)
			}
		}
		if calls.Load() != 0 {
			t.Errorf("invalid input must not reach upstream, calls=%d", calls.Load())
		}
	})

	t.Run("401 without token", func(t *testing.T) {
		rec, _ := rawPost(t, s, "", "/api/v1/tts/speech", map[string]any{"text": "Hi"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

}

// With the real file cache wired, a second identical sentence reports
// X-TTS-Cached: true and the upstream is hit only once; setting cacheMaxMB to 0
// stops serving hits.
func TestTTSSpeakEndpointWithFileCache(t *testing.T) {
	s, app := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	app.SetTTS(inftts.NewFileCache(filepath.Join(t.TempDir(), "tts-cache"), nil))
	up, calls, _ := fakeTTS(t, 200, wavBody("cached-audio"))
	setTTS(t, s, token, map[string]any{"url": up.URL, "cacheMaxMB": 10})

	for i, want := range []string{"false", "true"} {
		rec, body := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": "Same sentence."})
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d: status %d", i, rec.Code)
		}
		if got := rec.Header().Get("X-TTS-Cached"); got != want {
			t.Errorf("call %d: X-TTS-Cached = %q, want %q", i, got, want)
		}
		if !bytes.Equal(body, wavBody("cached-audio")) {
			t.Errorf("call %d: body = %q", i, body)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("upstream calls = %d, want 1 (second must hit cache)", calls.Load())
	}

	// Cache off: the third call misses (files stay on disk; they are just no longer used).
	setTTS(t, s, token, map[string]any{"cacheMaxMB": 0})
	rec, _ := rawPost(t, s, token, "/api/v1/tts/speech", map[string]any{"text": "Same sentence."})
	if rec.Header().Get("X-TTS-Cached") != "false" {
		t.Errorf("after cacheMaxMB=0: X-TTS-Cached = %q, want false", rec.Header().Get("X-TTS-Cached"))
	}
	if calls.Load() != 2 {
		t.Errorf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestSettingsExposeTTS(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/settings", token, nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	tts, ok := body["tts"].(map[string]any)
	if !ok {
		t.Fatalf("settings has no tts object: %v", body)
	}
	// voice has been removed from settings: the default response has no such key.
	if tts["url"] != "" {
		t.Errorf("tts defaults = %v", tts)
	}
	if _, ok := tts["voice"]; ok {
		t.Errorf("tts.voice must be gone from settings response, got %v", tts["voice"])
	}
	if tts["cacheMaxMB"] != float64(1024) {
		t.Errorf("cacheMaxMB = %v, want 1024 (integer)", tts["cacheMaxMB"])
	}
	// PATCH with an integer cacheMaxMB (JSON number) must be accepted and read back as-is.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/settings", token,
		map[string]any{"tts": map[string]any{"url": "http://192.168.3.79:45942/", "cacheMaxMB": 512}}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %v", rec.Code, body)
	}
	tts = body["tts"].(map[string]any)
	if tts["url"] != "http://192.168.3.79:45942/" || tts["cacheMaxMB"] != float64(512) {
		t.Errorf("after patch tts = %v", tts)
	}
	// voice is no longer a legal key: PATCHing it counts as an unknown key, 422.
	for _, bad := range []map[string]any{
		{"url": "ftp://x/"},
		{"url": "not a url"},
		{"voice": "bm_george"},
		{"cacheMaxMB": -1},
		{"cacheMaxMB": 99999},
		{"cacheMaxMB": 1.5},
	} {
		rec, _ := doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{"tts": bad}, nil, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("PATCH tts=%v: status %d, want 422", bad, rec.Code)
		}
	}
}
