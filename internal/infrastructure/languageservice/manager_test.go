// SPDX-License-Identifier: AGPL-3.0-only

package languageservice

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeScript writes a stand-in language service script (system python3 and a
// stdlib HTTP server) that honors the real server.py stdout contract without
// needing spaCy. mode selects the failure being exercised: ok, no-spacy (exits 1
// at startup), slow (never becomes ready), crash-after-ready, parse-bad
// (inconsistent parse response), parse-forest (a two-sentence parse with two
// roots, the shape spaCy returns for "Dogs bark. Cats meow.").
func fakeScript(t *testing.T, mode string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake_langsvc.py")
	script := `#!/usr/bin/env python3
import json, sys, time
from http.server import BaseHTTPRequestHandler, HTTPServer

MODE = "` + mode + `"

if MODE == "no-spacy":
    print("languageservice: import failed: No module named 'spacy'", file=sys.stderr, flush=True)
    sys.exit(1)
if MODE == "slow":
    time.sleep(120)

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
        if self.path == "/lemmatize":
            # One lemma list per token, derived from the token so the test can
            # tell the two apart and catch a mixed-up order.
            body = json.dumps({"lemmas":[[t + "_lem"] for t in req.get("tokens", [])]}).encode()
            self.send_response(200)
            self.send_header("Content-Type","application/json")
            self.send_header("Content-Length",str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if self.path != "/parse":
            self.send_response(404); self.end_headers(); return
        s = req.get("sentence", "")
        if MODE == 'parse-forest':
            # Two sentences -> two trees: roots at 1 and 4, one edge per
            # non-root token (n-2 = 4), exactly what en_core_web_sm returns.
            toks = [
                {"i":0,"text":"Dogs","lemma":"dog","pos":"NOUN","tag":"NNS","dep":"compound","head":1,"isRoot":False,"morph":""},
                {"i":1,"text":"bark","lemma":"bark","pos":"VERB","tag":"VBP","dep":"ROOT","head":1,"isRoot":True,"morph":""},
                {"i":2,"text":".","lemma":".","pos":"PUNCT","tag":".","dep":"punct","head":1,"isRoot":False,"morph":""},
                {"i":3,"text":"Cats","lemma":"cat","pos":"NOUN","tag":"NNS","dep":"nsubj","head":4,"isRoot":False,"morph":""},
                {"i":4,"text":"meow","lemma":"meow","pos":"VERB","tag":"VBP","dep":"ROOT","head":4,"isRoot":True,"morph":""},
                {"i":5,"text":".","lemma":".","pos":"PUNCT","tag":".","dep":"punct","head":4,"isRoot":False,"morph":""},
            ]
            deps = [{"from":1,"to":0,"label":"compound"},{"from":1,"to":2,"label":"punct"},
                    {"from":4,"to":3,"label":"nsubj"},{"from":4,"to":5,"label":"punct"}]
            body = json.dumps({"tokens":toks,"dependencies":deps}).encode()
            self.send_response(200)
            self.send_header("Content-Type","application/json")
            self.send_header("Content-Length",str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        # Normal: two tokens, "cat" as the single root with a det dependent;
        # parse-bad: the root claims a head elsewhere, which must be rejected
        # as inconsistent (two roots alone would be a valid forest).
        bad = MODE == 'parse-bad'
        toks = [
            {"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":False,"morph":""},
            {"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":0 if bad else 1,"isRoot":True,"morph":""},
        ]
        deps = [{"from":1,"to":0,"label":"det"}]
        body = json.dumps({"tokens":toks,"dependencies":deps}).encode()
        self.send_response(200)
        self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        return
    def log_message(self, *a):
        pass

httpd = HTTPServer(("127.0.0.1", 0), H)
port = httpd.server_address[1]
sys.stdout.write(json.dumps({"event":"ready","port":port,"language":"en","model":"fake","identity":"en/spacy-fake"}) + "\n")
sys.stdout.flush()
if MODE == "crash-after-ready":
    time.sleep(0.2)
    sys.exit(0)
try:
    httpd.serve_forever()
except KeyboardInterrupt:
    pass
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func python3Path(t *testing.T) string {
	t.Helper()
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

// After a successful start the manager must be available and Identity must come
// from the subprocess ready line.
func TestManagerStartExposesIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	m := NewManager(python3Path(t), fakeScript(t, "ok"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()
	if !m.Available() {
		t.Fatal("must be available after start")
	}
	if got := m.Identity(); got != "en/spacy-fake" {
		t.Errorf("identity = %q", got)
	}
}

func TestManagerStopKillsProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	m := NewManager(python3Path(t), fakeScript(t, "ok"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	port := m.port
	m.Stop()
	if m.Available() {
		t.Error("must be unavailable after stop")
	}
	// Nothing should be listening on the port anymore (SIGTERM ended the subprocess).
	time.Sleep(200 * time.Millisecond)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	if resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port)); err == nil {
		_ = resp.Body.Close()
		t.Errorf("server still listening on %d after stop", port)
	}
	// A second Stop must be a no-op.
	m.Stop()
}

func TestManagerMissingPython(t *testing.T) {
	m := NewManager("/nonexistent/python-xyz", fakeScript(t, "ok"), nil)
	if err := m.Start(context.Background()); err == nil {
		m.Stop()
		t.Fatal("start with missing python must fail")
	}
	// Idempotent: the second Start returns the same error without retrying.
	if err := m.Start(context.Background()); err == nil {
		t.Fatal("second start must fail again")
	}
	if m.Available() {
		t.Error("must not be available")
	}
	if m.Identity() != "" {
		t.Errorf("identity must be empty, got %q", m.Identity())
	}
}

func TestManagerNoSpacy(t *testing.T) {
	// Interpreter present but spaCy missing: exit 1, start fails, server degrades.
	m := NewManager(python3Path(t), fakeScript(t, "no-spacy"), nil)
	err := m.Start(context.Background())
	if err == nil {
		m.Stop()
		t.Fatal("no-spacy must fail")
	}
	if m.Available() {
		t.Error("must not be available")
	}
	// The error must pinpoint the cause: the exit status plus the Python stderr.
	// Logs go to a file in dev, so stderr is not inherited to the terminal and
	// this error is the only carrier of the reason.
	msg := err.Error()
	if !strings.Contains(msg, "exit status 1") {
		t.Errorf("error must carry exit status, got %q", msg)
	}
	if !strings.Contains(msg, "No module named 'spacy'") {
		t.Errorf("error must carry python stderr, got %q", msg)
	}
	// Regression: wrapping a nil sc.Err() with %w produces "%!w(<nil>)".
	if strings.Contains(msg, "%!") {
		t.Errorf("error has malformed formatting verb, got %q", msg)
	}
	// Idempotent: the second Start returns the same error.
	if err2 := m.Start(context.Background()); err2 == nil {
		t.Fatal("second start must fail again")
	}
}

func TestManagerStartTimeout(t *testing.T) {
	old := startTimeout
	startTimeout = 500 * time.Millisecond
	defer func() { startTimeout = old }()
	m := NewManager(python3Path(t), fakeScript(t, "slow"), nil)
	start := time.Now()
	err := m.Start(context.Background())
	if err == nil {
		m.Stop()
		t.Fatal("slow script must time out")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("timeout took too long: %s", elapsed)
	}
	// The timeout kill comes from the Go side, so the exit status must show a
	// signal kill, distinguishable from a missing-dependency exit 1.
	if msg := err.Error(); !strings.Contains(msg, "signal") {
		t.Errorf("timeout error must carry killed process state, got %q", msg)
	}
}

func TestTailBufferKeepsTail(t *testing.T) {
	// Only the last n bytes are kept: a chatty subprocess must not exhaust
	// memory, and what remains is the most recent output.
	b := newTailBuffer(16)
	_, _ = b.Write([]byte("0123456789"))
	if got := b.String(); got != "0123456789" {
		t.Fatalf("under limit must keep everything, got %q", got)
	}
	_, _ = b.Write([]byte("ABCDEFGHIJ"))
	if got, want := b.String(), "456789ABCDEFGHIJ"; got != want {
		t.Fatalf("tail = %q, want %q", got, want)
	}
	// A single write larger than the limit keeps only that write's tail.
	b = newTailBuffer(8)
	_, _ = b.Write([]byte("error: No module named 'spacy'"))
	if got, want := b.String(), " 'spacy'"; got != want {
		t.Fatalf("oversized write tail = %q, want %q", got, want)
	}
}

func TestManagerCrashRestartBudget(t *testing.T) {
	// crash-after-ready: the process exits after the ready line, watchProcess
	// detects it and relaunches up to maxRestarts times, then stays degraded.
	// The backoff is shortened to keep the test fast.
	oldBackoff := restartBackoff
	restartBackoff = 10 * time.Millisecond
	defer func() { restartBackoff = oldBackoff }()
	m := NewManager(python3Path(t), fakeScript(t, "crash-after-ready"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("initial start: %v", err)
	}
	defer m.Stop()
	// Wait until the restart budget is exhausted.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		restarts, stopped := m.restarts, m.stopped
		m.mu.Unlock()
		if stopped {
			t.Fatal("manager must not be stopped")
		}
		if restarts > maxRestarts {
			break // budget exhausted
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.mu.Lock()
	restarts := m.restarts
	m.mu.Unlock()
	if restarts <= maxRestarts {
		t.Errorf("restarts = %d, want > %d (budget exhausted)", restarts, maxRestarts)
	}
	if m.Available() {
		t.Error("must stay degraded after budget exhausted")
	}
}

func TestManagerParse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	m := NewManager(python3Path(t), fakeScript(t, "ok"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()

	res, err := m.Parse(context.Background(), "A cat")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Tokens) != 2 || res.Tokens[1].IsRoot != true || res.Tokens[1].Head != 1 {
		t.Errorf("tokens = %+v", res.Tokens)
	}
	if len(res.Dependencies) != 1 || res.Dependencies[0].From != 1 || res.Dependencies[0].To != 0 || res.Dependencies[0].Label != "det" {
		t.Errorf("dependencies = %+v", res.Dependencies)
	}
}

// An inconsistent response (a root whose head points at another token, a
// dependency count mismatch, ...) must be rejected: the frontend indexes tokens
// by these invariants when drawing, and any violation would produce broken or
// out-of-range graphs. This validation is the whole contract between the two
// processes.
func TestManagerParseRejectsInconsistentResponse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	m := NewManager(python3Path(t), fakeScript(t, "parse-bad"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()
	_, err := m.Parse(context.Background(), "A cat")
	if err == nil {
		t.Fatal("inconsistent parse response must be rejected")
	}
	if !strings.Contains(err.Error(), "root") && !strings.Contains(err.Error(), "dependencies") {
		t.Errorf("error should name the violated invariant, got %v", err)
	}
	// An inconsistent response is not a crash: the service stays available,
	// unlike the failed-request path that marks it crashed for relaunch.
	if !m.Available() {
		t.Error("service must still be available after a malformed response")
	}
}

// A two-sentence input is a forest: spaCy emits one ROOT per sentence and one
// edge per non-root token. The built-in path used to reject that as "expected
// exactly one root", although the contract never limits the input to one
// sentence — this is the regression test for the builtin side.
func TestManagerParseAcceptsForest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	m := NewManager(python3Path(t), fakeScript(t, "parse-forest"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()

	res, err := m.Parse(context.Background(), "Dogs bark. Cats meow.")
	if err != nil {
		t.Fatalf("two-sentence parse must validate: %v", err)
	}
	if len(res.Tokens) != 6 || len(res.Dependencies) != 4 {
		t.Fatalf("tokens/dependencies = %d/%d, want 6/4", len(res.Tokens), len(res.Dependencies))
	}
	roots := map[int]bool{}
	for _, tok := range res.Tokens {
		if tok.IsRoot {
			roots[tok.I] = true
		}
	}
	if len(roots) != 2 || !roots[1] || !roots[4] {
		t.Errorf("roots = %v, want {1 4}", roots)
	}
}

func TestManagerParseUnavailable(t *testing.T) {
	m := NewManager("python3", "nope.py", nil)
	// Never started, so unavailable: Parse must fail rather than panic or return
	// an empty result.
	if _, err := m.Parse(context.Background(), "x"); err == nil {
		t.Fatal("parse before start must fail")
	}
}

// Lemmatizing shares the subprocess with parsing: a started manager must
// round-trip tokens through /lemmatize and get one lemma list per token back, in
// request order.
func TestManagerStartAndLemmatize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	m := NewManager(python3Path(t), fakeScript(t, "ok"), nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()
	if !m.Available() {
		t.Fatal("must be available after start")
	}
	if got := m.Identity(); got != "en/spacy-fake" {
		t.Errorf("identity = %q", got)
	}
	lemmas, err := m.Lemmatize(context.Background(), []string{"looked", "times"})
	if err != nil {
		t.Fatal(err)
	}
	if len(lemmas) != 2 || len(lemmas[0]) == 0 || len(lemmas[1]) == 0 ||
		lemmas[0][0] != "looked_lem" || lemmas[1][0] != "times_lem" {
		t.Errorf("lemmas = %v", lemmas)
	}
}

// Before Start there is no subprocess to talk to, so lemmatizing must fail
// rather than silently echoing the input: deciding what a failure degrades to
// is the caller's job (the English processor falls back to its exception list),
// not the transport's.
func TestManagerLemmatizeBeforeStart(t *testing.T) {
	m := NewManager(python3Path(t), fakeScript(t, "ok"), nil)
	if _, err := m.Lemmatize(context.Background(), []string{"x"}); err == nil {
		t.Fatal("lemmatize before start must fail")
	}
}

// The subprocess exchange is logged like the external one: the URL (with the
// port, so a relaunch on a new port is visible), the status, the elapsed time
// and the item count. Lemmatize logs the batch size; Parse logs the token count.
func TestManagerLogsSubprocessExchange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	logger, buf := captureLogger()
	m := NewManager(python3Path(t), fakeScript(t, "ok"), logger)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()

	if _, err := m.Lemmatize(context.Background(), []string{"cats", "dogs"}); err != nil {
		t.Fatalf("lemmatize: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"level=INFO", "language service exchange", "/lemmatize", "status=200", "count=2", "elapsedMs="} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the lemmatize exchange record; log: %s", want, out)
		}
	}

	buf.Reset()
	if _, err := m.Parse(context.Background(), "A cat"); err != nil {
		t.Fatalf("parse: %v", err)
	}
	out = buf.String()
	for _, want := range []string{"language service exchange", "/parse", "status=200", "count=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the parse exchange record; log: %s", want, out)
		}
	}
	// The sentence belongs to the access log's record of the request, not to the
	// exchange — the exchange says which service answered, not what was asked.
	if strings.Contains(out, "A cat") {
		t.Errorf("the sentence must not be logged by the manager; log: %s", out)
	}
}

// A failed subprocess exchange is still one record, carrying the error.
func TestManagerLogsFailedExchange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix only")
	}
	logger, buf := captureLogger()
	m := NewManager(python3Path(t), fakeScript(t, "parse-bad"), logger)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Stop()

	if _, err := m.Parse(context.Background(), "A cat"); err == nil {
		t.Fatal("inconsistent parse response must be rejected")
	}
	out := buf.String()
	if !strings.Contains(out, "language service exchange failed") || !strings.Contains(out, "err=") {
		t.Errorf("a failed exchange must be recorded with its error; log: %s", out)
	}
	// The same failure classes as the external client's records: a subprocess
	// that hangs must not be invisible to a search for outcome=unreachable.
	if !strings.Contains(out, "outcome=bad_response") {
		t.Errorf("a contract violation must be recorded as outcome=bad_response; log: %s", out)
	}
}
