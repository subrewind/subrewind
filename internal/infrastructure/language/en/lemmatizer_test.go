// SPDX-License-Identifier: AGPL-3.0-only

package en

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/language"
)

// fakeLemmaService is the in-process stand-in for the language service. The
// behavior contract of the real Python subprocess is covered by the Python
// tests under internal/languageservice; what is tested here is the processor's
// orchestration: exception words first, batching, one-to-many, degradation.
type fakeLemmaService struct {
	identity string
	fn       func(token string) []string
	err      error // when non-nil, Lemmatize returns it
}

func (f *fakeLemmaService) Identity() string { return f.identity }

func (f *fakeLemmaService) Lemmatize(ctx context.Context, tokens []string) ([][]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([][]string, len(tokens))
	for i, tok := range tokens {
		out[i] = f.fn(tok)
	}
	return out, nil
}

func TestProcessorIdentityFallback(t *testing.T) {
	p := New()
	if got := p.Identity(); got != FallbackIdentity {
		t.Errorf("Identity() = %q, want %q", got, FallbackIdentity)
	}
}

func TestProcessorIdentitySpacy(t *testing.T) {
	svc := &fakeLemmaService{identity: "en/spacy-3.8.21", fn: func(s string) []string { return []string{s} }}
	p := NewWithService(svc)
	if got := p.Identity(); got != "en/spacy-3.8.21" {
		t.Errorf("Identity() = %q, want en/spacy-3.8.21", got)
	}
}

func TestProcessorIdentityServiceUnavailable(t *testing.T) {
	// A service that is injected but currently unavailable reports "" and must
	// not leak that into the identity: the fallback identity is what lets the
	// lemmaProcessorMismatch check notice the degradation.
	svc := &fakeLemmaService{identity: "", fn: func(s string) []string { return []string{s} }}
	p := NewWithService(svc)
	if got := p.Identity(); got != FallbackIdentity {
		t.Errorf("Identity() = %q, want %q", got, FallbackIdentity)
	}
}

func TestLemmatizeExceptionTable(t *testing.T) {
	// The exception tables win: gonna → [go,to]; better/worse stay unchanged.
	// Exception words must never reach the language service.
	svc := &fakeLemmaService{
		identity: "en/spacy-3.8.21",
		fn: func(s string) []string {
			t.Errorf("exception token %q must not reach language service", s)
			return []string{"WRONG"}
		},
	}
	p := NewWithService(svc)
	cases := []struct {
		in   string
		want []string
	}{
		{"gonna", []string{"go", "to"}},
		{"wanna", []string{"want", "to"}},
		{"i'm", []string{"i", "be"}},
		{"don't", []string{"do", "not"}},
		{"didn't", []string{"do", "not"}},
		{"can't", []string{"can", "not"}},
		{"won't", []string{"will", "not"}},
		{"better", []string{"better"}},
		{"worse", []string{"worse"}},
		{"best", []string{"best"}},
		{"worst", []string{"worst"}},
	}
	for _, c := range cases {
		got := p.Lemmatize([]language.Token{{Text: c.in}})
		if len(got) != 1 || !reflect.DeepEqual(got[0].Lemmas, c.want) {
			t.Errorf("Lemmatize(%q) = %+v, want %v", c.in, got, c.want)
		}
	}
}

