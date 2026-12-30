// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// This file covers "a lemmatize mutex conflict must be merged, not dropped":
//   - the reproducer: several cues land in a row while the lemma job is held
//     open; every video's cues must end up with lemmas;
//   - merging videoID into the scope in both the queued and running states
//     (de-duplicated, CAS);
//   - the scope grew while a running job finalized → a catch-up job (the runner
//     reads the scope only once);
//   - conflict with rebuild-lemma → a whole-library lemmatize registered as a
//     follow-up, created only after rebuild-lemma succeeds.

// mergeFixture is an end-to-end assembly: real SQLite + the real JobService /
// JobRunner / Worker, the job queue and the "cues just created" seeding sharing
// the same Worker (JobService wakes it for pickup and registers follow-ups on
// it).
type mergeFixture struct {
	db      *sql.DB
	jobs    *infsq.JobRepository
	cues    *infsq.CueRepository
	jobSvc  *JobService
	worker  *Worker
	nextVid int64
}

func newMergeFixture(t *testing.T) *mergeFixture {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/merge.db")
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
	f := &mergeFixture{db: db, jobs: infsq.NewJobRepository(db), cues: infsq.NewCueRepository(db), nextVid: 1}
	app := &App{Repos: &Repos{Cues: f.cues, Jobs: f.jobs, Settings: settings}}
	app.Settings = NewSettingsService(settings, nil, infsq.NewTxManager(db))
	f.worker = NewWorker(f.jobs)
	f.jobSvc = NewJobService(f.jobs, domain.RealClock(), f.worker)
	f.worker.SetRunner(NewJobRunner(app))
	f.worker.Start()
	t.Cleanup(f.worker.Stop)
	return f
}

// addCues seeds one video (no local source) with an en set and n cues without
// lemmas, the state the scan leaves behind when it creates cues synchronously
// and defers the lemmas. Returns the video id.
func (f *mergeFixture) addCues(t *testing.T, n int) int64 {
	t.Helper()
	vid := f.nextVid
	f.nextVid++
	if _, err := f.db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(?,1,NULL,'local',NULL,?,'unchanged','2026','2026')`, vid, fmt.Sprintf("video %d", vid)); err != nil {
		t.Fatal(err)
	}
	res, err := f.db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(1,?,'en','imported','2026','2026')`, vid)
	if err != nil {
		t.Fatal(err)
	}
	setID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := f.db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
			VALUES(?, ?, ?, ?, '2026', '2026')`, setID, i*1000, i*1000+900, fmt.Sprintf("video %d line %d", vid, i)); err != nil {
			t.Fatal(err)
		}
	}
	return vid
}

// requestLemmas is what a caller does right after its cues are committed:
// queue the lemma catch-up for that video.
func (f *mergeFixture) requestLemmas(t *testing.T, videoID int64) {
	t.Helper()
	if _, err := f.jobSvc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{videoID}}); err != nil {
		t.Fatalf("CreateLemmatize(video %d): %v", videoID, err)
	}
}

// gatedProcessor is a processor that really holds the window open: the first
// Lemmatize blocks until release is closed. Without this gate the lemma job
// finishes within milliseconds and "cues land while the job runs" cannot be
// reproduced.
type gatedProcessor struct {
	tag       language.Tag
	entered   chan struct{} // closed once the first Lemmatize is entered (once only)
	release   chan struct{} // closing it lets the call through
	enterOnce sync.Once
}

func (p *gatedProcessor) Tag() language.Tag         { return p.tag }
func (p *gatedProcessor) Identity() string          { return "en/gated" }
func (p *gatedProcessor) Normalize(s string) string { return s }
func (p *gatedProcessor) Tokenize(text string) []language.Token {
	return []language.Token{{Text: text, Length: len(text)}}
}
func (p *gatedProcessor) Lemmatize(tokens []language.Token) []language.Lemma {
	p.enterOnce.Do(func() { close(p.entered) })
	<-p.release
	out := make([]language.Lemma, len(tokens))
	for i, t := range tokens {
		out[i] = language.Lemma{TokenIndex: i, Lemmas: []string{t.Text}}
	}
	return out
}

func registerGated(t *testing.T) *gatedProcessor {
	t.Helper()
	p := &gatedProcessor{tag: "en", entered: make(chan struct{}), release: make(chan struct{})}
	registerTagged(t, p)
	return p
}

// awaitState polls until cond returns true or times out. The condition is an
// **observable result** (lemmas in the database / job states), not a sleep
// guessing at timing.
func awaitState(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// missingLemma counts the cues of a video that still have no lemmas.
func (f *mergeFixture) missingLemma(t *testing.T, videoID int64) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM cues c JOIN subtitle_sets s ON s.id=c.set_id
		WHERE s.video_id=? AND c.lemma_text IS NULL`, videoID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *mergeFixture) activeLemmatize() int {
	n, _ := f.jobs.CountActive(context.Background(), 1, indexing.JobLemmatize)
	return int(n)
}

