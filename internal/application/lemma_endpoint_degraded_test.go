// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/search"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
)

// upButNoLemmatizeService models the field defect at the application layer: the
// language service is up and reports its spaCy identity (ready line, /health),
// but /lemmatize answers 404 (an old server.py). The real en processor sits in
// the registry, so these tests cover the whole chain from the broken endpoint to
// the three user-visible consequences.
type upButNoLemmatizeService struct{}

func (upButNoLemmatizeService) Identity() string { return "en/spacy-3.8.21" }

func (upButNoLemmatizeService) Lemmatize(context.Context, []string) ([][]string, error) {
	return nil, errors.New("lemmatize: status 404")
}

// registerRealEnProcessor installs a real en processor backed by svc as the only
// processor; the registry is restored afterwards so other tests are unaffected.
func registerRealEnProcessor(t *testing.T, svc inflang.LemmaService) *inflang.Processor {
	t.Helper()
	proc := inflang.NewWithService(svc)
	reg := language.NewRegistry()
	reg.Register(proc)
	language.SetDefaultRegistry(reg)
	t.Cleanup(func() {
		restore := language.NewRegistry()
		restore.Register(inflang.New())
		language.SetDefaultRegistry(restore)
	})
	return proc
}

func TestSearchDegradedWhenLemmatizeEndpointMissing(t *testing.T) {
	// The index was built with spaCy (lemmaProcessor=en/spacy-3.8.21) and now
	// /lemmatize is gone. Before the fix the processor reported the spaCy
	// identity (taken from the healthy /health), so lemma search ran as "lemma"
	// over pass-through query tokens — which cannot match the spaCy lemmas in
	// the index — and lemmaDegraded stayed false: the frontend could not tell.
	svc, system, searcher := degradeFixture(t, "en/spacy-3.8.21", "en/spacy-3.8.21")
	// degradeFixture registers a stub processor; the real one replaces it.
	registerRealEnProcessor(t, upButNoLemmatizeService{})

	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "looking", Mode: "lemma"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !out.LemmaDegraded {
		t.Fatal("lemmaDegraded must be true when /lemmatize is missing")
	}
	if searcher.lastMode != search.ModeExact {
		t.Errorf("mode = %q, want exact (degraded)", searcher.lastMode)
	}

	info, err := system.InfoFor(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !info.LemmaProcessorMismatch {
		t.Fatal("lemmaProcessorMismatch must be true when /lemmatize is missing")
	}
}

func TestRebuildLemmaUnderMissingLemmatizeIsHonestNotSilent(t *testing.T) {
	// Before the fix this job wrote pass-through "lemmas" for the whole library
	// and stamped lemmaProcessor=en/spacy-3.8.21: an index labelled spaCy that
	// held raw tokens, published as succeeded. The engine-switch guard does not
	// fire here (the identity is the fallback from the first batch on, so there
	// is no switch to detect), which is the existing degraded-rebuild semantics;
	// what the fix changes is that the stamp now tells the truth. The identity
	// and the content agree, so the index is not a wrong one — it is a fallback
	// index that search treats as such.
	r, _, _, settings := lemmaFixture(t, 3)
	registerRealEnProcessor(t, upButNoLemmatizeService{})
	if err := settings.Put(context.Background(), 1, settingsKeyLemma, "en/spacy-3.8.21", "2026"); err != nil {
		t.Fatal(err)
	}

	if err := r.runRebuildLemma(context.Background(), scanQuietHandle{}); err != nil {
		t.Fatalf("runRebuildLemma under a steady fallback identity: %v", err)
	}
	m, err := settings.LoadMap(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	// The stamp must no longer claim spaCy: that claim was the silent part.
	if got := m[string(settingsKeyLemma)]; got != inflang.FallbackIdentity {
		t.Errorf("lemmaProcessor = %q, want %q (the identity that really built the index)", got, inflang.FallbackIdentity)
	}
	// And search over that index is honest too: the stored identity equals the
	// live one, so it is a fallback index queried as a fallback index.
	svc := NewSearchService(&fakeSearcher{}, settings, nil)
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "looking", Mode: "lemma"})
	if err != nil {
		t.Fatal(err)
	}
	if out.LemmaDegraded {
		t.Errorf("a fallback-built index matches the live fallback identity; degraded = %v", out.LemmaDegraded)
	}
}

// healthyLemmaService answers /lemmatize like a real service: the control that
// the same chain stays in lemma mode when the endpoint works.
type healthyLemmaService struct{}

func (healthyLemmaService) Identity() string { return "en/spacy-3.8.21" }

func (healthyLemmaService) Lemmatize(_ context.Context, tokens []string) ([][]string, error) {
	out := make([][]string, len(tokens))
	for i, tok := range tokens {
		if tok == "looking" {
			out[i] = []string{"look"}
			continue
		}
		out[i] = []string{tok}
	}
	return out, nil
}

func TestSearchNotDegradedWhenLemmatizeEndpointWorks(t *testing.T) {
	svc, system, searcher := degradeFixture(t, "en/spacy-3.8.21", "en/spacy-3.8.21")
	registerRealEnProcessor(t, healthyLemmaService{})

	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "looking", Mode: "lemma"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if out.LemmaDegraded || searcher.lastMode != search.ModeLemma {
		t.Fatalf("healthy service must stay in lemma mode: degraded=%v mode=%q", out.LemmaDegraded, searcher.lastMode)
	}
	info, err := system.InfoFor(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if info.LemmaProcessorMismatch {
		t.Fatal("lemmaProcessorMismatch must be false for a healthy service")
	}
}
