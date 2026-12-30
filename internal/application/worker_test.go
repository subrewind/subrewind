// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// Worker.execute's state advancement: pickup → execute → finalize, all through
// the Job's Mark* methods. The scheduler's memJobRepo.Update is a no-op, so a
// real in-memory repository that stores values is needed here.

// storeJobRepo is an in-memory job repository whose Update overwrites by ID.
// onCreate, when non-nil, is called after every Create (the follow-up tests use
// it to look up the parent job's state at that very moment).
type storeJobRepo struct {
	memJobRepo
	onCreate func()
}

func (r *storeJobRepo) Create(ctx domain.Context, j *indexing.Job) error {
	if err := r.memJobRepo.Create(ctx, j); err != nil {
		return err
	}
	if r.onCreate != nil {
		r.onCreate()
	}
	return nil
}

func (r *storeJobRepo) Update(ctx domain.Context, j *indexing.Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.jobs {
		if r.jobs[i].ID == j.ID {
			// Same rule as the sqlite implementation: Update does not write
			// scope (scope only changes via UpdateScopeIfUnchanged), a whole-row
			// overwrite would wipe the scope merged in during execution. Nor is
			// the caller's snapshot written back — SQL does not touch memory.
			next := *j
			next.Scope = r.jobs[i].Scope
			r.jobs[i] = next
			return nil
		}
	}
	return domain.ErrNotFound
}

// failingUpdateJobRepo's Update always fails: simulates a terminal-state write
// failure (the database still says running).
type failingUpdateJobRepo struct {
	*storeJobRepo
}

func (r *failingUpdateJobRepo) Update(ctx domain.Context, j *indexing.Job) error {
	return errors.New("disk full")
}

// byType lists the jobs of a type (for assertions).
func (r *storeJobRepo) byType(jobType string) []indexing.Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []indexing.Job
	for _, j := range r.jobs {
		if j.Type == jobType {
			out = append(out, j)
		}
	}
	return out
}

func (r *storeJobRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs)
}

// get fetches one job (for assertions).
func (r *storeJobRepo) get(id int64) indexing.Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.jobs {
		if j.ID == id {
			return j
		}
	}
	return indexing.Job{}
}

// barrierRepo puts a gate in front of ClaimQueued: it reproduces the race "two
// pickup paths see the same queued job at once" **deterministically**. Two
// concurrent picks each List their snapshot and both reach ClaimQueued; the
// barrier aligns them there until the expected number arrived, then lets them
// compete together. No sleep / ticker timing: however the runtime schedules,
// both executes necessarily enter the CAS.
type barrierRepo struct {
	storeJobRepo
	// when claimArrived is non-nil, every ClaimQueued first blocks here until
	// claimArrived reaches want, then all are let through.
	claimArrived *sync.WaitGroup
	claimGate    chan struct{}
}

func (r *barrierRepo) ClaimQueued(ctx domain.Context, j *indexing.Job) (bool, error) {
	if r.claimArrived != nil {
		r.claimArrived.Done()
		<-r.claimGate // wait for every competitor to arrive
	}
	return r.storeJobRepo.ClaimQueued(ctx, j)
}

// countingRunner records how many times Run was called and the job IDs it saw
// (concurrency-safe).
type countingRunner struct {
	mu    sync.Mutex
	calls []int64
	block chan struct{} // non-nil: Run blocks until this closes (keeps the job running)
}

func (r *countingRunner) Run(ctx context.Context, h JobHandle) error {
	r.mu.Lock()
	r.calls = append(r.calls, h.ID())
	r.mu.Unlock()
	if r.block != nil {
		select {
		case <-r.block:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

func (r *countingRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *countingRunner) ids() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64{}, r.calls...)
}

// listOnlyDirs is a directory repository serving a fixed list. The scan path
// reads the list once and then stamps scan_started_at / scan_completed_at on
// each directory through Get / Update, so those two work on an in-memory copy
// (a test can read the stamps back through get). The other methods stay as
// embedded nil interfaces and panic if called — that is a misconfigured
// fixture and should surface at once.
type listOnlyDirs struct {
	library.MediaDirectoryRepository
	list func(ctx context.Context, owner domain.OwnerID) ([]library.MediaDirectory, error)

	mu   sync.Mutex
	dirs []library.MediaDirectory
}

func (d *listOnlyDirs) List(ctx context.Context, owner domain.OwnerID) ([]library.MediaDirectory, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	got, err := d.list(ctx, owner)
	if err != nil {
		return nil, err
	}
	d.dirs = got
	return append([]library.MediaDirectory(nil), got...), nil
}

func (d *listOnlyDirs) Get(ctx context.Context, owner domain.OwnerID, id int64) (*library.MediaDirectory, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.dirs {
		if d.dirs[i].ID == id {
			return &d.dirs[i], nil
		}
	}
	return nil, domain.ErrNotFound
}

func (d *listOnlyDirs) Update(ctx context.Context, dir *library.MediaDirectory) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.dirs {
		if d.dirs[i].ID == dir.ID {
			d.dirs[i] = *dir
			return nil
		}
	}
	return domain.ErrNotFound
}