func (f *mergeFixture) listJobs(t *testing.T, jobType string) []indexing.Job {
	t.Helper()
	jobs, err := f.jobs.List(context.Background(), 1, indexing.JobQuery{Type: jobType}, 1<<40, 100)
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

// Reproducer (red before the fix): three videos land in a row; while the first
// one's lemma job is still stuck on the language processor the other two arrive.
// The old implementation swallowed their ErrConflict → the cues of videos 2 and
// 3 never got lemmas.
func TestConsecutiveCuesAllGetLemma(t *testing.T) {
	f := newMergeFixture(t)
	proc := registerGated(t)

	v1 := f.addCues(t, 2)
	f.requestLemmas(t, v1)
	// Wait until the job really runs and is stuck on the processor: it is
	// running now, and the following requests all land inside the mutex window.
	select {
	case <-proc.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("lemmatize job never reached the processor")
	}
	v2 := f.addCues(t, 3)
	f.requestLemmas(t, v2)
	v3 := f.addCues(t, 1)
	f.requestLemmas(t, v3)
	close(proc.release)

	awaitState(t, "all cues lemmatized", func() bool {
		return f.activeLemmatize() == 0 &&
			f.missingLemma(t, v1) == 0 &&
			f.missingLemma(t, v2) == 0 &&
			f.missingLemma(t, v3) == 0
	})
}

// Merge in the queued state: the second video is merged into the in-flight
// job's scope (de-duplicated, no new job, no wake), through the real SQL
// conditional update. A whole-library request merged into a scoped job widens
// the scope to whole library; further merges into it write nothing.
func TestCreateLemmatizeMergesIntoQueuedJob(t *testing.T) {
	f := newMergeFixture(t)
	f.worker.Stop() // only queueing is under test: keep the executor from picking it up
	ctx := context.Background()

	first, err := f.jobSvc.CreateLemmatize(ctx, 1, JobScope{VideoIDs: []int64{10}})
	if err != nil {
		t.Fatal(err)
	}
	if first.Scope != `{"videoIds":[10]}` {
		t.Fatalf("scope = %q", first.Scope)
	}
	merged, err := f.jobSvc.CreateLemmatize(ctx, 1, JobScope{VideoIDs: []int64{11}})
	if err != nil {
		t.Fatalf("merge video 11: %v", err)
	}
	if merged.ID != first.ID {
		t.Fatalf("merged job id = %d, want the active job %d", merged.ID, first.ID)
	}
	want := `{"videoIds":[10,11]}`
	if merged.Scope != want {
		t.Errorf("scope after merge = %q, want %q", merged.Scope, want)
	}
	// De-duplication: merging 11 again leaves the scope alone.
	again, err := f.jobSvc.CreateLemmatize(ctx, 1, JobScope{VideoIDs: []int64{11}})
	if err != nil || again.Scope != want {
		t.Errorf("duplicate merge = %+v (%v), want unchanged scope %q", again, err, want)
	}
	// Whole-library merge: the scope widens to whole library (empty scope); later
	// single-video requests are already covered and write nothing.
	all, err := f.jobSvc.CreateLemmatize(ctx, 1, JobScope{})
	if err != nil || all.Scope != "" {
		t.Errorf("full merge = %+v (%v), want empty scope", all, err)
	}
	after, err := f.jobSvc.CreateLemmatize(ctx, 1, JobScope{VideoIDs: []int64{12}})
	if err != nil || after.Scope != "" {
		t.Errorf("merge into full-scope job = %+v (%v), must stay empty", after, err)
	}
	if n := len(f.listJobs(t, indexing.JobLemmatize)); n != 1 {
		t.Errorf("lemmatize jobs = %d, want 1", n)
	}
}

// staleRepo simulates "ListActive sees an in-flight job, but by the CAS it has
// finished": the first ListActive answers an in-flight snapshot of a finished
// job, later queries go to the real repository. CreateLemmatize is expected to
// re-decide and create a new job, neither erroring nor silently dropping.
type staleRepo struct {
	*infsq.JobRepository
	stale indexing.Job
	once  bool
}

func (r *staleRepo) ListActive(ctx context.Context, owner domain.OwnerID, types []string) ([]indexing.Job, error) {
	if !r.once {
		r.once = true
		return []indexing.Job{r.stale}, nil
	}
	return r.JobRepository.ListActive(ctx, owner, types)
}

func TestCreateLemmatizeFallsBackToNewJobWhenTargetFinished(t *testing.T) {
	f := newMergeFixture(t)
	f.worker.Stop()
	done, err := f.jobSvc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{10}})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.jobs.Get(context.Background(), 1, done.ID)
	d.State = indexing.JobSucceeded
	if err := f.jobs.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	// Answer ListActive with the old (running) snapshot: the instant where merge
	// and finalize interleave.
	svc := NewJobService(&staleRepo{JobRepository: f.jobs, stale: *done}, domain.RealClock(), f.worker)
	got, err := svc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{11}})
	if err != nil {
		t.Fatalf("must fall back to creating a new job, got %v", err)
	}
	if got.ID == done.ID || got.Scope != `{"videoIds":[11]}` {
		t.Errorf("fallback job = id %d scope %q, want a new job scoped to [11]", got.ID, got.Scope)
	}
}

