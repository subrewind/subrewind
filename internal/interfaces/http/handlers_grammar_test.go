// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/grammar"
	ls "github.com/subrewind/subrewind/internal/infrastructure/languageservice"
)

// stubParser is a test double for the GrammarParser port.
type stubParser struct {
	available bool
	result    *grammar.ParseResult
}

func (p *stubParser) Available() bool { return p.available }

func (p *stubParser) Parse(_ context.Context, _ string) (*grammar.ParseResult, error) {
	return p.result, nil
}

func TestGrammarParseEndpoint(t *testing.T) {
	s, app := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	t.Run("503 when language service is not wired", func(t *testing.T) {
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hello."}, nil, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %v", rec.Code, body)
		}
		if body["code"] != "language_service_unavailable" {
			t.Errorf("code = %v", body["code"])
		}
	})

	t.Run("503 when language service is down", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: false}, nil)
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hello."}, nil, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %v", rec.Code, body)
		}
	})

	t.Run("422 for blank sentence even when available", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: true, result: &grammar.ParseResult{}}, nil)
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "   "}, nil, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %v", rec.Code, body)
		}
	})

	t.Run("200 returns camelCase contract shape", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: true, result: &grammar.ParseResult{
			Tokens: []grammar.Token{
				{I: 0, Text: "Hi", Lemma: "hi", Pos: "INTJ", Tag: "UH", Dep: "ROOT", Head: 0, IsRoot: true},
			},
			Dependencies: []grammar.Dependency{},
		}}, nil)
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %v", rec.Code, body)
		}
		toks, _ := body["tokens"].([]any)
		if len(toks) != 1 {
			t.Fatalf("tokens = %v", body["tokens"])
		}
		tok, _ := toks[0].(map[string]any)
		// Keys must be camelCase: the frontend's openapi-typescript-generated types
		// read isRoot.
		if v, ok := tok["isRoot"]; !ok || v != true {
			t.Errorf("token.isRoot missing or false: %v", tok)
		}
		if _, ok := tok["is_root"]; ok {
			t.Errorf("token/dependency keys must be camelCase: %v", tok)
		}
	})

	t.Run("401 without token", func(t *testing.T) {
		rec, _ := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", "", map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})
}

// fakeLanguageService stands in for the external language service: it answers
// /parse with a fixed status and body, records the sentence it received, and
// optionally hangs (to exercise the 504 path). A wrong path answers 404 like
// the real one would.
func fakeLanguageService(t *testing.T, status int, body string, hang time.Duration) (*httptest.Server, *atomic.Value) {
	t.Helper()
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/parse" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Sentence string `json:"sentence"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		got.Store(req.Sentence)
		if hang > 0 {
			select {
			case <-time.After(hang):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

// validParseBody is a contract-conforming two-token parse ("A cat").
const validParseBody = `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`

// setLanguageURL writes language.url through the real PATCH /settings endpoint.
func setLanguageURL(t *testing.T, s *Server, token, url string) {
	t.Helper()
	rec, body := doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{"language": map[string]any{"url": url}}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch language.url: %d %v", rec.Code, body)
	}
}

// With language.url configured the endpoint goes to the external service; with
// it cleared, back to the built-in subprocess — through the real settings
// storage, so the full PATCH → validate → store → read-per-request path runs.
func TestGrammarParseEndpointExternalService(t *testing.T) {
	s, app := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	local := &countingParser{available: true}
	app.SetGrammar(local, ls.NewRemoteManager())

	up, got := fakeLanguageService(t, 200, validParseBody, 0)
	setLanguageURL(t, s, token, up.URL+"/") // trailing slash is stored as-is and normalized at use

	t.Run("200 from the external service, subprocess untouched", func(t *testing.T) {
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": " A cat "}, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %v", rec.Code, body)
		}
		toks, _ := body["tokens"].([]any)
		if len(toks) != 2 {
			t.Fatalf("tokens = %v", body["tokens"])
		}
		if tok, _ := toks[1].(map[string]any); tok["text"] != "cat" || tok["isRoot"] != true {
			t.Errorf("root token = %v", toks[1])
		}
		if got.Load() != "A cat" {
			t.Errorf("upstream sentence = %v, want trimmed %q", got.Load(), "A cat")
		}
		if local.calls.Load() != 0 {
			t.Errorf("external mode must not use the subprocess, calls=%d", local.calls.Load())
		}
	})

	t.Run("502 language_upstream_error on non-2xx, message names the system", func(t *testing.T) {
		bad, _ := fakeLanguageService(t, 404, `{"detail":"not a language service"}`, 0)
		setLanguageURL(t, s, token, bad.URL)
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: %v", rec.Code, body)
		}
		if body["code"] != "language_upstream_error" {
			t.Errorf("code = %v", body["code"])
		}
		// The body says which system failed, not what it answered: the 404 and
		// the upstream's own text belong in the log, where they cannot be used
		// to probe the server's dependencies.
		if m, _ := body["message"].(string); m != "language service returned an error" {
			t.Errorf("message = %q, want the generic upstream wording", m)
		}
		// No silent fallback: the subprocess was available but must not be used.
		if local.calls.Load() != 0 {
			t.Errorf("a failing external service must not fall back, calls=%d", local.calls.Load())
		}
	})

	t.Run("502 on a 200 whose body violates the parse contract", func(t *testing.T) {
		// Two roots: rejected by the shared invariant check, reported as an
		// upstream error rather than drawn as a broken graph.
		bad, _ := fakeLanguageService(t, 200, `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":true,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`, 0)
		setLanguageURL(t, s, token, bad.URL)
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "A cat"}, nil, nil)
		if rec.Code != http.StatusBadGateway || body["code"] != "language_upstream_error" {
			t.Fatalf("status = %d code = %v, want 502 language_upstream_error: %v", rec.Code, body["code"], body)
		}
	})

	t.Run("504 language_upstream_timeout when the service hangs", func(t *testing.T) {
		hang, _ := fakeLanguageService(t, 200, validParseBody, 2*time.Second)
		// The production client waits 60s; a short one keeps the test fast. The
		// timeout still comes from http.Client.Timeout, the same shape as
		// production, so the classification under test is the real one.
		short := ls.NewRemoteManager()
		short.SetClientTimeoutForTest(300 * time.Millisecond)
		app.SetGrammar(local, short)
		setLanguageURL(t, s, token, hang.URL)
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504: %v", rec.Code, body)
		}
		if body["code"] != "language_upstream_timeout" {
			t.Errorf("code = %v, want language_upstream_timeout", body["code"])
		}
	})

	t.Run("502, not 503, when the service is unreachable", func(t *testing.T) {
		// Port 1 refuses connections; the client's own timeout is irrelevant.
		setLanguageURL(t, s, token, "http://127.0.0.1:1")
		app.SetGrammar(local, ls.NewRemoteManager())
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: %v", rec.Code, body)
		}
		if body["code"] != "language_upstream_error" {
			t.Errorf("code = %v, want language_upstream_error (503 would tell the user to restart the server, which cannot help)", body["code"])
		}
	})

	t.Run("clearing the url returns to the subprocess", func(t *testing.T) {
		setLanguageURL(t, s, token, "")
		before := local.calls.Load()
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %v", rec.Code, body)
		}
		if local.calls.Load() != before+1 {
			t.Errorf("empty url must use the subprocess, calls=%d want %d", local.calls.Load(), before+1)
		}
	})

	t.Run("503 again when the subprocess is down and no url is set", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: false}, ls.NewRemoteManager())
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusServiceUnavailable || body["code"] != "language_service_unavailable" {
			t.Fatalf("status = %d code = %v, want 503 language_service_unavailable", rec.Code, body["code"])
		}
		// Configuring a url lifts the 503 even though the subprocess is still
		// down: the external service replaces it.
		up, _ := fakeLanguageService(t, 200, validParseBody, 0)
		setLanguageURL(t, s, token, up.URL)
		rec, body = doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d with external service while subprocess down: %v", rec.Code, body)
		}
	})
}

