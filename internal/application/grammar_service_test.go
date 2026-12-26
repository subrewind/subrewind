// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/grammar"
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

func TestGrammarParseTrimsAndValidates(t *testing.T) {
	p := &fakeParser{available: true}
	svc := NewGrammarService(p)
	ctx := context.Background()

	if _, err := svc.Parse(ctx, "   "); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("blank sentence must be ErrInvalid, got %v", err)
	}
	if _, err := svc.Parse(ctx, strings.Repeat("a", grammar.MaxSentenceChars+1)); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("over-long sentence must be ErrInvalid, got %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("parser must not be called on invalid input, calls=%d", p.calls)
	}
	// Exactly 500 characters pass; leading/trailing whitespace is trimmed before
	// the sentence reaches the language service.
	if _, err := svc.Parse(ctx, strings.Repeat("a", grammar.MaxSentenceChars)); err != nil {
		t.Fatalf("500-char sentence must be valid: %v", err)
	}
	if _, err := svc.Parse(ctx, "  Hello world.  "); err != nil {
		t.Fatalf("valid sentence: %v", err)
	}
	if p.got != "Hello world." {
		t.Errorf("parser received %q, want trimmed %q", p.got, "Hello world.")
	}
	// CJK counts per character: 500 han characters are also legal (not 1500 bytes).
	if _, err := svc.Parse(ctx, strings.Repeat("字", grammar.MaxSentenceChars)); err != nil {
		t.Fatalf("500 CJK chars must be valid: %v", err)
	}
}

func TestGrammarParseUnavailable(t *testing.T) {
	// Unavailable language service maps to an explicit error code (HTTP layer
	// turns it into 503) instead of leaking an internal error.
	p := &fakeParser{available: false}
	svc := NewGrammarService(p)
	if svc.Available() {
		t.Fatal("Available must be false when parser is down")
	}
	_, err := svc.Parse(context.Background(), "Hello.")
	if !errors.Is(err, ErrLanguageServiceUnavailable) {
		t.Fatalf("want ErrLanguageServiceUnavailable, got %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("parser must not be called when unavailable, calls=%d", p.calls)
	}
	// Validation precedes the availability check: invalid input is still
	// ErrInvalid while the service is down (the user's mistake outranks the
	// server's).
	if _, err := svc.Parse(context.Background(), ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid input must still be ErrInvalid when unavailable, got %v", err)
	}
}

func TestGrammarParseNilParser(t *testing.T) {
	// nil parser (no language service wired): no panic, always unavailable.
	svc := NewGrammarService(nil)
	if svc.Available() {
		t.Fatal("nil parser must report unavailable")
	}
	if _, err := svc.Parse(context.Background(), "Hello."); !errors.Is(err, ErrLanguageServiceUnavailable) {
		t.Fatalf("want ErrLanguageServiceUnavailable, got %v", err)
	}
}

func TestGrammarParsePropagatesParserErrors(t *testing.T) {
	boom := errors.New("boom")
	p := &fakeParser{available: true, err: boom}
	svc := NewGrammarService(p)
	if _, err := svc.Parse(context.Background(), "Hello."); !errors.Is(err, boom) {
		t.Fatalf("parser error must propagate, got %v", err)
	}
}
