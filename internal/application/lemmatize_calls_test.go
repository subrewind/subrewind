// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/search"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// countingProcessor records every Lemmatize call and the number of tokens in
// it, and answers like a tiny exception table ("went" → "go", "looking" →
// "look") so highlights can be asserted too. Each call stands for one
// language-service round trip (~45 ms on a slow NAS), which is the quantity
// these tests bound.
type countingProcessor struct {
	calls []int // tokens per call
}

func (p *countingProcessor) Tag() language.Tag            { return "en" }
func (p *countingProcessor) Identity() string             { return "en/counting-1" }
func (p *countingProcessor) Normalize(text string) string { return strings.ToLower(text) }

func (p *countingProcessor) Tokenize(text string) []language.Token {
	var out []language.Token
	for _, f := range strings.Fields(text) {
		idx := strings.Index(text, f)
		out = append(out, language.Token{Text: f, Start: idx, Length: len(f)})
	}
	return out
}

func (p *countingProcessor) Lemmatize(tokens []language.Token) []language.Lemma {
	p.calls = append(p.calls, len(tokens))
	out := make([]language.Lemma, 0, len(tokens))
	for i, t := range tokens {
		lemma := map[string]string{"went": "go", "looking": "look", "watched": "watch"}[strings.ToLower(t.Text)]
		if lemma == "" {
			lemma = t.Text
		}
		out = append(out, language.Lemma{TokenIndex: i, Lemmas: []string{lemma}})
	}
	return out
}

var _ language.Processor = (*countingProcessor)(nil)

// pageSearcher returns a fixed page of hits so the highlight path has real
// work to do.
type pageSearcher struct{ items []search.Hit }

func (f *pageSearcher) Search(_ domain.Context, _ *search.Query, _ search.Filter) (search.Result, error) {
	return search.Result{Items: f.items}, nil
}

func (f *pageSearcher) CountCandidates(_ domain.Context, _ *search.Query, _ search.Filter) (int64, error) {
	return int64(len(f.items)), nil
}

// countingFixture is degradeFixture with the counting processor and a page
// of hits, with the index identity matching so lemma mode really runs.
func countingFixture(t *testing.T, proc *countingProcessor, hits int) *SearchService {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/counting.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	settings := infsq.NewSettingsRepository(db)
	if err := settings.Put(context.Background(), 1, settingsKeyLemma, proc.Identity(), "2026"); err != nil {
		t.Fatal(err)
	}
	reg := language.NewRegistry()
	reg.Register(proc)
	language.SetDefaultRegistry(reg)
	t.Cleanup(func() {
		restore := language.NewRegistry()
		restore.Register(inflang.New())
		language.SetDefaultRegistry(restore)
	})
	items := make([]search.Hit, hits)
	for i := range items {
		// Eight tokens each, several of which are lemma hits the surface
		// form misses — exactly the tokens the old per-token path asked about.
		items[i] = search.Hit{CueID: int64(i + 1), Text: "He went there and she watched it closely yesterday"}
	}
	return NewSearchService(&pageSearcher{items: items}, settings, nil)
}

// A lemma search over a page of hits costs TWO language-service round trips
// regardless of page size or query length: one for the query words, one for
// every token on the page. Before the batching it was one per query word plus
// one per token per hit — hundreds on a NAS, seconds of latency.
func TestSearchBatchesLemmatizeCalls(t *testing.T) {
	proc := &countingProcessor{}
	svc := countingFixture(t, proc, 20)

	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "he went watched", Mode: "lemma"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.LemmaDegraded {
		t.Fatal("lemma mode must run (index identity matches)")
	}
	if len(proc.calls) != 2 {
		t.Fatalf("Lemmatize calls = %d (sizes %v), want exactly 2: query words + one page batch", len(proc.calls), proc.calls)
	}
	// The first call is the query (3 words), the second the page's tokens.
	if proc.calls[0] != 3 {
		t.Errorf("query call carried %d tokens, want 3", proc.calls[0])
	}
	// Page batch: 20 hits × 8 tokens, minus the words that highlight on the
	// surface ("he") and minus repeats — so well under 160 but more than 0.
	if proc.calls[1] == 0 || proc.calls[1] >= 160 {
		t.Errorf("page call carried %d tokens; want the deduplicated non-surface tokens of the page", proc.calls[1])
	}
	// And the highlights still find the lemma hits: "went" and "watched" via
	// the table, "he" on the surface. Every hit must carry all three.
	for i, h := range out.Items {
		if len(h.Highlights) != 3 {
			t.Errorf("hit %d: %d highlights, want 3 (he, went, watched): %+v", i, len(h.Highlights), h.Highlights)
		}
	}
}

// A second page (cursor) is again two calls: nothing is cached across
// requests, and nothing leaks either.
func TestSearchBatchesLemmatizeCallsPerPage(t *testing.T) {
	proc := &countingProcessor{}
	svc := countingFixture(t, proc, 5)
	for n := 0; n < 3; n++ {
		if _, err := svc.Search(context.Background(), 1, SearchInput{Query: "went", Mode: "lemma"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(proc.calls) != 6 {
		t.Fatalf("Lemmatize calls over 3 searches = %d (sizes %v), want 6", len(proc.calls), proc.calls)
	}
}

// Exact mode never asks the processor: highlights match on the surface only.
func TestExactSearchNeverLemmatizes(t *testing.T) {
	proc := &countingProcessor{}
	svc := countingFixture(t, proc, 5)
	if _, err := svc.Search(context.Background(), 1, SearchInput{Query: "went", Mode: "exact"}); err != nil {
		t.Fatal(err)
	}
	if len(proc.calls) != 0 {
		t.Fatalf("Lemmatize calls in exact mode = %d, want 0", len(proc.calls))
	}
}