// get returns a copy of the stored directory (nil when absent).
func (d *listOnlyDirs) get(id int64) *library.MediaDirectory {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.dirs {
		if d.dirs[i].ID == id {
			c := d.dirs[i]
			return &c
		}
	}
	return nil
}

// passthroughTx is a TxManager that opens no transaction: the in-memory
// repositories have none to open, so fn runs directly. Production wiring must
// use the real implementation (sqlite.TxManager) — this serves only test
// fixtures without a database.
type passthroughTx struct{}

func (passthroughTx) WithTx(ctx domain.Context, fn func(domain.Context) error) error {
	return fn(ctx)
}

// scanWorker assembles a Worker running the real JobRunner: the job is a scan,
// dependencies cut to the minimum (an injectable directory repository, an
// in-memory settings implementation, and a job repository shared with the
// Worker). scan.autoNext defaults to on: a successful scan queues a reindex job,
// so Jobs must be wired too.
func scanWorker(repo *storeJobRepo, settings *memSettingsRepo, dirs *listOnlyDirs) *Worker {
	app := &App{Repos: &Repos{Dirs: dirs},
		Settings: NewSettingsService(settings, nil, passthroughTx{}),
		Jobs:     NewJobService(repo, domain.RealClock(), nil),
	}
	w := NewWorker(repo)
	w.SetRunner(NewJobRunner(app))
	return w
}

func seedQueuedScan(t *testing.T, repo *storeJobRepo) indexing.Job {
	t.Helper()
	j := &indexing.Job{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobQueued, CreatedAt: "t0"}
	if err := repo.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return *j
}

func TestWorkerExecuteSucceeds(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)

	scanWorker(repo, newMemSettingsRepo(), &listOnlyDirs{list: func(context.Context, domain.OwnerID) ([]library.MediaDirectory, error) {
		return nil, nil
	}}).execute(j)

	got := repo.get(j.ID)
	if got.State != indexing.JobSucceeded {
		t.Errorf("state = %s, want succeeded", got.State)
	}
	if got.Progress == nil || *got.Progress != 1 {
		t.Errorf("a successful job must have progress 1, got %v", got.Progress)
	}
	if got.StartedAt == "" || got.FinishedAt == "" {
		t.Errorf("start and end times must be recorded: started=%q finished=%q", got.StartedAt, got.FinishedAt)
	}
}

func TestWorkerExecuteFailsWithReason(t *testing.T) {
	repo := &storeJobRepo{}
	boom := errors.New("directory listing failed")
	j := seedQueuedScan(t, repo)

	scanWorker(repo, newMemSettingsRepo(), &listOnlyDirs{list: func(context.Context, domain.OwnerID) ([]library.MediaDirectory, error) {
		return nil, boom
	}}).execute(j)

	got := repo.get(j.ID)
	if got.State != indexing.JobFailed || got.Error != boom.Error() {
		t.Errorf("state=%s error=%q, want failed + reason %q", got.State, got.Error, boom.Error())
	}
	if got.FinishedAt == "" {
		t.Error("a failed job must record its end time")
	}
}

func TestWorkerExecuteCancelledByContext(t *testing.T) {
	// Cancelled during execution (the runner returns a ctx error) → finalized
	// as cancelled, not failed, and no reason is written.
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)

	scanWorker(repo, newMemSettingsRepo(), &listOnlyDirs{list: func(context.Context, domain.OwnerID) ([]library.MediaDirectory, error) {
		return nil, context.Canceled
	}}).execute(j)

	got := repo.get(j.ID)
	if got.State != indexing.JobCancelled {
		t.Errorf("state = %s, want cancelled", got.State)
	}
	if got.Error != "" {
		t.Errorf("a cancellation is not an error and writes no reason, got %q", got.Error)
	}
}

