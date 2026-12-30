// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/settings"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// taggedProcessor is a per-tag test processor: lemma = lowercased word,
// Identity fixed. It records the cue texts each tag processed, to assert "the
// right processor was picked for the language".
type taggedProcessor struct {
	tag      language.Tag
	identity string

	mu    sync.Mutex
	seen  []string // token texts Lemmatize received (in call order)
	calls int
}

func (p *taggedProcessor) Tag() language.Tag         { return p.tag }
func (p *taggedProcessor) Identity() string          { return p.identity }
func (p *taggedProcessor) Normalize(s string) string { return strings.ToLower(s) }

func (p *taggedProcessor) Tokenize(text string) []language.Token {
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

func (p *taggedProcessor) Lemmatize(tokens []language.Token) []language.Lemma {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	out := make([]language.Lemma, len(tokens))
	for i, t := range tokens {
		p.seen = append(p.seen, t.Text)
		out[i] = language.Lemma{TokenIndex: i, Lemmas: []string{strings.ToLower(t.Text)}}
	}
	return out
}

func (p *taggedProcessor) texts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

// registerTagged replaces the process-wide registry with the given processors
// and restores the real en processor at the end of the test.
func registerTagged(t *testing.T, procs ...language.Processor) {
	t.Helper()
	reg := language.NewRegistry()
	for _, p := range procs {
		reg.Register(p)
	}
	language.SetDefaultRegistry(reg)
	t.Cleanup(func() {
		restore := language.NewRegistry()
		restore.Register(inflang.New())
		language.SetDefaultRegistry(restore)
	})
}

// lemmitizeFixture builds the database: video 1 (local, directory 1), video 2
// (no local source: directory_id NULL), each with an en set; video 1 also has a
// zh set. Cue texts carry a language and video prefix so ownership can be
// asserted.
//
//	v1/en: "en v1 a" (lemma already filled "EN V1 A!")  "en v1 b"
//	v1/zh: "zh v1 c"
//	v2/en: "en v2 d"
//
// targetLang is the target language in the settings; the empty string takes
// LoadMap's default (en). As with rebuild-lemma: the lemma job only processes
// the target language's cues; other languages are neither computed nor touched.
func lemmitizeFixture(t *testing.T, targetLang string) (*JobRunner, *sql.DB, *infsq.CueRepository) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/lemmatize.db")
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
		 VALUES(1,1,1,'local','/m/v1.mp4','v1.mp4','unchanged','2026','2026')`,
		// A video without a local source (directory_id NULL, no path): the set
		// and its cues still exist and still need lemmas.
		`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		 VALUES(2,1,NULL,'local',NULL,'standalone title','unchanged','2026','2026')`,
		`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		 VALUES(1,1,1,'en','imported','2026','2026')`,
		`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		 VALUES(2,1,1,'zh','imported','2026','2026')`,
		`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		 VALUES(3,1,2,'en','imported','2026','2026')`,
		`INSERT INTO cues(id, set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at)
		 VALUES(1, 1, 0, 900, 'en v1 a', 'EN V1 A!', '[{"t":0,"l":["EN"]}]', '2026', '2026')`,
		`INSERT INTO cues(id, set_id, start_ms, end_ms, text, created_at, updated_at) VALUES(2, 1, 1000, 1900, 'en v1 b', '2026', '2026')`,
		`INSERT INTO cues(id, set_id, start_ms, end_ms, text, created_at, updated_at) VALUES(3, 2, 0, 900, 'zh v1 c', '2026', '2026')`,
		`INSERT INTO cues(id, set_id, start_ms, end_ms, text, created_at, updated_at) VALUES(4, 3, 0, 900, 'en v2 d', '2026', '2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cues := infsq.NewCueRepository(db)
	settingsRepo := infsq.NewSettingsRepository(db)
	app := &App{Repos: &Repos{Cues: cues, Settings: settingsRepo}}
	app.Settings = NewSettingsService(settingsRepo, nil, infsq.NewTxManager(db))
	if targetLang != "" {
		if err := settingsRepo.Put(context.Background(), 1, settings.KeyTargetLanguage, targetLang, "2026"); err != nil {
			t.Fatal(err)
		}
	}
	return NewJobRunner(app), db, cues
}

// cueRowState is one cue row's (text, lemma_text, lemma_json); NULL as "<null>".
type cueRowState struct{ text, lemma, json string }

func readCueState(t *testing.T, db *sql.DB, id int64) cueRowState {
	t.Helper()
	var s cueRowState
	if err := db.QueryRow(`SELECT text, COALESCE(lemma_text,'<null>'), COALESCE(lemma_json,'<null>') FROM cues WHERE id=?`, id).
		Scan(&s.text, &s.lemma, &s.json); err != nil {
		t.Fatalf("read cue %d: %v", id, err)
	}
	return s
}

// A cue that already has lemmas is not touched by a single byte: only cues
// with lemma_text IS NULL are filled.
func TestLemmatizeKeepsExistingLemma(t *testing.T) {
	r, db, _ := lemmitizeFixture(t, "en")
	en, zh := &taggedProcessor{tag: "en", identity: "en/t-1"}, &taggedProcessor{tag: "zh", identity: "zh/t-1"}
	registerTagged(t, en, zh)
	before := readCueState(t, db, 1)

	if err := r.runLemmatize(context.Background(), &recordingHandle{handleType: indexing.JobLemmatize}); err != nil {
		t.Fatalf("runLemmatize: %v", err)
	}
	after := readCueState(t, db, 1)
	if after != before {
		t.Fatalf("cue 1 (already has lemmas) was rewritten:\n before=%+v\n after =%+v", before, after)
	}
	// The target language's (en) two pending cues are filled; the filled shape
	// is whatever the processor produces (lowercased words).
	for _, id := range []int64{2, 4} {
		if s := readCueState(t, db, id); s.lemma == "<null>" {
			t.Errorf("cue %d still has NULL lemmas, should be filled: %+v", id, s)
		}
	}
	if got := readCueState(t, db, 2).lemma; got != "en v1 b" {
		t.Errorf("cue 2 lemma = %q, want %q", got, "en v1 b")
	}
	// A non-target language (zh) cue gets no lemma: as with rebuild-lemma, lemma
	// search only goes through the target language.
	if s := readCueState(t, db, 3); s.lemma != "<null>" {
		t.Errorf("cue 3 is zh, not the target language, lemma must stay NULL, got %q", s.lemma)
	}
	// lemma_json carries every token's lemma array.
	if got := readCueState(t, db, 2).json; got != `[{"t":0,"l":["en"]},{"t":1,"l":["v1"]},{"t":2,"l":["b"]}]` {
		t.Errorf("cue 2 lemma_json = %s", got)
	}
}

// lemmatize does not write the lemmaProcessor identity: it describes the whole
// library's lemma index, which a partial catch-up must not redefine.
func TestLemmatizeDoesNotTouchProcessorIdentity(t *testing.T) {
	r, db, _ := lemmitizeFixture(t, "en")
	en := &taggedProcessor{tag: "en", identity: "en/t-1"}
	registerTagged(t, en)
	if _, err := db.Exec(`INSERT INTO user_settings(owner_id, key, value, updated_at) VALUES(1,'lemmaProcessor','en/previous','2026')
		ON CONFLICT(owner_id, key) DO UPDATE SET value='en/previous'`); err != nil {
		t.Fatal(err)
	}
	if err := r.runLemmatize(context.Background(), &recordingHandle{handleType: indexing.JobLemmatize}); err != nil {
		t.Fatal(err)
	}
	var v string
	if err := db.QueryRow(`SELECT value FROM user_settings WHERE owner_id=1 AND key='lemmaProcessor'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != "en/previous" {
		t.Errorf("lemmaProcessor = %q, want en/previous (lemmatize must not rewrite it)", v)
	}
}

// Nothing pending: the job succeeds, progress set to 1, not a row touched.
func TestLemmatizeNoPendingSucceeds(t *testing.T) {
	r, db, _ := lemmitizeFixture(t, "en")
	en := &taggedProcessor{tag: "en", identity: "en/t-1"}
	registerTagged(t, en)
	// Fill every cue's lemmas (direct write; the triggers maintain FTS).
	if _, err := db.Exec(`UPDATE cues SET lemma_text='x', lemma_json='[]' WHERE lemma_text IS NULL`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() []cueRowState {
		rows, err := db.Query(`SELECT text, COALESCE(lemma_text,'<null>'), COALESCE(lemma_json,'<null>') FROM cues ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var out []cueRowState
		for rows.Next() {
			var s cueRowState
			if err := rows.Scan(&s.text, &s.lemma, &s.json); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	before := snapshot()
	h := &recordingHandle{handleType: indexing.JobLemmatize}
	if err := r.runLemmatize(context.Background(), h); err != nil {
		t.Fatalf("runLemmatize with nothing to do must succeed, got %v", err)
	}
	after := snapshot()
	if len(after) != len(before) {
		t.Fatal("row count changed")
	}
	for i := range before {
		if after[i] != before[i] {
			t.Fatalf("cue %d changed despite nothing pending", i+1)
		}
	}
	if h.progress != 1 {
		t.Errorf("progress = %v, want 1 (nothing to do is complete)", h.progress)
	}
	if en.calls != 0 {
		t.Errorf("processor must not be called when nothing is pending, calls = %d", en.calls)
	}
}

// Scope limited to video 1: only its cues are processed (video 2's en cue stays
// NULL).
func TestLemmatizeScopedToOneVideo(t *testing.T) {
	r, db, _ := lemmitizeFixture(t, "en")
	en, zh := &taggedProcessor{tag: "en", identity: "en/t-1"}, &taggedProcessor{tag: "zh", identity: "zh/t-1"}
	registerTagged(t, en, zh)
	h := &recordingHandle{scanQuietHandle: scanQuietHandle{scope: JobScope{VideoIDs: []int64{1}}}, handleType: indexing.JobLemmatize}
	if err := r.runLemmatize(context.Background(), h); err != nil {
		t.Fatalf("runLemmatize: %v", err)
	}
	if s := readCueState(t, db, 2); s.lemma != "en v1 b" {
		t.Errorf("cue 2 (video 1) lemma = %q, want filled", s.lemma)
	}
	if s := readCueState(t, db, 4); s.lemma != "<null>" {
		t.Errorf("cue 4 belongs to video 2, outside the scope, lemma must stay NULL, got %q", s.lemma)
	}
}

// The processor is picked by language from the registry according to the target
// language setting, the same rule as rebuild-lemma. Target en → only the en
// processor is called; target zh → the zh processor. Non-target-language cues
// never reach any processor.
func TestLemmatizePicksProcessorByLang(t *testing.T) {
	en, zh := &taggedProcessor{tag: "en", identity: "en/t-1"}, &taggedProcessor{tag: "zh", identity: "zh/t-1"}
	registerTagged(t, en, zh)

	r, db, _ := lemmitizeFixture(t, "en")
	if err := r.runLemmatize(context.Background(), &recordingHandle{handleType: indexing.JobLemmatize}); err != nil {
		t.Fatalf("runLemmatize(target en): %v", err)
	}
	if en.calls == 0 {
		t.Error("target en: en processor must be used")
	}
	if zh.calls != 0 {
		t.Errorf("target en: zh processor must not be called, calls = %d", zh.calls)
	}
	if strings.Contains(strings.Join(en.texts(), " "), "zh") {
		t.Errorf("en processor must never see zh cue tokens, saw %q", en.texts())
	}
	if s := readCueState(t, db, 2); s.lemma != "en v1 b" {
		t.Errorf("target en: cue 2 lemma = %q, want %q", s.lemma, "en v1 b")
	}
	if s := readCueState(t, db, 3); s.lemma != "<null>" {
		t.Errorf("target en: zh cue must stay NULL, got %q", s.lemma)
	}

	r2, db2, _ := lemmitizeFixture(t, "zh")
	if err := r2.runLemmatize(context.Background(), &recordingHandle{handleType: indexing.JobLemmatize}); err != nil {
		t.Fatalf("runLemmatize(target zh): %v", err)
	}
	if s := readCueState(t, db2, 3); s.lemma != "zh v1 c" {
		t.Errorf("target zh: cue 3 lemma = %q, want %q", s.lemma, "zh v1 c")
	}
	for _, id := range []int64{2, 4} {
		if s := readCueState(t, db2, id); s.lemma != "<null>" {
			t.Errorf("target zh: en cue %d must stay NULL, got %q", id, s.lemma)
		}
	}
}

// Cancellation: once ctx is cancelled the job returns ctx.Err() (the Worker marks
// it cancelled); lemmas already written stay.
func TestLemmatizeHonorsCancel(t *testing.T) {
	r, db, _ := lemmitizeFixture(t, "en")
	en := &taggedProcessor{tag: "en", identity: "en/t-1"}
	registerTagged(t, en)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := r.runLemmatize(ctx, &recordingHandle{handleType: indexing.JobLemmatize})
	if err == nil {
		t.Fatal("cancelled ctx must stop the job")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_text IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("nothing must be written after cancel, NULL count = %d, want 3", n)
	}
}

// Engine switch mid-job → the job fails with ErrLemmaEngineChanged and the
// lemmaProcessor identity is not written (same protection as rebuild-lemma).
func TestLemmatizeEngineChangeFails(t *testing.T) {
	r, db, _ := lemmitizeFixture(t, "en")
	proc := &switchableProcessor{identity: "en/spacy"}
	registerSwitchable(t, proc)
	// Switch after the first Lemmatize call: the next batch's identity check
	// fires. With only two pending cues in the fixture both fit in one batch,
	// so make the switch happen inside the batch via a goroutine on the call
	// count — the check runs before every batch, so a second batch is needed.
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(3,1,1,'local','/m/v3.mp4','v3.mp4','unchanged','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(4,1,3,'en','imported','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < lemmaBatchSize+10; i++ {
		if _, err := db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
			VALUES(4, ?, ?, 'more text here', '2026', '2026')`, i*10, i*10+9); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		for proc.calls.Load() < 10 {
			time.Sleep(time.Millisecond)
		}
		proc.setIdentity("en/fallback")
	}()
	err := r.runLemmatize(context.Background(), &recordingHandle{handleType: indexing.JobLemmatize})
	if !errors.Is(err, ErrLemmaEngineChanged) {
		t.Fatalf("err = %v, want ErrLemmaEngineChanged", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_text IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Error("the job must have stopped before processing everything")
	}
}

// Job creation entry: a scope limits to a video; no scope means whole library.
// Both create a queued lemmatize job and wake the executor. With a same-type
// job in flight the request is merged into its scope instead of being rejected
// (see jobs_lemmatize_merge_test.go).
func TestCreateLemmatizeScope(t *testing.T) {
	repo := &storeJobRepo{}
	canceller := &recordingCanceller{}
	svc := NewJobService(repo, domain.RealClock(), canceller)

	scoped, err := svc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{42}})
	if err != nil {
		t.Fatalf("CreateLemmatize(video 42): %v", err)
	}
	if scoped.Type != indexing.JobLemmatize || scoped.State != indexing.JobQueued {
		t.Errorf("scoped job = %+v", scoped)
	}
	if !strings.Contains(scoped.Scope, `"videoIds":[42]`) {
		t.Errorf("scoped job scope = %q, want videoIds [42]", scoped.Scope)
	}
	if w := canceller.wakeCalls(); w != 1 {
		t.Errorf("must wake worker once, got %d", w)
	}

	// Same type in flight: merged into it (a whole-library request widens the
	// scope to whole library), no second job, no further wake.
	merged, err := svc.CreateLemmatize(context.Background(), 1, JobScope{})
	if err != nil {
		t.Fatalf("second lemmatize while one is active must merge, got %v", err)
	}
	if merged.ID != scoped.ID || merged.Scope != "" {
		t.Errorf("merge result = id %d scope %q, want job %d with empty (full) scope", merged.ID, merged.Scope, scoped.ID)
	}
	if n := len(repo.byType(indexing.JobLemmatize)); n != 1 {
		t.Errorf("lemmatize jobs = %d, want 1 (merged into the active one)", n)
	}
	if w := canceller.wakeCalls(); w != 1 {
		t.Errorf("merging must not wake the worker again, got %d wakes", w)
	}
	// Finish the first, then create again: no scope → whole library.
	done, _ := repo.Get(context.Background(), 1, scoped.ID)
	done.State = indexing.JobSucceeded
	if err := repo.Update(context.Background(), done); err != nil {
		t.Fatal(err)
	}
	all, err := svc.CreateLemmatize(context.Background(), 1, JobScope{})
	if err != nil {
		t.Fatalf("CreateLemmatize(all): %v", err)
	}
	if all.Scope != "" {
		t.Errorf("unscoped job scope = %q, want empty", all.Scope)
	}
}

// lemmatize and rebuild-lemma are in the same mutex group: the latter clears the
// whole library and would overwrite a running lemma catch-up.
func TestLemmatizeMutexWithRebuildLemma(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.CreateLemmatize(context.Background(), 1, JobScope{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("rebuild-lemma while lemmatize active must conflict, got %v", err)
	}
	// And the other way round: a rebuild-lemma in flight makes a lemmatize
	// request conflict when no executor can take the fallback follow-up.
	done, _ := repo.Get(context.Background(), 1, 1)
	done.State = indexing.JobSucceeded
	if err := repo.Update(context.Background(), done); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateLemmatize(context.Background(), 1, JobScope{}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("lemmatize while rebuild-lemma active without an executor must conflict, got %v", err)
	}
}

// recordingHandle records the last progress; handleType decides Type().
type recordingHandle struct {
	scanQuietHandle
	progress   float64
	handleType string
}

func (h *recordingHandle) SetProgress(p float64, _ string) { h.progress = p }
func (h *recordingHandle) Type() string                    { return h.handleType }
