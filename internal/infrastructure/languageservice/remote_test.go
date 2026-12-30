// SPDX-License-Identifier: AGPL-3.0-only

package languageservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/grammar"
)

// stubUpstream is a stand-in external language service: it records the method,
// path and body of the last /parse request and answers with a preset status and
// body. A path other than /parse answers 404, as the real service does.
type stubUpstream struct {
	calls  atomic.Int32
	method atomic.Value
	path   atomic.Value
	body   atomic.Value // raw request body
	status int
	reply  string
	hang   time.Duration
}

func (u *stubUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.calls.Add(1)
		u.method.Store(r.Method)
		u.path.Store(r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		u.body.Store(string(raw))
		if u.hang > 0 {
			select {
			case <-time.After(u.hang):
			case <-r.Context().Done():
				return
			}
		}
		if u.path.Load() != "/parse" {
			http.NotFound(w, r)
			return
		}
		if u.status == 0 {
			u.status = http.StatusOK
		}
		w.WriteHeader(u.status)
		_, _ = w.Write([]byte(u.reply))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// twoTokenParse is a contract-conforming parse of "A cat": one root, one edge.
const twoTokenParse = `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`

// twoTreeForest is a contract-conforming parse of "Dogs bark. Cats meow.": the
// exact shape en_core_web_sm returns (verified against the model). Two
// sentences make two trees, so two roots and n-2 = 4 edges, none crossing from
// one tree into the other.
const twoTreeForest = `{"tokens":[` +
	`{"i":0,"text":"Dogs","lemma":"dog","pos":"NOUN","tag":"NNS","dep":"compound","head":1,"isRoot":false,"morph":"Number=Plur"},` +
	`{"i":1,"text":"bark","lemma":"bark","pos":"VERB","tag":"VBP","dep":"ROOT","head":1,"isRoot":true,"morph":""},` +
	`{"i":2,"text":".","lemma":".","pos":"PUNCT","tag":".","dep":"punct","head":1,"isRoot":false,"morph":""},` +
	`{"i":3,"text":"Cats","lemma":"cat","pos":"NOUN","tag":"NNS","dep":"nsubj","head":4,"isRoot":false,"morph":"Number=Plur"},` +
	`{"i":4,"text":"meow","lemma":"meow","pos":"VERB","tag":"VBP","dep":"ROOT","head":4,"isRoot":true,"morph":""},` +
	`{"i":5,"text":".","lemma":".","pos":"PUNCT","tag":".","dep":"punct","head":4,"isRoot":false,"morph":""}],` +
	`"dependencies":[{"from":1,"to":0,"label":"compound"},{"from":1,"to":2,"label":"punct"},{"from":4,"to":3,"label":"nsubj"},{"from":4,"to":5,"label":"punct"}]}`

func TestParseRemotePostsToParseWithSentence(t *testing.T) {
	up := &stubUpstream{reply: twoTokenParse}
	srv := up.start(t)
	m := NewRemoteManager()

	// The base URL is a parameter, not state: the same manager can talk to a
	// different service on the next call (one instance serves every user).
	res, err := m.ParseRemote(context.Background(), srv.URL, "A cat")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(res.Tokens) != 2 || res.Tokens[1].IsRoot != true || res.Tokens[1].Head != 1 {
		t.Errorf("tokens = %+v", res.Tokens)
	}
	if len(res.Dependencies) != 1 || res.Dependencies[0].From != 1 || res.Dependencies[0].To != 0 || res.Dependencies[0].Label != "det" {
		t.Errorf("dependencies = %+v", res.Dependencies)
	}
	// The wire shape matches the built-in subprocess contract: POST <url>/parse
	// with {"sentence": ...} — nothing else in the body.
	if up.method.Load() != http.MethodPost || up.path.Load() != "/parse" {
		t.Errorf("request = %v %v, want POST /parse", up.method.Load(), up.path.Load())
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(up.body.Load().(string)), &sent); err != nil {
		t.Fatalf("request body is not JSON: %v", up.body.Load())
	}
	if sent["sentence"] != "A cat" || len(sent) != 1 {
		t.Errorf("request body = %v, want exactly {sentence: A cat}", sent)
	}

	// A second call against another service goes to that one's URL.
	other := &stubUpstream{reply: twoTokenParse}
	srv2 := other.start(t)
	if _, err := m.ParseRemote(context.Background(), srv2.URL, "A dog"); err != nil {
		t.Fatal(err)
	}
	if other.calls.Load() != 1 || up.calls.Load() != 1 {
		t.Errorf("each service must receive exactly its own call: %d / %d", up.calls.Load(), other.calls.Load())
	}
}

func TestParseRemoteRejectsNon2xx(t *testing.T) {
	// The upstream answers 422 with its own error body: the result is an
	// UpstreamError carrying the status and a body snippet, so the client can
	// tell "the container rejected the sentence" from "the container is down".
	up := &stubUpstream{status: http.StatusUnprocessableEntity, reply: `{"code":"sentence_too_long","message":"..."}`}
	srv := up.start(t)
	_, err := NewRemoteManager().ParseRemote(context.Background(), srv.URL, strings.Repeat("a", 501))
	var ue *grammar.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("want *grammar.UpstreamError, got %v", err)
	}
	if ue.StatusCode != 422 || !strings.Contains(ue.Detail, "sentence_too_long") {
		t.Errorf("upstream error = %+v", *ue)
	}
	// An UpstreamError is not an UnreachableError: the service did answer.
	var uu *grammar.UpstreamUnreachableError
	if errors.As(err, &uu) {
		t.Error("a non-2xx answer must not be classified as unreachable")
	}
}

// A 404 is what a wrong image behind language.url looks like (a web server
// that has no /parse). The error must keep the status so the user can see it.
func TestParseRemoteWrongServiceIsUpstreamError(t *testing.T) {
	up := &stubUpstream{status: http.StatusNotFound, reply: `<html>404 page not found</html>`}
	srv := up.start(t)
	_, err := NewRemoteManager().ParseRemote(context.Background(), srv.URL, "Hi")
	var ue *grammar.UpstreamError
	if !errors.As(err, &ue) || ue.StatusCode != 404 {
		t.Fatalf("want UpstreamError{404}, got %v", err)
	}
	// The snippet is trimmed: a JSON/HTML error body with a trailing newline
	// must not put the newline into the error message.
	if ue.Detail != "<html>404 page not found</html>" {
		t.Errorf("detail = %q", ue.Detail)
	}
}

// The body snippet is bounded at 512 bytes: an error page must not inflate the
// error that ends up in logs and responses.
func TestParseRemoteTruncatesErrorBody(t *testing.T) {
	up := &stubUpstream{status: http.StatusInternalServerError, reply: strings.Repeat("x", 10_000)}
	srv := up.start(t)
	_, err := NewRemoteManager().ParseRemote(context.Background(), srv.URL, "Hi")
	var ue *grammar.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("want *grammar.UpstreamError, got %v", err)
	}
	if len(ue.Detail) != upstreamDetailLimit {
		t.Errorf("detail length = %d, want %d", len(ue.Detail), upstreamDetailLimit)
	}
	if !strings.Contains(ue.Error(), "500") {
		t.Errorf("error message must carry the status, got %q", ue.Error())
	}
}