func TestWorkerExecuteSkipsJobNotQueued(t *testing.T) {
	// The snapshot's state is not queued (already cancelled / marked
	// interrupted by startup recovery): not executed, fields untouched (a
	// terminal state must not be pulled back to running).
	for _, state := range []indexing.JobState{indexing.JobCancelled, indexing.JobInterrupted, indexing.JobSucceeded} {
		repo := &storeJobRepo{}
		j := seedQueuedScan(t, repo)
		j.State = state // the snapshot pick got already carries this state
		ran := false

		scanWorker(repo, newMemSettingsRepo(), &listOnlyDirs{list: func(context.Context, domain.OwnerID) ([]library.MediaDirectory, error) {
			ran = true
			return nil, nil
		}}).execute(j)

		if ran {
			t.Errorf("%s: a non-queued job must not execute", state)
		}
		if got := repo.get(j.ID); got.State != indexing.JobQueued {
			t.Errorf("%s: the stored state must not change, got %s", state, got.State)
		}
	}
}

func TestWorkerExecuteDoesNotOverwriteInterrupted(t *testing.T) {
	// stateBefore semantics: during execution the database is marked
	// interrupted by startup recovery → the finalize's running → succeeded
	// check fails and the overwrite is refused. Otherwise interrupted would be
	// pulled back to a terminal state, contradicting the state machine.
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	settings := newMemSettingsRepo()
	var probeErr error
	// runScan calls Settings.LoadMap (reads settings + autoNext at the end):
	// borrow the first call to change the database "during execution".
	fired := false
	settings.onLoad = func() {
		if fired {
			return
		}
		fired = true
		cur := repo.get(j.ID)
		if cur.State != indexing.JobRunning {
			probeErr = errors.New("during execution the database must say running, got " + string(cur.State))
			return
		}
		cur.State = indexing.JobInterrupted
		probeErr = repo.Update(context.Background(), &cur)
	}

	scanWorker(repo, settings, &listOnlyDirs{list: func(context.Context, domain.OwnerID) ([]library.MediaDirectory, error) {
		return nil, nil
	}}).execute(j)

	if probeErr != nil {
		t.Fatal(probeErr)
	}
	got := repo.get(j.ID)
	if got.State != indexing.JobInterrupted {
		t.Errorf("a stale finalize result must not overwrite the stored interrupted, got %s", got.State)
	}
	if got.FinishedAt != "" {
		t.Errorf("a refused finalize must not write finished_at, got %q", got.FinishedAt)
	}
}

// Pickup race regression: the same job must be executed exactly once.
// racePick runs two picks concurrently (simulating the ticker and Wake picking
// at once) and aligns them with a barrier before ClaimQueued: both picks have
// already "seen queued in List" and entered the CAS before being let through.
//
// The race is thereby reproduced **deterministically**, without sleep / ticker
// timing: however the runtime schedules, both executes necessarily reach the
// CAS. In the old implementation without CAS (MarkRunning + Update in two
// steps) this path reliably executes the same job twice.
//
// Returns the repository, the counting runner and the job ID for assertions.
func racePick(t *testing.T, runner jobRunner) (*barrierRepo, *countingRunner, int64) {
	t.Helper()
	repo := &barrierRepo{claimGate: make(chan struct{})}
	j := seedQueuedScan(t, &repo.storeJobRepo)

	w := NewWorker(repo)
	w.SetRunner(runner)

	var arrived sync.WaitGroup
	arrived.Add(2)
	repo.claimArrived = &arrived

	var pickers sync.WaitGroup
	pickers.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer pickers.Done()
			w.pick()
		}()
	}
	// Wait until both picks reached ClaimQueued, then let them compete.
	arrived.Wait()
	close(repo.claimGate)
	pickers.Wait()

	return repo, runner.(*countingRunner), j.ID
}

// The same job is executed once: the CAS lets exactly one pickup path win, the
// other backs off.
func TestWorkerConcurrentPickExecutesOnce(t *testing.T) {
	runner := &countingRunner{}
	_, cr, jobID := racePick(t, runner)

	if n := cr.count(); n != 1 {
		t.Fatalf("same job executed %d times, want exactly 1 (ids=%v)", n, cr.ids())
	}
	if ids := cr.ids(); ids[0] != jobID {
		t.Fatalf("executed job %d, want %d", ids[0], jobID)
	}
}