// Merge in the running state: the runner reads the scope only once, so videos
// merged in while the job runs are not processed; at finalize the Worker sees
// the scope grew → queues a catch-up job, and the newly merged videos are
// covered by it. The reproducer (TestConsecutiveCuesAllGetLemma) covers the
// lemma result end to end; this test pins the mechanism itself: the first job's
// scope was widened and succeeded; the catch-up job carries the widened scope.
func TestRunningMergeTriggersCatchUpJob(t *testing.T) {
	f := newMergeFixture(t)
	proc := registerGated(t)
	v1 := f.addCues(t, 2)
	f.requestLemmas(t, v1)
	select {
	case <-proc.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("job never reached the processor")
	}
	v2 := f.addCues(t, 2)
	f.requestLemmas(t, v2)
	close(proc.release)

	awaitState(t, "catch-up job to finish", func() bool {
		jobs := f.listJobs(t, indexing.JobLemmatize)
		return len(jobs) == 2 && allSucceeded(jobs) && f.activeLemmatize() == 0
	})
	jobs := f.listJobs(t, indexing.JobLemmatize)
	var sc JobScope
	if err := jsonUnmarshalScope(jobs[1].Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if len(sc.VideoIDs) != 2 || !slices.Contains(sc.VideoIDs, v1) || !slices.Contains(sc.VideoIDs, v2) {
		t.Errorf("first job scope = %s, want both videos merged", jobs[1].Scope)
	}
	if jobs[0].Scope != jobs[1].Scope {
		t.Errorf("catch-up scope = %q, want the enlarged scope %q", jobs[0].Scope, jobs[1].Scope)
	}
}

// Control: scope unchanged during execution → no catch-up job (an ordinary
// lemmatize has exactly one job).
func TestNoCatchUpWhenScopeUnchanged(t *testing.T) {
	f := newMergeFixture(t)
	proc := registerGated(t)
	v1 := f.addCues(t, 2)
	f.requestLemmas(t, v1)
	<-proc.entered
	close(proc.release)
	awaitState(t, "job to finish", func() bool {
		jobs := f.listJobs(t, indexing.JobLemmatize)
		return len(jobs) == 1 && allSucceeded(jobs)
	})
	if n := len(f.listJobs(t, indexing.JobLemmatize)); n != 1 {
		t.Errorf("lemmatize jobs = %d, want exactly 1 (no catch-up expected)", n)
	}
}

// The merge lands in the window "after finalize": the conditional update
// requires the job to be in flight, and it has already succeeded → the CAS
// fails → a new job is created. Verified directly at the post-finalize moment:
// a merge must not count as successful then.
func TestMergeIntoJustFinishedJobCreatesNewOne(t *testing.T) {
	f := newMergeFixture(t)
	proc := registerGated(t)
	v1 := f.addCues(t, 2)
	f.requestLemmas(t, v1)
	<-proc.entered
	close(proc.release)
	awaitState(t, "job to finish", func() bool {
		return f.activeLemmatize() == 0
	})
	got, err := f.jobSvc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{999}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Scope != `{"videoIds":[999]}` {
		t.Errorf("scope = %q, want a fresh job scoped to [999]", got.Scope)
	}
}

func allSucceeded(jobs []indexing.Job) bool {
	for _, j := range jobs {
		if j.State != indexing.JobSucceeded {
			return false
		}
	}
	return true
}

// scriptedRunner gives a result per job type: rebuild-lemma succeeds / fails /
// blocks as the case specifies; lemmatize always succeeds (only the job
// orchestration is under test here; the lemma result is covered by the
// end-to-end cases above).
type scriptedRunner struct {
	rebuildErr    error
	rebuildBlock  chan struct{} // non-nil: rebuild-lemma blocks until closed
	rebuildCalled chan struct{} // closed once rebuild-lemma is entered (once only)
	once          sync.Once
}

func (r *scriptedRunner) Run(ctx context.Context, h JobHandle) error {
	if h.Type() != indexing.JobRebuildLemma {
		return nil
	}
	if r.rebuildCalled != nil {
		r.once.Do(func() { close(r.rebuildCalled) })
	}
	if r.rebuildBlock != nil {
		select {
		case <-r.rebuildBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.rebuildErr
}

// newRebuildFixture leaves a **queued** rebuild-lemma in the database, written
// directly to the repository rather than through JobService.Create: Create wakes
// the executor and the job would be done before the case can assert; queued is
// the required starting state of this group (in production it is queued by the
// autoNext chain too, then picked up).
func newRebuildFixture(t *testing.T, runner *scriptedRunner) *mergeFixture {
	f := newMergeFixture(t)
	f.worker.SetRunner(runner)
	rebuild := &indexing.Job{OwnerID: 1, Type: indexing.JobRebuildLemma, State: indexing.JobQueued, CreatedAt: "2026"}
	if err := f.jobs.Create(context.Background(), rebuild); err != nil {
		t.Fatal(err)
	}
	return f
}

// Conflict with rebuild-lemma: the caller does not get a lemmatize row (it would
// run concurrently with the rebuild); instead a **whole-library** fallback is
// attached to the rebuild and created only after it succeeded; several requests
// during the rebuild attach it once.
func TestRebuildLemmaConflictQueuesFullFallbackAfterItSucceeds(t *testing.T) {
	runner := &scriptedRunner{rebuildBlock: make(chan struct{}), rebuildCalled: make(chan struct{})}
	f := newRebuildFixture(t, runner)
	f.worker.Wake()
	select {
	case <-runner.rebuildCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("rebuild-lemma never started")
	}
	// Two requests while the rebuild is running: both only register the
	// fallback, returning a nil job and no error.
	for range 2 {
		got, err := f.jobSvc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{100}})
		if err != nil || got != nil {
			t.Fatalf("CreateLemmatize during rebuild = %+v, %v; want nil job, nil err", got, err)
		}
	}
	if n := len(f.listJobs(t, indexing.JobLemmatize)); n != 0 {
		t.Fatalf("no lemmatize row may exist while rebuild-lemma is in flight, got %d", n)
	}
	close(runner.rebuildBlock)

	awaitState(t, "fallback lemmatize to be queued and finish", func() bool {
		jobs := f.listJobs(t, indexing.JobLemmatize)
		return len(jobs) == 1 && allSucceeded(jobs)
	})
	jobs := f.listJobs(t, indexing.JobLemmatize)
	if jobs[0].Scope != `{"videoIds":[100]}` {
		t.Errorf("fallback scope = %q, want the requested scope", jobs[0].Scope)
	}
}

// A request while rebuild-lemma is queued (not yet picked up): the fallback is
// registered all the same and delivered once the rebuild is picked up.
func TestRebuildLemmaQueuedConflictStillRegistersFallback(t *testing.T) {
	runner := &scriptedRunner{rebuildCalled: make(chan struct{})}
	f := newRebuildFixture(t, runner)
	// Precondition: rebuild-lemma must still be queued (the executor was never
	// woken); otherwise the case does not test what it means to test.
	if active, _ := f.jobs.ListActive(context.Background(), 1, lemmaGroup); len(active) != 1 || active[0].State != indexing.JobQueued {
		t.Fatalf("precondition: rebuild-lemma must be queued, got %+v", active)
	}
	if got, err := f.jobSvc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{100}}); err != nil || got != nil {
		t.Fatalf("CreateLemmatize = %+v, %v; want nil job, nil err", got, err)
	}
	f.worker.Wake()
	awaitState(t, "fallback lemmatize", func() bool {
		jobs := f.listJobs(t, indexing.JobLemmatize)
		return len(jobs) == 1 && allSucceeded(jobs)
	})
}

