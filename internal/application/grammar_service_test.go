// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/grammar"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// fakeParser is a stub for the GrammarParser port: records the sentence it
// receives, returns the preset result or error.
type fakeParser struct {
	available bool
	got       string
	calls     int
	err       error
}

func (f *fakeParser) Available() bool { return f.available }

func (f *fakeParser) Parse(_ context.Context, sentence string) (*grammar.ParseResult, error) {
	f.calls++
	f.got = sentence
	if f.err != nil {
		return nil, f.err
	}
	return &grammar.ParseResult{Tokens: []grammar.Token{{I: 0, Text: "Hi", Head: 0, IsRoot: true, Dep: "ROOT"}}}, nil
}

// fakeRemote is a stub for the RemoteGrammarParser port: records the base URL
// and sentence it receives, so the test can tell the remote path from the local
// one and assert which URL the setting produced.
type fakeRemote struct {
	gotURL  string
	gotText string
	calls   int
	err     error
}

func (f *fakeRemote) ParseRemote(_ context.Context, baseURL, sentence string) (*grammar.ParseResult, error) {
	f.calls++
	f.gotURL = baseURL
	f.gotText = sentence
	if f.err != nil {
		return nil, f.err
	}
	return &grammar.ParseResult{Tokens: []grammar.Token{{I: 0, Text: "Remote", Head: 0, IsRoot: true, Dep: "ROOT"}}}, nil
}

// grammarSettingsStub is a settings source whose language.url can be flipped
// between calls (simulating a PATCH from another client taking effect on the
// very next parse).
type grammarSettingsStub struct {
	url string
	// calls counts LoadMap invocations: the per-request read is what makes a
	// changed setting take effect immediately, so a cached read would be a bug.
	calls int
	err   error
}

func (g *grammarSettingsStub) LoadMap(domain.Context, domain.OwnerID) (map[string]string, error) {
	g.calls++
	if g.err != nil {
		return nil, g.err
	}
	return map[string]string{string(settings.KeyLanguageURL): g.url}, nil
}

func TestGrammarParseTrimsAndValidates(t *testing.T) {
	p := &fakeParser{available: true}
	svc := NewGrammarService(p, nil, nil)
	ctx := context.Background()

	if _, err := svc.Parse(ctx, 1, "   "); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("blank sentence must be ErrInvalid, got %v", err)
	}
	if _, err := svc.Parse(ctx, 1, strings.Repeat("a", grammar.MaxSentenceChars+1)); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("over-long sentence must be ErrInvalid, got %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("parser must not be called on invalid input, calls=%d", p.calls)
	}
	// Exactly 500 characters pass; leading/trailing whitespace is trimmed before
	// the sentence reaches the language service.
	if _, err := svc.Parse(ctx, 1, strings.Repeat("a", grammar.MaxSentenceChars)); err != nil {
		t.Fatalf("500-char sentence must be valid: %v", err)
	}
	if _, err := svc.Parse(ctx, 1, "  Hello world.  "); err != nil {
		t.Fatalf("valid sentence: %v", err)
	}
	if p.got != "Hello world." {
		t.Errorf("parser received %q, want trimmed %q", p.got, "Hello world.")
	}
	// CJK counts per character: 500 han characters are also legal (not 1500 bytes).
	if _, err := svc.Parse(ctx, 1, strings.Repeat("字", grammar.MaxSentenceChars)); err != nil {
		t.Fatalf("500 CJK chars must be valid: %v", err)
	}
}