// The winner goes through finalize normally: the runner returns ctx.Err(),
// which is nil with an uncancelled ctx, so the terminal state is succeeded
// (not cancelled) with started/finished recorded. The terminal state is
// asserted separately to avoid a misreading.
func TestWorkerConcurrentPickFinalizesOnce(t *testing.T) {
	runner := &countingRunner{}
	repo, cr, jobID := racePick(t, runner)
	if n := cr.count(); n != 1 {
		t.Fatalf("precondition: exactly one execution, got %d", n)
	}
	got := repo.get(jobID)
	if got.State != indexing.JobSucceeded {
		t.Fatalf("final state = %s, want succeeded (runner returned nil)", got.State)
	}
	if got.StartedAt == "" || got.FinishedAt == "" {
		t.Errorf("claimed job must record started/finished: started=%q finished=%q", got.StartedAt, got.FinishedAt)
	}
}

// When ClaimQueued fails (the CAS is lost) execute must back off: no runner,
// no write.
// This is the CAS's "back off" branch, the other face of "exactly one wins"
// above.
func TestWorkerExecuteAbandonsWhenClaimLost(t *testing.T) {
	// First make the job running in the database (simulating another pickup
	// path having won).
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	running := repo.get(j.ID)
	running.State = indexing.JobRunning
	if err := repo.Update(context.Background(), &running); err != nil {
		t.Fatal(err)
	}

	runner := &countingRunner{}
	w := NewWorker(repo)
	w.SetRunner(runner)

	// The snapshot pick got is still queued (stale snapshot), MarkRunning's
	// check passes, but the CAS must fail.
	snapshot := j
	w.execute(snapshot)

	if n := runner.count(); n != 0 {
		t.Fatalf("job must not run when claim is lost, ran %d times", n)
	}
	got := repo.get(j.ID)
	if got.State != indexing.JobRunning {
		t.Fatalf("loser must not touch the row, state = %s", got.State)
	}
	if got.StartedAt != running.StartedAt {
		t.Errorf("loser must not overwrite started_at: got %q, want %q", got.StartedAt, running.StartedAt)
	}
}

// followUpRunner registers some follow-ups and returns the given err
// (simulating a runner like a stage that chains the next one).
type followUpRunner struct {
	err  error
	ins  []JobCreateInput
	seen []JobHandle
}

func (r *followUpRunner) Run(ctx context.Context, h JobHandle) error {
	r.seen = append(r.seen, h)
	for _, in := range r.ins {
		h.QueueFollowUp(in)
	}
	return r.err
}

// Follow-ups after finalize: job succeeded → the follow-up is created only
// after the terminal state is persisted (while this job is still running a
// same-mutex-group job cannot be created — exactly why building it inside the
// runner failed in the old implementation).
func TestWorkerDeliversFollowUpsAfterSuccess(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	reindex := JobCreateInput{Type: indexing.JobReindex, Scope: JobScope{DirectoryIDs: []int64{7}}}
	runner := &followUpRunner{ins: []JobCreateInput{reindex}}

	// A repository that can observe "what state is the parent in when the
	// follow-up is created": look the parent up in Create.
	var stateAtCreate indexing.JobState
	repo.onCreate = func() { stateAtCreate = repo.get(j.ID).State }

	w := NewWorker(repo)
	w.SetRunner(runner)
	w.execute(j)

	if stateAtCreate != indexing.JobSucceeded {
		t.Fatalf("follow-up must be created only after the parent is finalized, parent state at create = %s", stateAtCreate)
	}
	if got := repo.get(j.ID); got.State != indexing.JobSucceeded {
		t.Fatalf("parent state = %s, want succeeded", got.State)
	}
	kids := repo.byType(indexing.JobReindex)
	if len(kids) != 1 {
		t.Fatalf("one follow-up job expected, got %d", len(kids))
	}
	kid := kids[0]
	if kid.State != indexing.JobQueued || kid.OwnerID != 1 || kid.CreatedAt == "" || kid.StartedAt != "" {
		t.Errorf("follow-up must be a fresh queued job, got %+v", kid)
	}
	var sc JobScope
	if err := jsonUnmarshalScope(kid.Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if len(sc.DirectoryIDs) != 1 || sc.DirectoryIDs[0] != 7 {
		t.Errorf("follow-up scope = %+v, want directoryIds [7]", sc)
	}
	// The follow-up is not executed synchronously by execute: it waits for the
	// next pickup (the Worker is not Started here, no poller).
	if n := len(runner.seen); n != 1 {
		t.Errorf("execute must run the runner exactly once (follow-up is picked up later), ran %d", n)
	}
}

// A failed / cancelled job delivers no follow-up: this job did not succeed, so
// follow-on actions make no sense.
func TestWorkerDropsFollowUpsUnlessSucceeded(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want indexing.JobState
	}{
		{"failed", errors.New("parse failed"), indexing.JobFailed},
		{"cancelled", context.Canceled, indexing.JobCancelled},
	}
	for _, c := range cases {
		repo := &storeJobRepo{}
		j := seedQueuedScan(t, repo)
		runner := &followUpRunner{err: c.err, ins: []JobCreateInput{{Type: indexing.JobReindex}}}
		w := NewWorker(repo)
		w.SetRunner(runner)
		w.execute(j)

		if got := repo.get(j.ID); got.State != c.want {
			t.Errorf("%s: parent state = %s, want %s", c.name, got.State, c.want)
		}
		if kids := repo.byType(indexing.JobReindex); len(kids) != 0 {
			t.Errorf("%s: follow-up must be dropped, got %+v", c.name, kids)
		}
	}
}

