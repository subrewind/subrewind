// SPDX-License-Identifier: AGPL-3.0-only

// Package en implements the English language processor. Tokenization mirrors
// FTS5 unicode61 (a run of alphanumerics is one token; an intra-word
// apostrophe is kept, leading/trailing ones are dropped); lemmatization is
// the Go exception tables plus batch lemmatization by the spaCy language
// service. Tokenization iterates by grapheme cluster (rivo/uniseg), never by
// rune.
package en

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/subrewind/subrewind/internal/domain/language"
	ls "github.com/subrewind/subrewind/internal/infrastructure/languageservice"
)

// FallbackIdentity is the processor identity while degraded: no language
// service, or one that is up but cannot lemmatize (see Identity). When the index
// was built with spaCy and the service degrades at run time, the change in
// Identity is detected by the lemmaProcessorMismatch check, which falls back to
// exact search and prompts for a rebuild.
const FallbackIdentity = "en/fallback-1"

// LemmaService is the language service the processor depends on
// (languageservice.Manager; tests substitute an in-process fake).
type LemmaService interface {
	// Identity returns the current service identity, or "" while unavailable.
	Identity() string
	// Lemmatize lemmatizes a batch: the result is index-aligned with tokens
	// (one-to-many is expressed inside the element).
	Lemmatize(ctx context.Context, tokens []string) ([][]string, error)
}

// Processor implements the English language processor.
type Processor struct {
	svc LemmaService
	// probeOnce guards the one-time /lemmatize probe whose result decides
	// whether the service's self-reported identity may be trusted (see Identity).
	probeOnce sync.Once
	// lemmatizeOK is the probe result, valid after probeOnce has run.
	lemmatizeOK bool
}

var _ language.Processor = (*Processor)(nil)

// New returns a processor without a language service (always degraded).
func New() *Processor { return &Processor{} }

// NewWithService builds the spaCy-backed processor.
func NewWithService(svc LemmaService) *Processor { return &Processor{svc: svc} }

// Service returns the injected service (nil when none was injected).
func (p *Processor) Service() LemmaService { return p.svc }

// Tag returns the BCP-47 tag.
func (p *Processor) Tag() language.Tag { return "en" }

// Identity is the processor identity written to user_settings.lemmaProcessor:
// en/spacy-<version> only when the service is available AND can actually
// lemmatize, en/fallback-1 otherwise. The search degradation decision, the
// system-info mismatch flag and the rebuild-lemma engine-switch guard all read
// it, so a service that is up but cannot lemmatize must not report the spaCy
// identity: Lemmatize would pass every token through while callers believe the
// lemma index is good.
func (p *Processor) Identity() string {
	if p.svc == nil {
		return FallbackIdentity
	}
	id := p.svc.Identity()
	if id == "" {
		return FallbackIdentity
	}
	// The service's identity comes from its ready line, which says nothing about
	// the /lemmatize endpoint: an older server.py (one that only has /health and
	// /parse) answers the ready line and /health fine and 404s /lemmatize, while
	// the manager keeps reporting it available. So the endpoint is probed once
	// before the identity is trusted.
	p.probeOnce.Do(func() {
		// An empty batch is the cheapest valid /lemmatize request: server.py
		// answers 200 {"lemmas":[]} without running the model. It must be an
		// empty, non-nil slice: nil marshals to {"tokens":null}, which server.py
		// rejects with 422 and the probe would wrongly degrade a healthy service.
		// Any error (404 from an old script, transport failure, misaligned
		// response) means lemmatization would silently degrade, so the identity
		// degrades instead.
		_, err := p.svc.Lemmatize(context.Background(), []string{})
		p.lemmatizeOK = err == nil
	})
	if !p.lemmatizeOK {
		return FallbackIdentity
	}
	return id
}

// Normalize folds case and accents; both indexing and querying go through it.
func (p *Processor) Normalize(text string) string {
	return fold(text)
}

// Tokenize returns tokens with UTF-16 ranges for highlighting.
func (p *Processor) Tokenize(text string) []language.Token {
	ts := Tokenize(text)
	out := make([]language.Token, len(ts))
	for i, t := range ts {
		out[i] = language.Token{Text: t.Text, Start: t.Start, Length: t.Length}
	}
	return out
}

// Lemmatize is one-to-many (gonna → [go, to]). Exception-table hits yield the
// table value; the remaining tokens are sent to the service in one batch as
// token text. When the service is unavailable or the call fails, every token
// is returned as-is (the degraded path) so search stays usable; the degradation
// itself is made visible through Identity(), not by failing here. The query
// side (about 10 tokens at a time) and the indexing side (a batch of 500 cues'
// tokens) share this implementation.
func (p *Processor) Lemmatize(tokens []language.Token) []language.Lemma {
	if len(tokens) == 0 {
		return nil
	}
	out := make([]language.Lemma, 0, len(tokens))
	pending := make([]int, 0, len(tokens)) // indices of tokens not caught by the tables
	pendingTexts := make([]string, 0, len(tokens))
	for i, t := range tokens {
		// Look up by the folded form (lowercase + unified apostrophe); the
		// tables are stored lowercase.
		w := foldForLookup(t.Text)
		if ls, ok := exceptionLookup(w); ok {
			out = append(out, language.Lemma{TokenIndex: i, Lemmas: ls})
			continue
		}
		pending = append(pending, i)
		pendingTexts = append(pendingTexts, w)
	}
	if len(pending) == 0 {
		return out
	}
	// One synchronous batch call; the client's 60s timeout is the backstop.
	if p.svc != nil {
		if lemmas, err := p.svc.Lemmatize(context.Background(), pendingTexts); err == nil && len(lemmas) == len(pending) {
			for k, idx := range pending {
				if ls := cleanLemmas(lemmas[k]); len(ls) > 0 {
					out = append(out, language.Lemma{TokenIndex: idx, Lemmas: ls})
				}
			}
			sortByTokenIndex(out)
			return out
		}
	}
	// Degraded: return as-is in token order (pendingTexts[k] belongs to pending[k]).
	for k, idx := range pending {
		out = append(out, language.Lemma{TokenIndex: idx, Lemmas: []string{pendingTexts[k]}})
	}
	sortByTokenIndex(out)
	return out
}

// sortByTokenIndex sorts ascending by TokenIndex. lemma_text concatenates the
// preferred lemmas, and token order decides adjacency in the FTS phrase, so
// exception hits and batch results must be merged back in original token order.
func sortByTokenIndex(ls []language.Lemma) {
	sort.Slice(ls, func(i, j int) bool { return ls[i].TokenIndex < ls[j].TokenIndex })
}

// cleanLemmas drops empty strings.
func cleanLemmas(ls []string) []string {
	out := make([]string, 0, len(ls))
	for _, l := range ls {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// foldForLookup folds a token to the form used for table lookup and the
// service call (lowercase + unified apostrophe).
func foldForLookup(text string) string {
	lowered := strings.ToLower(text)
	return strings.ReplaceAll(lowered, "’", "'")
}

// Compile-time check: Manager satisfies LemmaService.
var _ LemmaService = (*ls.Manager)(nil)