func TestGrammarParseUnavailable(t *testing.T) {
	// Unavailable built-in language service maps to an explicit error code (HTTP
	// layer turns it into 503) instead of leaking an internal error.
	p := &fakeParser{available: false}
	svc := NewGrammarService(p, nil, nil)
	_, err := svc.Parse(context.Background(), 1, "Hello.")
	if !errors.Is(err, ErrLanguageServiceUnavailable) {
		t.Fatalf("want ErrLanguageServiceUnavailable, got %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("parser must not be called when unavailable, calls=%d", p.calls)
	}
	// Validation precedes the availability check: invalid input is still
	// ErrInvalid while the service is down (the user's mistake outranks the
	// server's).
	if _, err := svc.Parse(context.Background(), 1, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid input must still be ErrInvalid when unavailable, got %v", err)
	}
}

func TestGrammarParseNilParser(t *testing.T) {
	// nil parser (no language service wired): no panic, always unavailable.
	svc := NewGrammarService(nil, nil, nil)
	if _, err := svc.Parse(context.Background(), 1, "Hello."); !errors.Is(err, ErrLanguageServiceUnavailable) {
		t.Fatalf("want ErrLanguageServiceUnavailable, got %v", err)
	}
}

func TestGrammarParsePropagatesParserErrors(t *testing.T) {
	boom := errors.New("boom")
	p := &fakeParser{available: true, err: boom}
	svc := NewGrammarService(p, nil, nil)
	if _, err := svc.Parse(context.Background(), 1, "Hello."); !errors.Is(err, boom) {
		t.Fatalf("parser error must propagate, got %v", err)
	}
}

// The setting decides the path: a configured language.url goes to the remote
// parser with the normalized URL; an empty one goes to the built-in subprocess
// and never touches the remote. Both paths receive the trimmed sentence.
func TestGrammarParseRoutesByLanguageURL(t *testing.T) {
	local := &fakeParser{available: true}
	remote := &fakeRemote{}
	cfg := &grammarSettingsStub{url: "http://lang.example.com/"}
	svc := NewGrammarService(local, remote, cfg)
	ctx := context.Background()

	// Configured: remote path, trailing slash stripped, local untouched.
	res, err := svc.Parse(ctx, 1, "  Hello.  ")
	if err != nil {
		t.Fatal(err)
	}
	if res.Tokens[0].Text != "Remote" || remote.gotURL != "http://lang.example.com" || remote.gotText != "Hello." {
		t.Errorf("remote path: result=%+v url=%q text=%q", res.Tokens, remote.gotURL, remote.gotText)
	}
	if local.calls != 0 {
		t.Errorf("configured url must not use the local parser, calls=%d", local.calls)
	}

	// Unconfigured: local path, remote untouched — the pre-setting behaviour.
	cfg.url = ""
	if _, err := svc.Parse(ctx, 1, "Hello."); err != nil {
		t.Fatal(err)
	}
	if local.calls != 1 || local.got != "Hello." {
		t.Errorf("empty url must use the local parser: calls=%d got=%q", local.calls, local.got)
	}
	if remote.calls != 1 {
		t.Errorf("empty url must not call remote, calls=%d", remote.calls)
	}

	// The settings are read on every parse (no caching): a change from another
	// client takes effect with the next request.
	if cfg.calls != 2 {
		t.Errorf("settings must be read per request, reads=%d want 2", cfg.calls)
	}

	// Whitespace-only URL is "unconfigured" after normalization, like the empty
	// string; validation at PATCH time rejects it, but a hand-edited row must
	// still fall back rather than request " ///parse".
	cfg.url = "   "
	if _, err := svc.Parse(ctx, 1, "Hello."); err != nil {
		t.Fatal(err)
	}
	if remote.calls != 1 || local.calls != 2 {
		t.Errorf("blank url must fall back to local: remote=%d local=%d", remote.calls, local.calls)
	}
}

// With language.url set the remote path is used even while the built-in
// subprocess is down: the external service is a replacement, not an add-on, so
// its result must not be gated by the local availability.
func TestGrammarParseRemoteWhileLocalDown(t *testing.T) {
	local := &fakeParser{available: false}
	remote := &fakeRemote{}
	cfg := &grammarSettingsStub{url: "http://lang.example.com"}
	svc := NewGrammarService(local, remote, cfg)
	res, err := svc.Parse(context.Background(), 1, "Hello.")
	if err != nil {
		t.Fatalf("remote must serve while local is down: %v", err)
	}
	if res.Tokens[0].Text != "Remote" || remote.calls != 1 {
		t.Errorf("expected remote result, got %+v remote calls=%d", res.Tokens, remote.calls)
	}
	// Validation still comes first on the remote path.
	if _, err := svc.Parse(context.Background(), 1, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("blank sentence must be ErrInvalid before any upstream call, got %v", err)
	}
	if remote.calls != 1 {
		t.Errorf("invalid input must not reach the remote, calls=%d", remote.calls)
	}
}

// Errors of the external service are never masked by a fallback to the
// subprocess: a misconfigured URL would otherwise parse fine and the user would
// never learn the external service is not in use. The error is returned as-is
// for the interface layer to map (502/504).
func TestGrammarParseRemoteErrorsDoNotFallBack(t *testing.T) {
	local := &fakeParser{available: true}
	boom := &grammar.UpstreamError{StatusCode: 404, Detail: "no such image"}
	remote := &fakeRemote{err: boom}
	cfg := &grammarSettingsStub{url: "http://lang.example.com"}
	svc := NewGrammarService(local, remote, cfg)

	_, err := svc.Parse(context.Background(), 1, "Hello.")
	if !errors.Is(err, boom) {
		t.Fatalf("upstream error must propagate unchanged, got %v", err)
	}
	if local.calls != 0 {
		t.Fatalf("a remote failure must not fall back to the local parser, calls=%d", local.calls)
	}

	// Same for an unreachable service and for a failed settings read: both are
	// returned, neither triggers the subprocess.
	remote.err = &grammar.UpstreamUnreachableError{Err: errors.New("connection refused")}
	if _, err := svc.Parse(context.Background(), 1, "Hello."); err == nil {
		t.Fatal("unreachable upstream must error")
	}
	cfg.err = errors.New("db locked")
	if _, err := svc.Parse(context.Background(), 1, "Hello."); !errors.Is(err, cfg.err) {
		t.Fatalf("settings read failure must propagate, got %v", err)
	}
	if local.calls != 0 {
		t.Fatalf("no failure may fall back to the local parser, calls=%d", local.calls)
	}
}

// Without a remote parser (or without a settings source) the setting is inert:
// the service behaves exactly as before the setting existed. This is how the
// tests of the local path are wired, and it guards a nil dereference.
func TestGrammarParseWithoutRemoteIgnoresSetting(t *testing.T) {
	local := &fakeParser{available: true}
	cfg := &grammarSettingsStub{url: "http://lang.example.com"}
	svc := NewGrammarService(local, nil, cfg)
	if _, err := svc.Parse(context.Background(), 1, "Hello."); err != nil {
		t.Fatal(err)
	}
	if local.calls != 1 {
		t.Fatalf("nil remote must use the local parser, calls=%d", local.calls)
	}
	if cfg.calls != 0 {
		t.Errorf("settings must not be read when no remote is wired, reads=%d", cfg.calls)
	}

	// Remote wired but no settings source: same, the URL cannot be read.
	svc = NewGrammarService(local, &fakeRemote{}, nil)
	if _, err := svc.Parse(context.Background(), 1, "Hello."); err != nil {
		t.Fatal(err)
	}
	if local.calls != 2 {
		t.Fatalf("nil settings must use the local parser, calls=%d", local.calls)
	}
}

// The owner is what selects the URL: two users with different settings must
// each reach their own service on the same GrammarService instance.
func TestGrammarParsePerOwner(t *testing.T) {
	remote := &fakeRemote{}
	cfg := &perOwnerSettings{urls: map[domain.OwnerID]string{1: "http://one", 2: "http://two"}}
	svc := NewGrammarService(&fakeParser{available: true}, remote, cfg)

	if _, err := svc.Parse(context.Background(), 1, "Hi."); err != nil {
		t.Fatal(err)
	}
	if remote.gotURL != "http://one" {
		t.Errorf("owner 1 url = %q, want http://one", remote.gotURL)
	}
	if _, err := svc.Parse(context.Background(), 2, "Hi."); err != nil {
		t.Fatal(err)
	}
	if remote.gotURL != "http://two" {
		t.Errorf("owner 2 url = %q, want http://two", remote.gotURL)
	}
	// A third user has no setting: default empty, local path.
	if _, err := svc.Parse(context.Background(), 3, "Hi."); err != nil {
		t.Fatal(err)
	}
	if remote.calls != 2 {
		t.Errorf("unset owner must not reach remote, calls=%d", remote.calls)
	}
}

// perOwnerSettings serves a different language.url per owner (unset = default
// empty, like the real LoadMap).
type perOwnerSettings struct {
	urls map[domain.OwnerID]string
}

func (p *perOwnerSettings) LoadMap(_ domain.Context, owner domain.OwnerID) (map[string]string, error) {
	return map[string]string{string(settings.KeyLanguageURL): p.urls[owner]}, nil
}

// The settings read is per request, so owners parsing concurrently must not
// cross their URLs. A barrier releases every goroutine at once; each one
// asserts the URL its own call produced. The remote port carries no owner (it
// is not the remote's business), so the result is what correlates the call
// back to its goroutine: the fake echoes the base URL into the token text.
func TestGrammarParseConcurrentOwnersKeepTheirURLs(t *testing.T) {
	remote := &echoURLRemote{}
	cfg := &perOwnerSettings{urls: map[domain.OwnerID]string{
		1: "http://one",
		2: "http://two",
		3: "http://three",
	}}
	svc := NewGrammarService(nil, remote, cfg)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, len(cfg.urls))
	for owner, want := range cfg.urls {
		wg.Add(1)
		go func(owner domain.OwnerID, want string) {
			defer wg.Done()
			<-start
			res, err := svc.Parse(context.Background(), owner, "Hi.")
			if err != nil {
				errs <- fmt.Errorf("owner %d: %w", owner, err)
				return
			}
			if got := res.Tokens[0].Text; got != want {
				errs <- fmt.Errorf("owner %d parsed against %q, want %q", owner, got, want)
			}
		}(owner, want)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// echoURLRemote echoes the base URL it was called with into the token text, so
// the caller can tell which service answered.
type echoURLRemote struct{}

func (echoURLRemote) ParseRemote(_ context.Context, baseURL, _ string) (*grammar.ParseResult, error) {
	return &grammar.ParseResult{Tokens: []grammar.Token{{I: 0, Text: baseURL, Head: 0, IsRoot: true, Dep: "ROOT"}}}, nil
}

// The use case writes no log of its own: the access log records the request and
// the response, the language service client records the exchange, and writeError
// records the cause of a failure. A record here could only repeat those three,
// so GrammarService has no logger to inject — which is what the absence of any
// logging test in this file is about.