// Rebuild failed → the fallback is dropped: the rebuild did not complete, the
// library's lemmas are incomplete anyway, and the user re-triggers the rebuild
// to settle it.
func TestRebuildLemmaFailureDropsFallback(t *testing.T) {
	runner := &scriptedRunner{rebuildErr: errors.New("language service down")}
	f := newRebuildFixture(t, runner)
	if _, err := f.jobSvc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{100}}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.listJobs(t, indexing.JobLemmatize)); n != 0 {
		t.Fatalf("no lemmatize row while rebuild-lemma is queued, got %d", n)
	}
	f.worker.Wake()
	awaitState(t, "rebuild-lemma to fail", func() bool {
		jobs := f.listJobs(t, indexing.JobRebuildLemma)
		return len(jobs) == 1 && jobs[0].State == indexing.JobFailed
	})
	if n := len(f.listJobs(t, indexing.JobLemmatize)); n != 0 {
		t.Errorf("fallback must be dropped when rebuild-lemma fails, got %d lemmatize job(s)", n)
	}
}

// No executor to register on (pure-query wiring): falls back to ErrConflict
// instead of pretending it registered.
func TestRebuildLemmaConflictWithoutWorkerIsConflict(t *testing.T) {
	f := newMergeFixture(t)
	f.worker.Stop()
	svc := NewJobService(f.jobs, domain.RealClock(), nil)
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{100}}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict when no executor can take the follow-up", err)
	}
}

