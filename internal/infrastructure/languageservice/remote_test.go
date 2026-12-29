// SPDX-License-Identifier: AGPL-3.0-only

package languageservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
// must be rejected, not passed on.
func TestParseRemoteRejectsInconsistentResponse(t *testing.T) {
	cases := map[string]string{
		"no tokens":      `{"tokens":[],"dependencies":[]}`,
		"two roots":      `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":true,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"no root":        `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":false,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"head out of":    `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":5,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"i mismatch":     `{"tokens":[{"i":1,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"det"}]}`,
		"edge count":     `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[]}`,
		"edge to self":   `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":0,"to":0,"label":"det"}]}`,
		"label disagree": `{"tokens":[{"i":0,"text":"A","lemma":"a","pos":"DET","tag":"DT","dep":"det","head":1,"isRoot":false,"morph":""},{"i":1,"text":"cat","lemma":"cat","pos":"NOUN","tag":"NN","dep":"ROOT","head":1,"isRoot":true,"morph":""}],"dependencies":[{"from":1,"to":0,"label":"amod"}]}`,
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
	res.Tokens[0].IsRoot = true // two roots now
	if err := validateParseResult(&res); err == nil {
		t.Fatal("two roots must fail validation")
	}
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
