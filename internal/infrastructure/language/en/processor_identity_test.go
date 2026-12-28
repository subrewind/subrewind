// SPDX-License-Identifier: AGPL-3.0-only

package en

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/language"
	ls "github.com/subrewind/subrewind/internal/infrastructure/languageservice"
)

// The identity probe guards against a service that is up (ready line, /health)
// but cannot lemmatize — an old server.py with only /health and /parse. That
// failure only shows on the real Manager's HTTP path, so the end-to-end cases
// below launch a stand-in Python script through a real Manager; the pure
// orchestration (probe count, caching) is covered with the fake.

// probeFakeService counts Lemmatize calls so the tests can prove the probe
// happens exactly once, and can fail the probe on demand.
type probeFakeService struct {
	identity     string
	lemmatizeErr error
	calls        atomic.Int64
}

func (f *probeFakeService) Identity() string { return f.identity }

func (f *probeFakeService) Lemmatize(ctx context.Context, tokens []string) ([][]string, error) {
	f.calls.Add(1)
	if f.lemmatizeErr != nil {
		return nil, f.lemmatizeErr
	}
	out := make([][]string, len(tokens))
	for i, tok := range tokens {
		out[i] = []string{tok}
	}
	return out, nil
}

func TestIdentityHealthyServiceIsSpacy(t *testing.T) {
	// A service that answers the probe keeps its self-reported identity: the
	// healthy path must not change at all.
	svc := &probeFakeService{identity: "en/spacy-3.8.21"}
	p := NewWithService(svc)
	for i := 0; i < 5; i++ {
		if got := p.Identity(); got != "en/spacy-3.8.21" {
			t.Fatalf("Identity() call %d = %q, want en/spacy-3.8.21", i, got)
		}
	}
	if n := svc.calls.Load(); n != 1 {
		t.Errorf("probe ran %d times, want exactly 1", n)
	}
}

func TestIdentityFallsBackWhenLemmatizeUnavailable(t *testing.T) {
	// The service is up (identity non-empty) but /lemmatize fails: the processor
	// must report the fallback identity so search degrades visibly instead of
	// silently matching raw tokens.
	svc := &probeFakeService{identity: "en/spacy-3.8.21", lemmatizeErr: errors.New("lemmatize: status 404")}
	p := NewWithService(svc)
	if got := p.Identity(); got != FallbackIdentity {
		t.Fatalf("Identity() = %q, want %q", got, FallbackIdentity)
	}
	// The failed result is cached too: no re-probing on every call.
	for i := 0; i < 3; i++ {
		_ = p.Identity()
	}
	if n := svc.calls.Load(); n != 1 {
		t.Errorf("probe ran %d times after a failure, want exactly 1 (cached)", n)
	}
}

func TestIdentityUnavailableServiceIsNotProbed(t *testing.T) {
	// A service that is down reports "": that is the startup-degradation case
	// and must map to the fallback without spending a probe — the probe exists
	// for the up-but-broken case only, and a down service would only fail it.
	svc := &probeFakeService{identity: ""}
	p := NewWithService(svc)
	if got := p.Identity(); got != FallbackIdentity {
		t.Fatalf("Identity() = %q, want %q", got, FallbackIdentity)
	}
	if n := svc.calls.Load(); n != 0 {
		t.Errorf("probe ran %d times for an unavailable service, want 0", n)
	}
}

func TestIdentityNilServiceIsFallback(t *testing.T) {
	if got := New().Identity(); got != FallbackIdentity {
		t.Fatalf("Identity() = %q, want %q", got, FallbackIdentity)
	}
}

func TestIdentityProbeIsPerProcessorNotGlobal(t *testing.T) {
	// The cache lives on the processor, so a processor built later (a new
	// registry) probes again rather than inheriting another processor's result.
	a := &probeFakeService{identity: "en/spacy-3.8.21"}
	_ = NewWithService(a).Identity()
	_ = NewWithService(a).Identity()
	if n := a.calls.Load(); n != 2 {
		t.Errorf("two processors probed %d times in total, want 2", n)
	}
}

