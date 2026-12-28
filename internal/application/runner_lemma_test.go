// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/language"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// switchableProcessor is a test processor whose Identity can be switched while
// running (simulating a language-service crash → processor degradation). The
// lemma-degradation tests of the search service in this package use it too.
type switchableProcessor struct {
	mu       sync.RWMutex
	identity string
	// calls counts Lemmatize invocations: the job layer calls it once per cue,
	// so a test infers from it which batch (batchSize=500) is being processed.
	calls atomic.Int64
}

func (p *switchableProcessor) Tag() language.Tag { return "en" }

func (p *switchableProcessor) Identity() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.identity
}

func (p *switchableProcessor) setIdentity(id string) {
	p.mu.Lock()
	p.identity = id
	p.mu.Unlock()
}

func (p *switchableProcessor) Tokenize(text string) []language.Token {
	var out []language.Token
	start := 0
	for i := 0; i <= len(text); i++ {
		if i == len(text) || text[i] == ' ' {
			if i > start {
				out = append(out, language.Token{Text: text[start:i], Start: start, Length: i - start})
			}
			start = i + 1
		}
	}
	return out
}

func (p *switchableProcessor) Normalize(s string) string { return strings.ToLower(s) }

func (p *switchableProcessor) Lemmatize(tokens []language.Token) []language.Lemma {
	p.calls.Add(1)
	out := make([]language.Lemma, len(tokens))
	for i, t := range tokens {
		out[i] = language.Lemma{TokenIndex: i, Lemmas: []string{strings.ToLower(t.Text)}}
	}
	return out
}

// lemmaFixture builds a database and inserts count cues (set lang=en, cues
// without lemmas).
func lemmaFixture(t *testing.T, count int) (*JobRunner, *sql.DB, *infsq.CueRepository, *infsq.SettingsRepository) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/lemma.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`,
		`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, sort_order, created_at, updated_at)
		 VALUES(1,1,'/m',1,1,0,'2026','2026')`,
		`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		 VALUES(1,1,1,'local','/m/v.mp4','v.mp4','unchanged','2026','2026')`,
		`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		 VALUES(1,1,1,'en','imported','2026','2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cues := infsq.NewCueRepository(db)
	settings := infsq.NewSettingsRepository(db)
	for i := 0; i < count; i++ {
		if _, err := db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
			VALUES(1, ?, ?, 'he was looking for it', '2026', '2026')`, i*1000, i*1000+900); err != nil {
			t.Fatal(err)
		}
	}
	app := &App{Repos: &Repos{Cues: cues, Settings: settings}}
	app.Settings = NewSettingsService(settings, nil, infsq.NewTxManager(db))
	return NewJobRunner(app), db, cues, settings
}

// registerSwitchable registers a switchableProcessor in the process-wide
// registry. The registry is process-wide state: the real en processor is
// restored at the end of the test to avoid polluting other tests.
func registerSwitchable(t *testing.T, p *switchableProcessor) {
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

func TestRebuildLemmaEngineChangeFails(t *testing.T) {
	// Scenario: the language service crashes during the 2nd batch of
	// rebuild-lemma → Identity goes from spaCy to fallback. 1201 cues
	// (batchSize=500): batch 1 is normal, Identity has changed before batch 2.
	// Asserted: the job fails (ErrLemmaEngineChanged), the error carries both
	// identities, and lemmaProcessor was not rewritten.
	r, db, _, settings := lemmaFixture(t, 1201)
	proc := &switchableProcessor{identity: "en/spacy-3.8.21"}
	registerSwitchable(t, proc)

	// Seed the previous lemmaProcessor value ("not overwritten" is the point).
	if err := settings.Put(context.Background(), 1, settingsKeyLemma, "en/old-engine", "2026"); err != nil {
		t.Fatal(err)
	}

	// Background: switch the engine once the 1st batch has processed 400 cues.
	// lemmatizeLang compares Identity only before each batch, so batch 1 runs to
	// completion; before batch 2 (from cue 501) the mismatch is found and the
	// job stops. The threshold is 400 rather than 500: headroom, so the switch
	// is guaranteed to land inside batch 1.
	go func() {
		for proc.calls.Load() < 400 {
			time.Sleep(2 * time.Millisecond)
		}
		proc.setIdentity("en/fallback-1")
	}()

	err := r.runRebuildLemma(context.Background(), scanQuietHandle{})
	if err == nil {
		t.Fatal("runRebuildLemma must fail when engine changes mid-job")
	}
	if !errors.Is(err, ErrLemmaEngineChanged) {
		t.Fatalf("err = %v, want ErrLemmaEngineChanged", err)
	}
	if !strings.Contains(err.Error(), "en/spacy-3.8.21") || !strings.Contains(err.Error(), "en/fallback-1") {
		t.Errorf("err must contain both identities, got %q", err.Error())
	}

	// lemmaProcessor not rewritten.
	m, err := settings.LoadMap(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if m[string(settingsKeyLemma)] != "en/old-engine" {
		t.Errorf("lemmaProcessor = %q, want en/old-engine (must not be overwritten)", m[string(settingsKeyLemma)])
	}

	// Batch 1 wrote lemmas (a partial result) and they stay on failure; the user
	// re-triggers and ClearAllLemma rebuilds everything.
	var done int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_text IS NOT NULL`).Scan(&done); err != nil {
		t.Fatal(err)
	}
	if done == 0 || done > 500 {
		t.Errorf("processed = %d, want 1..500 (first batch only)", done)
	}
}

func TestRebuildLemmaSucceedsNoSwitch(t *testing.T) {
	// Control: no engine switch → the job succeeds and lemmaProcessor is updated
	// to the current Identity.
	r, db, _, settings := lemmaFixture(t, 5)
	proc := &switchableProcessor{identity: "en/spacy-3.8.21"}
	registerSwitchable(t, proc)

	if err := r.runRebuildLemma(context.Background(), scanQuietHandle{}); err != nil {
		t.Fatalf("runRebuildLemma: %v", err)
	}
	m, err := settings.LoadMap(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if m[string(settingsKeyLemma)] != "en/spacy-3.8.21" {
		t.Errorf("lemmaProcessor = %q, want en/spacy-3.8.21", m[string(settingsKeyLemma)])
	}
	var done int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_text IS NOT NULL`).Scan(&done); err != nil {
		t.Fatal(err)
	}
	if done != 5 {
		t.Errorf("done = %d, want 5", done)
	}
}

// rebuild-lemma starts by clearing every lemma: pre-existing lemmas (from an
// older engine) are removed before the rebuild, so no row keeps stale data.
func TestRebuildLemmaClearsBeforeRebuild(t *testing.T) {
	r, db, _, _ := lemmaFixture(t, 3)
	proc := &switchableProcessor{identity: "en/new"}
	registerSwitchable(t, proc)
	if _, err := db.Exec(`UPDATE cues SET lemma_text='stale', lemma_json='[{"t":0,"l":["stale"]}]'`); err != nil {
		t.Fatal(err)
	}
	if err := r.runRebuildLemma(context.Background(), scanQuietHandle{}); err != nil {
		t.Fatal(err)
	}
	var stale int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_text='stale'`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Errorf("stale lemmas must be cleared by the rebuild, got %d", stale)
	}
	var fresh int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_text='he was looking for it'`).Scan(&fresh); err != nil {
		t.Fatal(err)
	}
	if fresh != 3 {
		t.Errorf("all cues must carry lemmas from the new engine, got %d", fresh)
	}
}