// A failed terminal-state write → no follow-up delivery: the database still
// says running, and creating a same-mutex-group job now would fake "two
// running".
func TestWorkerDropsFollowUpsWhenFinalizeFails(t *testing.T) {
	repo := &failingUpdateJobRepo{storeJobRepo: &storeJobRepo{}}
	j := seedQueuedScan(t, repo.storeJobRepo)
	runner := &followUpRunner{ins: []JobCreateInput{{Type: indexing.JobReindex}}}
	w := NewWorker(repo)
	w.SetRunner(runner)
	w.execute(j)

	if kids := repo.byType(indexing.JobReindex); len(kids) != 0 {
		t.Errorf("follow-up must not be created when the final state could not be persisted, got %+v", kids)
	}
}

// A job with no registered follow-ups is unaffected (a plain successful job
// creates nothing).
func TestWorkerNoFollowUps(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	w := NewWorker(repo)
	w.SetRunner(&followUpRunner{})
	w.execute(j)
	if got := repo.get(j.ID); got.State != indexing.JobSucceeded {
		t.Fatalf("state = %s, want succeeded", got.State)
	}
	if n := repo.count(); n != 1 {
		t.Errorf("no extra jobs expected, got %d", n)
	}
}

// Worker lifecycle.
// Stop is idempotent: repeated calls do not panic (the old implementation
// panicked on the second close(stopCh)).
func TestWorkerStopIsIdempotent(t *testing.T) {
	repo := &storeJobRepo{}
	w := NewWorker(repo)
	w.SetRunner(&countingRunner{})
	w.Start()
	w.Stop()
	w.Stop() // must be safe
}

// Stop before Start does not panic (the old implementation panicked on
// close(nil)).
func TestWorkerStopWithoutStart(t *testing.T) {
	w := NewWorker(&storeJobRepo{})
	w.Stop() // must be safe and not block
}

// Wake after Stop has no effect: no leaked goroutine, no database write after
// Stop returned (the old implementation did wg.Add after Stop and started a
// stray pickup goroutine).
func TestWorkerWakeAfterStopIsNoop(t *testing.T) {
	repo := &storeJobRepo{}
	seedQueuedScan(t, repo) // a queued job: if Wake really picked it up, it would run

	runner := &countingRunner{}
	w := NewWorker(repo)
	w.SetRunner(runner)
	w.Start()
	w.Stop()
	w.Wake()
	w.Wake()

	// Give a stray goroutine a chance to be scheduled; a correct implementation
	// has no such goroutine at all.
	time.Sleep(50 * time.Millisecond)
	if n := runner.count(); n != 0 {
		t.Fatalf("Wake after Stop must not pick jobs, ran %d times", n)
	}
	if got := repo.get(1); got.State != indexing.JobQueued {
		t.Fatalf("job must stay queued after Stop, got %s", got.State)
	}
}