// standInScript is a stand-in language service honoring the real server.py
// stdout contract. With lemmatize=false it models the old script found in the
// field: ready line and /health fine, but no /lemmatize (404).
func standInScript(lemmatize bool) string {
	lemmatizeRoute := ""
	if lemmatize {
		// Like server.py, a non-array "tokens" is a 422, so a probe that sent
		// {"tokens":null} would be caught here as it would be in the field.
		lemmatizeRoute = `
        if self.path == "/lemmatize":
            toks = req.get("tokens")
            if not isinstance(toks, list):
                self.send_response(422); self.end_headers(); return
            body = json.dumps({"lemmas":[[t + "_lem"] for t in toks]}).encode()
            self.send_response(200)
            self.send_header("Content-Type","application/json")
            self.send_header("Content-Length",str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return`
	}
	return `#!/usr/bin/env python3
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/health":
            body = json.dumps({"language":"en","model":"fake","identity":"en/spacy-fake"}).encode()
            self.send_response(200)
            self.send_header("Content-Type","application/json")
            self.send_header("Content-Length",str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_response(404); self.end_headers()
    def do_POST(self):
        n = int(self.headers.get("Content-Length","0"))
        req = json.loads(self.rfile.read(n)) if n else {}
` + lemmatizeRoute + `
        if self.path != "/parse":
            self.send_response(404); self.end_headers(); return
        body = json.dumps({"tokens":[],"dependencies":[]}).encode()
        self.send_response(200)
        self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *a):
        pass

httpd = HTTPServer(("127.0.0.1", 0), H)
port = httpd.server_address[1]
sys.stdout.write(json.dumps({"event":"ready","port":port,"language":"en","model":"fake","identity":"en/spacy-fake"}) + "\n")
sys.stdout.flush()
httpd.serve_forever()
`
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake_langsvc.py")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func python3Path(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	for _, cand := range []string{"/usr/bin/python3", "/opt/homebrew/bin/python3"} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	t.Skip("python3 not found in test environment")
	return ""
}

func startManager(t *testing.T, lemmatize bool) *ls.Manager {
	t.Helper()
	m := ls.NewManager(python3Path(t), writeScript(t, standInScript(lemmatize)), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(m.Stop)
	return m
}

func TestIdentityEndToEndOldScriptWithoutLemmatize(t *testing.T) {
	// Reproduces the field defect end to end: a real Manager launches a script
	// that is up but has no /lemmatize. The Manager alone reports the spaCy
	// identity (that was the bug); the processor must still report fallback.
	m := startManager(t, false)
	if got := m.Identity(); got != "en/spacy-fake" {
		t.Fatalf("manager identity = %q, want en/spacy-fake (the service is up)", got)
	}
	p := NewWithService(m)
	if got := p.Identity(); got != FallbackIdentity {
		t.Fatalf("processor Identity() = %q, want %q", got, FallbackIdentity)
	}
	// And Lemmatize degrades to pass-through as before, never panics.
	got := p.Lemmatize([]language.Token{{Text: "looking"}})
	if len(got) != 1 || got[0].Lemmas[0] != "looking" {
		t.Errorf("degraded Lemmatize = %+v", got)
	}
}

func TestIdentityEndToEndHealthyScript(t *testing.T) {
	// Control for the end-to-end case: a script with /lemmatize keeps the
	// spaCy identity through the real Manager.
	m := startManager(t, true)
	p := NewWithService(m)
	if got := p.Identity(); got != "en/spacy-fake" {
		t.Fatalf("processor Identity() = %q, want en/spacy-fake", got)
	}
	got := p.Lemmatize([]language.Token{{Text: "looked"}})
	if len(got) != 1 || got[0].Lemmas[0] != "looked_lem" {
		t.Errorf("Lemmatize through the real Manager = %+v", got)
	}
}