func TestLemmatizeSpacyBatch(t *testing.T) {
	// Non-exception tokens go to the service in one batch and come back
	// index-aligned (TokenIndex is preserved).
	svc := &fakeLemmaService{
		identity: "en/spacy-3.8.21",
		fn: func(s string) []string {
			switch s {
			case "looking":
				return []string{"look"}
			case "tried":
				return []string{"try"}
			case "times":
				return []string{"time"}
			}
			return []string{s}
		},
	}
	p := NewWithService(svc)
	got := p.Lemmatize([]language.Token{
		{Text: "looking"}, {Text: "gonna"}, {Text: "tried"}, {Text: "times"},
	})
	want := []language.Lemma{
		{TokenIndex: 0, Lemmas: []string{"look"}},
		{TokenIndex: 1, Lemmas: []string{"go", "to"}},
		{TokenIndex: 2, Lemmas: []string{"try"}},
		{TokenIndex: 3, Lemmas: []string{"time"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Lemmatize = %+v, want %+v", got, want)
	}
}

func TestLemmatizeSpacyOneToMany(t *testing.T) {
	// One-to-many: the service returns several lemmas for one token.
	svc := &fakeLemmaService{
		identity: "en/spacy-3.8.21",
		fn: func(s string) []string {
			if s == "men" {
				return []string{"man", "person"}
			}
			return []string{s}
		},
	}
	p := NewWithService(svc)
	got := p.Lemmatize([]language.Token{{Text: "men"}})
	if len(got) != 1 || !reflect.DeepEqual(got[0].Lemmas, []string{"man", "person"}) {
		t.Errorf("one-to-many: %+v", got)
	}
}

func TestLemmatizeDegradedPassThrough(t *testing.T) {
	// No service (degraded): non-exception tokens come back as-is, exception
	// words still expand.
	p := New()
	got := p.Lemmatize([]language.Token{{Text: "LOOKING"}, {Text: "gonna"}})
	want := []language.Lemma{
		{TokenIndex: 0, Lemmas: []string{"looking"}},
		{TokenIndex: 1, Lemmas: []string{"go", "to"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("degraded Lemmatize = %+v, want %+v", got, want)
	}
}

func TestLemmatizeServiceErrorFallsBack(t *testing.T) {
	// A failed service call returns the batch as-is instead of propagating the
	// error: lemma search must degrade, never go down.
	svc := &fakeLemmaService{err: fmt.Errorf("service down")}
	p := NewWithService(svc)
	got := p.Lemmatize([]language.Token{{Text: "looking"}})
	if len(got) != 1 || got[0].Lemmas[0] != "looking" {
		t.Errorf("service error: %+v", got)
	}
}

// shortLemmaService answers with fewer entries than requested.
type shortLemmaService struct{}

func (s *shortLemmaService) Identity() string { return "en/spacy-3.8.21" }

func (s *shortLemmaService) Lemmatize(ctx context.Context, tokens []string) ([][]string, error) {
	return [][]string{{"look"}}, nil
}

func TestLemmatizeServiceLengthMismatchFallsBack(t *testing.T) {
	// A response whose length disagrees with the request is treated like a
	// failure; otherwise a misaligned batch would attach lemmas to the wrong
	// tokens.
	got := NewWithService(&shortLemmaService{}).Lemmatize(
		[]language.Token{{Text: "looking"}, {Text: "tried"}})
	want := []language.Lemma{
		{TokenIndex: 0, Lemmas: []string{"looking"}},
		{TokenIndex: 1, Lemmas: []string{"tried"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("length mismatch: %+v, want %+v", got, want)
	}
}

func TestLemmatizeEmptyInput(t *testing.T) {
	p := New()
	if got := p.Lemmatize(nil); got != nil {
		t.Errorf("empty input: %+v", got)
	}
}

func TestLemmatizeUppercaseInput(t *testing.T) {
	// Case folding: LOOKING reaches the service as looking.
	var seen string
	svc := &fakeLemmaService{
		identity: "en/spacy-3.8.21",
		fn: func(s string) []string {
			seen = s
			return []string{"look"}
		},
	}
	p := NewWithService(svc)
	p.Lemmatize([]language.Token{{Text: "LOOKING"}})
	if seen != "looking" {
		t.Errorf("service saw %q, want lowercase looking", seen)
	}
}

func TestLemmatizeCleanEmptyLemma(t *testing.T) {
	// The service returns an empty-string lemma (the empty-token case): that
	// token produces no lemma entry at all.
	svc := &fakeLemmaService{
		identity: "en/spacy-3.8.21",
		fn:       func(s string) []string { return []string{""} },
	}
	p := NewWithService(svc)
	got := p.Lemmatize([]language.Token{{Text: "xyz"}})
	if len(got) != 0 {
		t.Errorf("empty lemma filtered: %+v", got)
	}
}