// windowRepo holds the Worker's **terminal-state write**: the first Update that
// marks the lemmatize job succeeded blocks until release is closed. It
// reproduces the narrowest window — the merge happens between "reading the
// scope before finalize" and "writing the terminal state".
type windowRepo struct {
	*storeJobRepo
	finalizing chan struct{} // closed once the terminal Update is entered
	release    chan struct{} // closing it lets the write through
	once       sync.Once
}

func (r *windowRepo) Update(ctx context.Context, j *indexing.Job) error {
	if j.Type == indexing.JobLemmatize && j.State == indexing.JobSucceeded {
		r.once.Do(func() { close(r.finalizing) })
		<-r.release
	}
	return r.storeJobRepo.Update(ctx, j)
}

// The merge lands "after the pre-finalize scope read, before the terminal-state
// write": the job is still running, so the merge's conditional update succeeds;
// a catch-up logic reading before the write would miss this merge and video 2
// would be lost. A catch-up job must be produced after finalize.
func TestCatchUpSeesMergeLandingInsideFinalizeWindow(t *testing.T) {
	repo := &windowRepo{storeJobRepo: &storeJobRepo{}, finalizing: make(chan struct{}), release: make(chan struct{})}
	block := make(chan struct{})
	runner := &countingRunner{block: block}
	w := NewWorker(repo)
	w.SetRunner(runner)

	j := &indexing.Job{OwnerID: 1, Type: indexing.JobLemmatize, Scope: `{"videoIds":[1]}`, State: indexing.JobQueued, CreatedAt: "t"}
	if err := repo.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	svc := NewJobService(repo, domain.RealClock(), w)

	go w.execute(*j)
	awaitState(t, "job to start running", func() bool { return runner.count() == 1 })
	// Let the runner through → the pre-finalize Get has passed → the terminal
	// Update is stuck in windowRepo.
	close(block)
	select {
	case <-repo.finalizing:
	case <-time.After(5 * time.Second):
		t.Fatal("finalize never reached the window")
	}
	// The job is still running at this moment: the merge succeeds.
	merged, err := svc.CreateLemmatize(context.Background(), 1, JobScope{VideoIDs: []int64{2}})
	if err != nil || merged.ID != j.ID || merged.Scope != `{"videoIds":[1,2]}` {
		t.Fatalf("merge inside the window = %+v, %v; want job %d with scope [1,2]", merged, err, j.ID)
	}
	close(repo.release)
	awaitState(t, "catch-up job", func() bool {
		return len(repo.byType(indexing.JobLemmatize)) == 2
	})
	kids := repo.byType(indexing.JobLemmatize)
	if kids[0].ID == j.ID {
		kids = kids[1:]
	}
	if kids[0].Scope != `{"videoIds":[1,2]}` || kids[0].State != indexing.JobQueued {
		t.Errorf("catch-up = %+v, want queued job with the enlarged scope", kids[0])
	}
}

