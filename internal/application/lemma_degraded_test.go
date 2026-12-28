// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/search"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// degradeProcessor is a processor whose identity can be set per test: it stands
// for "the index was built with identity A, the live processor is B".
type degradeProcessor struct{ identity string }

func (p *degradeProcessor) Tag() language.Tag                                  { return "en" }
func (p *degradeProcessor) Identity() string                                   { return p.identity }
func (p *degradeProcessor) Tokenize(text string) []language.Token              { return nil }
func (p *degradeProcessor) Normalize(text string) string                       { return text }
func (p *degradeProcessor) Lemmatize(tokens []language.Token) []language.Lemma { return nil }

var _ language.Processor = (*degradeProcessor)(nil)

// registerDegradeProcessor installs p as the only processor; the registry is
// restored to the default en processor afterwards so other tests are unaffected.
func registerDegradeProcessor(t *testing.T, p *degradeProcessor) {
	t.Helper()
	reg := language.NewRegistry()
	reg.Register(p)
	language.SetDefaultRegistry(reg)
	t.Cleanup(func() {
		restore := language.NewRegistry()
		restore.Register(inflang.New())
		language.SetDefaultRegistry(restore)
	})
}

// degradeFixture builds the database (user + settings repository + the stored
// lemmaProcessor) and registers a processor with currentIdentity.
func degradeFixture(t *testing.T, storedProcessor, currentIdentity string) (*SearchService, *SystemService, *fakeSearcher) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/degrade.db")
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
	if storedProcessor != "" {
		if err := settings.Put(context.Background(), 1, settingsKeyLemma, storedProcessor, "2026"); err != nil {
			t.Fatal(err)
		}
	}
	registerDegradeProcessor(t, &degradeProcessor{identity: currentIdentity})
	searcher := &fakeSearcher{}
	return NewSearchService(searcher, settings, nil), NewSystemService(fakeUserCount{}, settings, nil), searcher
}

// fakeSearcher satisfies search.Searcher and records the mode it was called
// with (degraded must arrive as exact).
type fakeSearcher struct {
	lastMode search.Mode
}

func (f *fakeSearcher) Search(_ domain.Context, q *search.Query, _ search.Filter) (search.Result, error) {
	f.lastMode = q.Mode
	return search.Result{Items: []search.Hit{}}, nil
}

func (f *fakeSearcher) CountCandidates(_ domain.Context, _ *search.Query, _ search.Filter) (int64, error) {
	return 0, nil
}

type fakeUserCount struct{}

func (fakeUserCount) Count(_ domain.Context) (int64, error) { return 1, nil }

func TestLemmaDegradedOnIdentityMismatch(t *testing.T) {
	// The index was built with identity en/spacy-3.8.21 (stored in
	// user_settings.lemmaProcessor), the live processor is en/fallback-1 (the
	// language service is down) → lemma search returns lemmaDegraded=true and
	// runs with exact semantics.
	svc, system, searcher := degradeFixture(t, "en/spacy-3.8.21", "en/fallback-1")

	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "lemma"})
	if err != nil {
		t.Fatalf("svc: %v", err)
	}
	if !out.LemmaDegraded {
		t.Fatal("lemmaDegraded must be true on identity mismatch")
	}
	if searcher.lastMode != search.ModeExact {
		t.Errorf("mode = %q, want exact (degraded)", searcher.lastMode)
	}

	// system-info side: lemmaProcessorMismatch = true, and the stored identity is reported.
	info, err := system.InfoFor(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if info.LemmaProcessor != "en/spacy-3.8.21" {
		t.Errorf("stored processor = %q", info.LemmaProcessor)
	}
	if !info.LemmaProcessorMismatch {
		t.Fatal("lemmaProcessorMismatch must be true")
	}
}

func TestLemmaNotDegradedOnIdentityMatch(t *testing.T) {
	// Matching identities → no degradation.
	svc, system, searcher := degradeFixture(t, "en/spacy-3.8.21", "en/spacy-3.8.21")

	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "lemma"})
	if err != nil {
		t.Fatalf("svc: %v", err)
	}
	if out.LemmaDegraded {
		t.Fatal("lemmaDegraded must be false when identity matches")
	}
	if searcher.lastMode != search.ModeLemma {
		t.Errorf("mode = %q, want lemma", searcher.lastMode)
	}

	info, err := system.InfoFor(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if info.LemmaProcessorMismatch {
		t.Fatal("lemmaProcessorMismatch must be false")
	}
}

func TestLemmaDegradedWhenProcessorEmpty(t *testing.T) {
	// lemmaProcessor never written (no lemma index was ever built) → degraded.
	svc, _, searcher := degradeFixture(t, "", "en/spacy-3.8.21")
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "lemma"})
	if err != nil {
		t.Fatalf("svc: %v", err)
	}
	if !out.LemmaDegraded {
		t.Fatal("lemmaDegraded must be true when stored processor is empty")
	}
	if searcher.lastMode != search.ModeExact {
		t.Errorf("mode = %q, want exact (degraded)", searcher.lastMode)
	}
}

// An explicit exact query is never flagged as degraded: the user asked for exact.
func TestExactModeIsNeverDegraded(t *testing.T) {
	svc, _, searcher := degradeFixture(t, "en/spacy-3.8.21", "en/fallback-1")
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact"})
	if err != nil {
		t.Fatalf("svc: %v", err)
	}
	if out.LemmaDegraded {
		t.Fatal("an explicit exact search must not report lemmaDegraded")
	}
	if searcher.lastMode != search.ModeExact {
		t.Errorf("mode = %q, want exact", searcher.lastMode)
	}
}

// No processor registered for the target language at all → degraded (the
// registry is empty).
func TestLemmaDegradedWithoutProcessor(t *testing.T) {
	svc, _, searcher := degradeFixture(t, "en/spacy-3.8.21", "en/spacy-3.8.21")
	language.SetDefaultRegistry(language.NewRegistry())
	t.Cleanup(func() {
		restore := language.NewRegistry()
		restore.Register(inflang.New())
		language.SetDefaultRegistry(restore)
	})
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "lemma"})
	if err != nil {
		t.Fatalf("svc: %v", err)
	}
	if !out.LemmaDegraded || searcher.lastMode != search.ModeExact {
		t.Errorf("no processor must degrade: degraded=%v mode=%q", out.LemmaDegraded, searcher.lastMode)
	}
}

// Info (the public handshake) carries the owner-independent parts only; the
// per-user lemma processor fields are filled by InfoFor.
func TestSystemInfoOwnerIndependent(t *testing.T) {
	_, system, _ := degradeFixture(t, "en/spacy-3.8.21", "en/fallback-1")
	info, err := system.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.ContractVersion != ContractVersion || info.ServerVersion != ServerVersion || !info.UserBootstrapped {
		t.Errorf("base info = %+v", info)
	}
	if len(info.Languages) != 1 || info.Languages[0] != "en" {
		t.Errorf("languages = %v, want [en] from the registry", info.Languages)
	}
	if info.LemmaProcessor != "" || info.LemmaProcessorMismatch {
		t.Errorf("Info must not fill per-user lemma fields, got %+v", info)
	}
	if info.LemmaIndexKnown {
		t.Error("with a nil cue repository the progress must stay unknown")
	}
}