// Wake before Start is likewise a no-op.
func TestWorkerWakeWithoutStartIsNoop(t *testing.T) {
	repo := &storeJobRepo{}
	seedQueuedScan(t, repo)
	runner := &countingRunner{}
	w := NewWorker(repo)
	w.SetRunner(runner)
	w.Wake()
	time.Sleep(20 * time.Millisecond)
	if n := runner.count(); n != 0 {
		t.Fatalf("Wake before Start must not pick jobs, ran %d times", n)
	}
}

// Stop interrupts the running job instead of waiting for it to end: with the
// job blocked, Stop still returns within a bounded time and the job is marked
// cancelled.
func TestWorkerStopCancelsRunningJob(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)

	runner := &countingRunner{block: make(chan struct{})}
	w := NewWorker(repo)
	w.SetRunner(runner)
	w.Start()
	w.Wake() // picks up and starts executing; Run blocks on block

	// Wait until the job is really running (the runner has been called).
	deadline := time.Now().Add(2 * time.Second)
	for runner.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if runner.count() == 0 {
		t.Fatal("precondition: job did not start")
	}

	done := make(chan struct{})
	go func() {
		w.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop blocked on a running job: it must cancel the job context first")
	}

	got := repo.get(j.ID)
	if got.State != indexing.JobCancelled {
		t.Fatalf("stopped job state = %s, want cancelled", got.State)
	}
}

// Start is idempotent: repeated calls do not start a second poll goroutine.
func TestWorkerStartIsIdempotent(t *testing.T) {
	w := NewWorker(&storeJobRepo{})
	w.SetRunner(&countingRunner{})
	w.Start()
	w.Start() // must not start a second loop
	w.Stop()
}

// Cancellation path regression: JobService.RequestCancel.
// recordingCanceller records JobService's calls to the executor port.
type recordingCanceller struct {
	mu             sync.Mutex
	wakes          int
	cancels        []int64
	acceptFollowUp bool
}

func (c *recordingCanceller) Wake() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wakes++
}

func (c *recordingCanceller) RequestCancel(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancels = append(c.cancels, id)
}

// QueueFollowUp records the registration but never delivers (this fake executor
// does not finalize jobs); accepted or not is decided by acceptFollowUp.
func (c *recordingCanceller) QueueFollowUp(_ domain.OwnerID, _ int64, _ JobCreateInput) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.acceptFollowUp
}

func (c *recordingCanceller) cancelCalls() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64{}, c.cancels...)
}

func (c *recordingCanceller) wakeCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wakes
}

// Cancelling a running job: no error, the view is still running, and the
// executor was told to interrupt. The old implementation returned (j,
// cancelRequested(...)) — value and error both non-nil — so the handler went to
// writeError and landed on 500, and Worker.RequestCancel was never called.
func TestRequestCancelRunningNotifiesWorker(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	running := repo.get(j.ID)
	running.State = indexing.JobRunning
	if err := repo.Update(context.Background(), &running); err != nil {
		t.Fatal(err)
	}

	canceller := &recordingCanceller{}
	svc := NewJobService(repo, domain.RealClock(), canceller)

	got, err := svc.RequestCancel(context.Background(), 1, j.ID)
	if err != nil {
		t.Fatalf("cancelling a running job must not return an error (was mapped to 500), got %v", err)
	}
	if got == nil || got.ID != j.ID {
		t.Fatalf("must return the job view, got %+v", got)
	}
	if got.State != indexing.JobRunning {
		t.Errorf("view state = %s, want running (the persisted transition is done by the Worker's finalize)", got.State)
	}
	cancels := canceller.cancelCalls()
	if len(cancels) != 1 || cancels[0] != j.ID {
		t.Fatalf("worker must be told to cancel job %d, got %v", j.ID, cancels)
	}
	// The database still says running at this point: the cancellation is
	// persisted by the executor at finalize.
	if cur := repo.get(j.ID); cur.State != indexing.JobRunning {
		t.Errorf("state must stay running until the worker finalizes, got %s", cur.State)
	}
}