// The settings shape exposes language.url as a nested object (so PATCH
// flattens it like tts.url), defaults to empty, and round-trips.
func TestSettingsExposeLanguage(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/settings", token, nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	lang, ok := body["language"].(map[string]any)
	if !ok {
		t.Fatalf("settings has no language object: %v", body)
	}
	if lang["url"] != "" {
		t.Errorf("language defaults = %v, want empty url (built-in service)", lang)
	}
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/settings", token,
		map[string]any{"language": map[string]any{"url": "http://192.168.3.79:8080/"}}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %v", rec.Code, body)
	}
	if lang = body["language"].(map[string]any); lang["url"] != "http://192.168.3.79:8080/" {
		t.Errorf("after patch language = %v", lang)
	}
	// The same URL rules as tts.url: a bare host or a non-http scheme is 422.
	for _, bad := range []map[string]any{
		{"url": "192.168.3.79:8080"},
		{"url": "ftp://x/"},
		{"url": "http://"},
		{"url": "not a url"},
		{"lemma": "en"},
	} {
		rec, _ := doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{"language": bad}, nil, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("PATCH language=%v: status %d, want 422", bad, rec.Code)
		}
	}
	// Clearing it (empty string) is a legal write: it selects the built-in path.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{"language": map[string]any{"url": ""}}, nil, nil)
	if rec.Code != http.StatusOK || body["language"].(map[string]any)["url"] != "" {
		t.Errorf("clearing language.url must be accepted and read back empty: %d %v", rec.Code, body["language"])
	}
}

// countingParser is a GrammarParser that counts calls, to prove which path a
// request took.
type countingParser struct {
	available bool
	calls     atomic.Int32
}

func (p *countingParser) Available() bool { return p.available }

func (p *countingParser) Parse(_ context.Context, _ string) (*grammar.ParseResult, error) {
	p.calls.Add(1)
	return &grammar.ParseResult{Tokens: []grammar.Token{{I: 0, Text: "local", Head: 0, IsRoot: true, Dep: "ROOT"}}}, nil
}