func TestParseRemoteUnreachable(t *testing.T) {
	// A closed listener refuses connections: an UpstreamUnreachableError wrapping
	// the client error, and — crucially — not a timeout.
	up := &stubUpstream{reply: twoTokenParse}
	srv := up.start(t)
	url := srv.URL
	srv.Close() // nothing listens any more

	_, err := NewRemoteManager().ParseRemote(context.Background(), url, "Hi")
	var uu *grammar.UpstreamUnreachableError
	if !errors.As(err, &uu) {
		t.Fatalf("want *grammar.UpstreamUnreachableError, got %v", err)
	}
	var ue *grammar.UpstreamError
	if errors.As(err, &ue) {
		t.Error("connection refused must not be UpstreamError")
	}
	// The interface layer classifies by net.Error.Timeout(): refused is not one.
	var ne net.Error
	if errors.As(uu.Err, &ne) && ne.Timeout() {
		t.Error("connection refused must not look like a timeout (would map to 504 instead of 502)")
	}
}

func TestParseRemoteTimeout(t *testing.T) {
	// A hanging upstream plus a short http.Client.Timeout: the error is
	// Unreachable (nothing answered) whose cause is a net.Error with Timeout(),
	// which is what the interface layer maps to 504. Production uses 60s; the
	// classification only depends on the client's timeout firing, not on how
	// long it is.
	up := &stubUpstream{reply: twoTokenParse, hang: 2 * time.Second}
	srv := up.start(t)
	m := NewRemoteManager()
	if m.httpClient.Timeout != grammar.UpstreamTimeout {
		t.Errorf("default timeout = %s, want %s (shared with the subprocess client)", m.httpClient.Timeout, grammar.UpstreamTimeout)
	}
	m.SetClientTimeoutForTest(200 * time.Millisecond)

	start := time.Now()
	_, err := m.ParseRemote(context.Background(), srv.URL, "Hi")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("the client timeout must end the wait, took %s", elapsed)
	}
	var uu *grammar.UpstreamUnreachableError
	if !errors.As(err, &uu) {
		t.Fatalf("want *grammar.UpstreamUnreachableError, got %v", err)
	}
	var ne net.Error
	if !errors.As(uu.Err, &ne) || !ne.Timeout() {
		t.Errorf("the cause must be a net.Error whose Timeout() is true, got %v", uu.Err)
	}
	var ue *grammar.UpstreamError
	if errors.As(err, &ue) {
		t.Error("a timeout must not be UpstreamError")
	}
}