// Cancelling a queued job: goes straight to cancelled without disturbing the
// executor (nothing is running, nothing to interrupt).
func TestRequestCancelQueuedFinalizesImmediately(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)

	canceller := &recordingCanceller{}
	svc := NewJobService(repo, domain.RealClock(), canceller)

	got, err := svc.RequestCancel(context.Background(), 1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != indexing.JobCancelled {
		t.Errorf("view state = %s, want cancelled", got.State)
	}
	if got.FinishedAt == "" {
		t.Error("cancelled job must record finished_at")
	}
	cur := repo.get(j.ID)
	if cur.State != indexing.JobCancelled || cur.FinishedAt == "" {
		t.Errorf("queued cancel must be persisted: state=%s finished=%q", cur.State, cur.FinishedAt)
	}
	if cancels := canceller.cancelCalls(); len(cancels) != 0 {
		t.Errorf("queued cancel must not touch the worker, got %v", cancels)
	}
}

// Cancelling a terminal job: ErrConflict (the interface layer maps it to 409).
func TestRequestCancelTerminalIsConflict(t *testing.T) {
	for _, state := range []indexing.JobState{indexing.JobSucceeded, indexing.JobFailed, indexing.JobCancelled, indexing.JobInterrupted} {
		repo := &storeJobRepo{}
		j := seedQueuedScan(t, repo)
		cur := repo.get(j.ID)
		cur.State = state
		if err := repo.Update(context.Background(), &cur); err != nil {
			t.Fatal(err)
		}
		canceller := &recordingCanceller{}
		svc := NewJobService(repo, domain.RealClock(), canceller)

		got, err := svc.RequestCancel(context.Background(), 1, j.ID)
		if !errors.Is(err, domain.ErrConflict) {
			t.Errorf("%s: want ErrConflict, got %v", state, err)
		}
		if got != nil {
			t.Errorf("%s: must not return a job view on conflict, got %+v", state, got)
		}
		if cancels := canceller.cancelCalls(); len(cancels) != 0 {
			t.Errorf("%s: terminal job must not reach the worker, got %v", state, cancels)
		}
		if cur := repo.get(j.ID); cur.State != state {
			t.Errorf("%s: terminal state must be untouched, got %s", state, cur.State)
		}
	}
}

// A missing job: ErrNotFound (404).
func TestRequestCancelMissingIsNotFound(t *testing.T) {
	svc := NewJobService(&storeJobRepo{}, domain.RealClock(), &recordingCanceller{})
	_, err := svc.RequestCancel(context.Background(), 1, 999)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// Job creation wakes the executor (the interface layer no longer calls
// Worker.Wake itself).
func TestCreateWakesWorker(t *testing.T) {
	repo := &storeJobRepo{}
	canceller := &recordingCanceller{}
	svc := NewJobService(repo, domain.RealClock(), canceller)

	j, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan})
	if err != nil {
		t.Fatal(err)
	}
	if j == nil || j.ID == 0 || j.State != indexing.JobQueued {
		t.Fatalf("created job = %+v, want queued with id", j)
	}
	if n := canceller.wakeCalls(); n != 1 {
		t.Errorf("Create must wake the worker exactly once, got %d", n)
	}

	if _, err := svc.CreateImplicitRemove(context.Background(), 1, 42); err != nil {
		t.Fatal(err)
	}
	if n := canceller.wakeCalls(); n != 2 {
		t.Errorf("CreateImplicitRemove must also wake, got %d total wakes", n)
	}
}

// With a nil canceller (pure query / scheduler wiring) everything works and
// nothing panics.
func TestJobServiceWithoutCanceller(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	running := repo.get(j.ID)
	running.State = indexing.JobRunning
	_ = repo.Update(context.Background(), &running)

	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.RequestCancel(context.Background(), 1, j.ID); err != nil {
		t.Fatalf("running cancel without canceller must not error, got %v", err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobReindex}); err != nil {
		t.Fatalf("create without canceller must not error, got %v", err)
	}
}