// An unreadable scope on a finished lemmatize job must not crash the Worker:
// the catch-up is skipped with a log and the job still finalizes.
func TestCatchUpSkipsUnreadableScope(t *testing.T) {
	repo := &storeJobRepo{}
	j := &indexing.Job{OwnerID: 1, Type: indexing.JobLemmatize, Scope: `{"videoIds":[1]}`, State: indexing.JobQueued, CreatedAt: "t"}
	if err := repo.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	// While the job runs (the runner is inside Run, after the claim) the stored
	// scope is replaced with garbage; the handle keeps the original snapshot, so
	// catchUpScope sees "changed" and has to parse it.
	entered := make(chan struct{})
	scorched := make(chan struct{})
	runner := &scopeScorcher{repo: repo, jobID: j.ID, entered: entered, done: scorched}
	w := NewWorker(repo)
	w.SetRunner(runner)
	w.execute(*j)
	got := repo.get(j.ID)
	if got.State != indexing.JobSucceeded {
		t.Errorf("the job must still finalize, got %s", got.State)
	}
	if n := len(repo.byType(indexing.JobLemmatize)); n != 1 {
		t.Errorf("no catch-up must be queued for an unreadable scope, got %d lemmatize jobs", n)
	}
}

// scopeScorcher is a runner that, once entered, overwrites the running job's
// stored scope with an unreadable value and returns nil (success).
type scopeScorcher struct {
	repo    *storeJobRepo
	jobID   int64
	entered chan struct{}
	done    chan struct{}
}

func (r *scopeScorcher) Run(ctx context.Context, h JobHandle) error {
	close(r.entered)
	r.repo.mu.Lock()
	for i := range r.repo.jobs {
		if r.repo.jobs[i].ID == r.jobID {
			r.repo.jobs[i].Scope = "{not json"
		}
	}
	r.repo.mu.Unlock()
	close(r.done)
	return nil
}