// A cancelled request context (client went away) surfaces through the same
// Unreachable wrapper, so the handler's error path is uniform.
func TestParseRemoteContextCancelled(t *testing.T) {
	up := &stubUpstream{reply: twoTokenParse, hang: 2 * time.Second}
	srv := up.start(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewRemoteManager().ParseRemote(ctx, srv.URL, "Hi")
	var uu *grammar.UpstreamUnreachableError
	if !errors.As(err, &uu) || !errors.Is(uu.Err, context.Canceled) {
		t.Fatalf("cancelled ctx must surface as Unreachable wrapping context.Canceled, got %v", err)
	}
}

// A 2xx whose body is not a parse result is an upstream error carrying the
// status it claimed: the service answered, so it is not "unreachable".
func TestParseRemoteNonJSONBody(t *testing.T) {
	up := &stubUpstream{status: http.StatusOK, reply: `<html>welcome to nginx</html>`}
	srv := up.start(t)
	_, err := NewRemoteManager().ParseRemote(context.Background(), srv.URL, "Hi")
	var ue *grammar.UpstreamError
	if !errors.As(err, &ue) || ue.StatusCode != 200 {
		t.Fatalf("want UpstreamError{200} for a non-JSON body, got %v", err)
	}
	var uu *grammar.UpstreamUnreachableError
	if errors.As(err, &uu) {
		t.Error("a 2xx answer must not be classified as unreachable")
	}
}

// Every invariant the subprocess path enforces is enforced here too, through
// the same function: a service that returns a graph the frontend cannot draw
// must be rejected, not passed on. Two roots on their own are NOT a violation
// (see TestParseRemoteAcceptsForest): each case here breaks something else.
func TestParseRemoteRejectsInconsistentResponse(t *testing.T) {
	cases := map[string]string{
		"no tokens": `{"tokens":[],"dependencies":[]}`,
		"no root":   `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":false,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		// Two roots but still one edge: the second "root" keeps its det edge, so
		// the edge count (n-2 = 0) does not match, and the edge also points the
		// root's head at another token.
		"two roots one edge": `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":true,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"head out of":        `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":5,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"i mismatch":         `{"tokens":[{"i":1,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"edge count":         `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[]}`,
		"edge to self":       `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":0,"to":0,"label":"det"}]}`,
		"label disagree":     `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"amod"}]}`,
		// Edge count is right (n-1) but the edge comes from the wrong token: the
		// diagram would attach "A" to a token the parse does not name as its head.
		"edge from disagrees": `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":0,"to":1,"label":"det"}]}`,
		// Root whose head points at another token: a cycle in the making.
		"root head not self": `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":0,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
	}
	for name, body := range cases {
		up := &stubUpstream{status: http.StatusOK, reply: body}
		srv := up.start(t)
		_, err := NewRemoteManager().ParseRemote(context.Background(), srv.URL, "A cat")
		var ue *grammar.UpstreamError
		if !errors.As(err, &ue) {
			t.Errorf("%s: inconsistent response must be UpstreamError, got %v", name, err)
			continue
		}
		if ue.StatusCode != 200 || ue.Detail == "" {
			t.Errorf("%s: upstream error = %+v, want status 200 and the violated invariant as detail", name, *ue)
		}
	}
}

// The forest that spaCy really returns for a two-sentence input must be
// accepted and passed through intact: the contract limits characters, not
// sentence count, and the frontend draws one tree per root. Before the fix this
// was rejected as "expected exactly one root".
func TestParseRemoteAcceptsForest(t *testing.T) {
	up := &stubUpstream{status: http.StatusOK, reply: twoTreeForest}
	srv := up.start(t)
	res, err := NewRemoteManager().ParseRemote(context.Background(), srv.URL, "Dogs bark. Cats meow.")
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
	// Each tree's edges stay within that tree: tree 1 is tokens 0-2 under root
	// 1, tree 2 is tokens 3-5 under root 4.
	for _, d := range res.Dependencies {
		if (d.From <= 2) != (d.To <= 2) {
			t.Errorf("edge %d->%d crosses between the two trees", d.From, d.To)
		}
	}
}

// The subprocess path and the remote path must reject the same bodies: both go
// through validateParseResult. This pins the sharing — a second copy of the
// invariants would drift.
func TestValidateParseResultSharedByBothPaths(t *testing.T) {
	var res grammar.ParseResult
	if err := json.Unmarshal([]byte(twoTokenParse), &res); err != nil {
		t.Fatal(err)
	}
	if err := validateParseResult(&res); err != nil {
		t.Fatalf("conforming parse must validate: %v", err)
	}
	// Dropping the edge makes the count disagree with the (still single) root.
	res.Dependencies = nil
	if err := validateParseResult(&res); err == nil {
		t.Fatal("a missing edge must fail validation")
	}
}

// validateParseResult is spelled out case by case on a decoded result, so each
// invariant is shown to fail on its own and to pass when satisfied. The forest
// case is the regression: the edge budget is n-roots, not n-1.
func TestValidateParseResultInvariants(t *testing.T) {
	forest := func(mutate func(*grammar.ParseResult)) string {
		t.Helper()
		var res grammar.ParseResult
		if err := json.Unmarshal([]byte(twoTreeForest), &res); err != nil {
			t.Fatal(err)
		}
		mutate(&res)
		return mustJSON(t, &res)
	}
	// dropEdge removes edge k, leaving its token without an incoming edge.
	dropEdge := func(k int) func(*grammar.ParseResult) {
		return func(r *grammar.ParseResult) { r.Dependencies = append(r.Dependencies[:k], r.Dependencies[k+1:]...) }
	}

	cases := map[string]struct {
		body  string
		valid bool
		want  string // substring of the error when invalid
	}{
		"forest, 2 roots n-2 edges": {twoTreeForest, true, ""},
		"single tree, 1 root n-1":   {twoTokenParse, true, ""},
		// Zero roots with the matching edge count (n-0 = 6) is still invalid:
		// a forest needs at least one tree.
		"no root, edge count matches": {forest(func(r *grammar.ParseResult) {
			for i := range r.Tokens {
				r.Tokens[i].IsRoot = false
			}
			r.Dependencies = append(r.Dependencies, grammar.Dependency{From: 0, To: 1, Label: "ROOT"})
		}), false, "no root"},
		// Two roots but only n-3 edges: one token is left dangling.
		"forest with a missing edge": {forest(dropEdge(0)), false, "expected 4 dependencies"},
		// One root (the second demoted) but n-2 edges: token 3 is then edgeless.
		"one root, forest edge count": {forest(func(r *grammar.ParseResult) {
			r.Tokens[4].IsRoot = false
		}), false, "expected 5 dependencies"},
		// Edge count is right, but two edges end at the same token and token 5
		// has none: the count alone cannot see this, the per-token check can.
		"duplicate edge, count matches": {forest(func(r *grammar.ParseResult) {
			r.Dependencies[3] = grammar.Dependency{From: 1, To: 0, Label: "compound"}
		}), false, "two incoming"},
		"root head not self": {forest(func(r *grammar.ParseResult) {
			r.Tokens[4].Head = 3
		}), false, "root 4 has head 3"},
		"edge from disagrees with head": {forest(func(r *grammar.ParseResult) {
			r.Dependencies[0].From = 4
		}), false, "disagrees with token head"},
		"label disagrees with dep": {forest(func(r *grammar.ParseResult) {
			r.Dependencies[2].Label = "obj"
		}), false, "disagrees with token dep"},
		"edge out of range": {forest(func(r *grammar.ParseResult) {
			r.Dependencies[2].To = 9
		}), false, "out of range"},
		"i mismatch": {forest(func(r *grammar.ParseResult) {
			r.Tokens[3].I = 7
		}), false, "inconsistent i/head"},
		"empty tokens": {`{"tokens":[],"dependencies":[]}`, false, "empty tokens"},
	}
	for name, tc := range cases {
		var res grammar.ParseResult
		if err := json.Unmarshal([]byte(tc.body), &res); err != nil {
			t.Errorf("%s: fixture is not JSON: %v", name, err)
			continue
		}
		err := validateParseResult(&res)
		switch {
		case tc.valid && err != nil:
			t.Errorf("%s: conforming parse must validate, got %v", name, err)
		case !tc.valid && err == nil:
			t.Errorf("%s: must fail validation (want %q)", name, tc.want)
		case !tc.valid && !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: error = %q, want it to contain %q", name, err, tc.want)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A base URL that http.NewRequestWithContext cannot parse is reported as
// unreachable, not as an internal error: the cause is the settings row.
func TestParseRemoteUnparsableBaseURL(t *testing.T) {
	_, err := NewRemoteManager().ParseRemote(context.Background(), "http://[::1]:namedport", "Hi")
	var uu *grammar.UpstreamUnreachableError
	if !errors.As(err, &uu) {
		t.Fatalf("unparsable base URL must be UpstreamUnreachableError, got %v", err)
	}
}

// captureLogger returns a logger writing text lines into the returned buffer at
// the lowest level, so the tests can assert on what an exchange recorded.
func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// Every call leaves one Info record of the exchange with the external service:
// the target URL, the status, the elapsed time and the token count. A failure
// is still one record, with the error class — timeout and unreachable both
// answer 502/504 but point at different fixes.
func TestParseRemoteLogsExchange(t *testing.T) {
	up := &stubUpstream{reply: twoTokenParse}
	srv := up.start(t)
	logger, buf := captureLogger()
	m := NewRemoteManager()
	m.SetLogger(logger)

	// Success: URL, status, token count, elapsed.
	if _, err := m.ParseRemote(context.Background(), srv.URL, "A cat"); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"level=INFO", "language service exchange", "url=" + srv.URL + "/parse", "status=200", "count=2", "elapsedMs="} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the exchange record; log: %s", want, out)
		}
	}

	// Upstream status: it answered something it should not have.
	up.status, up.reply = http.StatusNotFound, `<html>404</html>`
	buf.Reset()
	if _, err := m.ParseRemote(context.Background(), srv.URL, "A cat"); err == nil {
		t.Fatal("404 upstream must error")
	}
	out = buf.String()
	for _, want := range []string{"language service exchange failed", "status=404", "outcome=upstream_status"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the failed exchange record; log: %s", want, out)
		}
	}

	// Unreachable: nothing answered, status 0.
	buf.Reset()
	srv.Close()
	if _, err := m.ParseRemote(context.Background(), srv.URL, "A cat"); err == nil {
		t.Fatal("closed upstream must error")
	}
	out = buf.String()
	for _, want := range []string{"outcome=unreachable", "status=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the unreachable exchange record; log: %s", want, out)
		}
	}
}

// A timeout is recorded as outcome=timeout, distinct from unreachable.
func TestParseRemoteLogsTimeout(t *testing.T) {
	up := &stubUpstream{reply: twoTokenParse, hang: 2 * time.Second}
	srv := up.start(t)
	logger, buf := captureLogger()
	m := NewRemoteManager()
	m.SetLogger(logger)
	m.SetClientTimeoutForTest(100 * time.Millisecond)

	if _, err := m.ParseRemote(context.Background(), srv.URL, "Hi"); err == nil {
		t.Fatal("hanging upstream must time out")
	}
	out := buf.String()
	if !strings.Contains(out, "outcome=timeout") || !strings.Contains(out, "status=0") {
		t.Errorf("a timeout must be recorded as outcome=timeout with status=0; log: %s", out)
	}
}

// A nil logger (the constructor default) must not panic on any path.
func TestParseRemoteWithoutLoggerIsSilent(t *testing.T) {
	up := &stubUpstream{reply: twoTokenParse}
	srv := up.start(t)
	m := NewRemoteManager()
	if _, err := m.ParseRemote(context.Background(), srv.URL, "A cat"); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if _, err := m.ParseRemote(context.Background(), srv.URL, "A cat"); err == nil {
		t.Fatal("closed upstream must error")
	}
}