// End to end: RequestCancel(running) → Worker interrupts → job lands cancelled.
// The full cancellation chain: the job is running, RequestCancel notifies the
// Worker through the canceller, the Worker cancels the execution context, the
// runner exits, execute's finalize marks the job cancelled.
// Regression point: RequestCancel on a running job used to return an error, the
// handler answered 500 and Worker.RequestCancel was never called — a running
// job could not be cancelled.
func TestCancelRunningJobEndToEnd(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)

	// The runner blocks until ctx is cancelled, then returns ctx.Err().
	runner := &countingRunner{block: make(chan struct{})}
	w := NewWorker(repo)
	w.SetRunner(runner)
	svc := NewJobService(repo, domain.RealClock(), w)

	w.Start()
	defer w.Stop()
	w.Wake() // picks up the seeded scan job (simulating the wake after Create)

	// Wait until the job is running.
	deadline := time.Now().Add(2 * time.Second)
	for repo.get(j.ID).State != indexing.JobRunning && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := repo.get(j.ID); got.State != indexing.JobRunning {
		t.Fatalf("precondition: job did not start, state = %s", got.State)
	}

	// Cancel: the view is running, no error; the Worker then finalizes it as
	// cancelled.
	got, err := svc.RequestCancel(context.Background(), 1, j.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got.State != indexing.JobRunning {
		t.Fatalf("cancel view state = %s, want running", got.State)
	}

	// Wait for the executor to finalize (the runner returns after ctx is
	// cancelled, execute marks the job cancelled).
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cur := repo.get(j.ID); cur.State == indexing.JobCancelled {
			break
		}
		time.Sleep(time.Millisecond)
	}
	final := repo.get(j.ID)
	if final.State != indexing.JobCancelled {
		t.Fatalf("job must end cancelled, got %s", final.State)
	}
	if final.Error != "" {
		t.Errorf("cancel is not an error, error = %q", final.Error)
	}
	if n := runner.count(); n != 1 {
		t.Errorf("job must have run exactly once, got %d", n)
	}
}

// QueueFollowUp on a finished / non-existent job is refused: the registration
// would never be taken. On an in-flight job it is accepted, and a duplicate
// (same type and scope) is kept once.
func TestWorkerQueueFollowUpAcceptance(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	w := NewWorker(repo)
	w.SetRunner(&countingRunner{})
	w.Start()
	defer w.Stop()

	in := JobCreateInput{Type: indexing.JobLemmatize}
	if !w.QueueFollowUp(1, j.ID, in) {
		t.Error("queued job must accept a follow-up")
	}
	if !w.QueueFollowUp(1, j.ID, in) {
		t.Error("duplicate registration reports accepted (already registered)")
	}
	if got := w.takeDeferred(j.ID); len(got) != 1 {
		t.Errorf("duplicate must be kept once, got %+v", got)
	}
	if w.QueueFollowUp(1, 999, in) {
		t.Error("a missing job must not accept a follow-up")
	}
	done := repo.get(j.ID)
	done.State = indexing.JobSucceeded
	if err := repo.Update(context.Background(), &done); err != nil {
		t.Fatal(err)
	}
	if w.QueueFollowUp(1, j.ID, in) {
		t.Error("a finished job must not accept a follow-up")
	}
}

// QueueFollowUp before Start is refused (no poller to deliver it).
func TestWorkerQueueFollowUpWithoutStartIsRefused(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)
	w := NewWorker(repo)
	if w.QueueFollowUp(1, j.ID, JobCreateInput{Type: indexing.JobLemmatize}) {
		t.Error("not started: follow-up must be refused")
	}
}

// panickingRunner is a runner with a bug: Run panics.
type panickingRunner struct{}

func (panickingRunner) Run(ctx context.Context, h JobHandle) error {
	panic("nil map write in the scan runner")
}

// A panic in a runner is a bug and must not take the process down: execute
// turns it into the job's failure, so the job reads failed with the panic
// value as its reason and the worker loop is free to pick the next job.
func TestWorkerExecuteTurnsRunnerPanicIntoFailure(t *testing.T) {
	repo := &storeJobRepo{}
	j := seedQueuedScan(t, repo)

	w := NewWorker(repo)
	w.SetRunner(panickingRunner{})
	w.execute(j) // must not panic out

	got := repo.get(j.ID)
	if got.State != indexing.JobFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	if !strings.Contains(got.Error, "nil map write in the scan runner") {
		t.Errorf("error = %q, want the panic value in the reason", got.Error)
	}
	// The claim is released: a second pickup of the same job is refused by the
	// state machine, and the worker can still run another job.
	next := seedQueuedScan(t, repo)
	w.SetRunner(&countingRunner{})
	w.execute(next)
	if got := repo.get(next.ID); got.State != indexing.JobCancelled && got.State != indexing.JobSucceeded {
		t.Errorf("the worker must keep working after a panic; next job state = %s", got.State)
	}
}
