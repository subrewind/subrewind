// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// Worker is the in-process job executor: a goroutine plus queue polling.
// At most one job runs at a time (the scan/reindex/rebuild-lemma exclusion is
// guaranteed by JobService; remove-directory does not run concurrently with the
// others, so a serial executor suffices).
//
// Pickup has two concurrent sources — the periodic poll loop() and Wake() after
// a job is created — so "pick one from queued and hold it" must be atomic: see
// execute and indexing.JobRepository.ClaimQueued.
type Worker struct {
	jobs   jobRepo
	mu     sync.Mutex
	cancel map[int64]context.CancelFunc
	// deferred holds, per job id, the follow-ups to deliver once that job
	// finishes (JobService uses it to attach a fallback lemmatize to a
	// rebuild-lemma on a mutex conflict). The job may still be queued with no
	// JobHandle to register on, so this lives on the Worker rather than on the
	// handle; same rule as the handle's follow-ups: delivered only on success.
	deferred map[int64][]JobCreateInput
	logger   *slog.Logger
	runner   jobRunner

	// Lifecycle. stopCh is created in Start and closed in Stop; the started /
	// stopped flags are both read and written under the lifecycle lock so that
	// close(stopCh) runs exactly once — Stop may be called repeatedly and never
	// races with Start / Wake. Stop / Wake before Start are no-ops (there is no
	// poller to stop and nothing to wake).
	lifecycle sync.Mutex
	started   bool
	stopped   bool
	stopCh    chan struct{}
	wg        sync.WaitGroup
}

// jobRunner is the executor as the Worker sees it: given a handle, run to
// completion or error. The production implementation is *JobRunner; tests inject
// counting / blocking fakes to verify pickup and cancellation.
type jobRunner interface {
	Run(ctx context.Context, h JobHandle) error
}

// NewWorker builds the Worker. The runner and the logger are not constructor
// parameters: SetRunner / SetLogger inject them.
func NewWorker(jobs jobRepo) *Worker {
	return &Worker{jobs: jobs, cancel: map[int64]context.CancelFunc{}, deferred: map[int64][]JobCreateInput{}}
}

// SetRunner injects the runner (resolving the wiring cycle at assembly time).
func (w *Worker) SetRunner(r jobRunner) { w.runner = r }

// SetLogger injects the logger (assembly time, before Start).
func (w *Worker) SetLogger(l *slog.Logger) { w.logger = l }

// Start begins polling. Repeated calls have no effect (starts once); Start after
// Stop does not restart (the Worker is not designed to be restarted: a process
// goes through Start → Stop exactly once).
func (w *Worker) Start() {
	w.lifecycle.Lock()
	defer w.lifecycle.Unlock()
	if w.started || w.stopped {
		return
	}
	w.started = true
	w.stopCh = make(chan struct{})
	w.wg.Add(1)
	go w.loop()
}

// Stop stops the Worker and waits for the running job to exit. Idempotent:
// repeated calls are safe, and so is a call before Start.
//
// Order: close stopCh so loop exits, then cancel the running job's context,
// then wait for every goroutine (loop, Wake pickups, the running job). The
// cancel comes before the wait: execute runs synchronously on the loop
// goroutine, so waiting first would block Stop on a long scan until it ends
// naturally and the cancel would arrive too late — the job would be finalized
// as succeeded instead of cancelled because ctx was not cancelled yet.
func (w *Worker) Stop() {
	w.lifecycle.Lock()
	if !w.started || w.stopped {
		w.stopped = true
		w.lifecycle.Unlock()
		return
	}
	w.stopped = true
	stopCh := w.stopCh
	w.lifecycle.Unlock()

	close(stopCh)
	w.cancelRunning()
	w.wg.Wait()
	// Every in-flight job has exited; registrations nobody will take (the job
	// finished right at registration time) are dropped with the process.
	w.mu.Lock()
	w.deferred = map[int64][]JobCreateInput{}
	w.mu.Unlock()
}

// cancelRunning cancels the context of every running job.
func (w *Worker) cancelRunning() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.cancel {
		c()
	}
}

func (w *Worker) loop() {
	defer w.wg.Done()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
			w.pick()
		}
	}
}

// pick takes one queued job and executes it (at most one per tick; execution
// blocks the tick until done — a deliberate simplification: scan-type jobs are
// serialized by mutual exclusion anyway).
func (w *Worker) pick() {
	// Queued jobs of every owner (single-user first version; mixing owners is
	// safe).
	queued, err := w.jobs.List(context.Background(), 0, indexing.JobQuery{State: indexing.JobQueued}, 1<<40, 100)
	if err != nil || len(queued) == 0 {
		return
	}
	j := queued[0]
	w.execute(j)
}

// execute runs one job.
//
// The first step is the CAS pickup: what pick got is only the List snapshot,
// and the database may have changed since (another pickup path won, the user
// cancelled, startup recovery marked it interrupted). So MarkRunning first
// computes the target state on the snapshot (validating that the snapshot is
// still queued), then ClaimQueued persists atomically with "WHERE
// state='queued'" — no claim, no execution. The snapshot check only filters
// out obviously stale jobs early; ClaimQueued is what actually prevents
// concurrency.
func (w *Worker) execute(j indexing.Job) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := j.MarkRunning(now); err != nil {
		w.log("job skipped: not runnable", "id", j.ID, "state", j.State, "err", err)
		return
	}
	claimed, err := w.jobs.ClaimQueued(context.Background(), &j)
	if err != nil {
		w.log("job claim failed", "id", j.ID, "err", err)
		return
	}
	if !claimed {
		w.log("job skipped: claimed by another picker or no longer queued", "id", j.ID)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.cancel[j.ID] = cancel
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.cancel, j.ID)
		w.mu.Unlock()
		cancel()
	}()

	h := &jobHandle{
		job:  j,
		jobs: w.jobs,
	}
	// A panic in a runner is a bug, not a data problem: it must not take the
	// whole process down (the HTTP side would die with it and every other
	// queued job would be stranded). It is turned into the job's error so the
	// user sees that this job crashed, the log carries the stack, and the
	// worker loop carries on. Nothing is retried: the same bug would crash
	// again, and resume is the user's call.
	err = func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				w.log("job runner panicked", "id", j.ID, "type", j.Type, "panic", p, "stack", string(debug.Stack()))
				err = fmt.Errorf("job runner panicked: %v", p)
			}
		}()
		return w.runner.Run(ctx, h)
	}()
	followUps := append(h.FollowUps(), w.takeDeferred(j.ID)...)

	fin := time.Now().UTC().Format(time.RFC3339Nano)
	finJob, getErr := w.jobs.Get(context.Background(), j.OwnerID, j.ID)
	if getErr != nil {
		finJob = &j
	}
	// The "from" of the finalize check must be the state before the change.
	// Prefer the current state re-read from the database (it may have been
	// changed by another path during execution, e.g. marked interrupted by
	// startup recovery); fall back to the execution-time snapshot j (its State
	// is running) only when it cannot be read. The Mark* methods below validate
	// against finJob's current state, so record it first — it goes into the log
	// when the check fails.
	stateBefore := finJob.State
	// running → succeeded / failed / cancelled. If the database is no longer
	// running, Mark* refuses and leaves the fields alone: this execution's
	// result is stale and must not overwrite — otherwise interrupted would be
	// pulled back to a terminal state, contradicting the state machine.
	var terr error
	switch {
	case ctx.Err() != nil || (err != nil && isContextErr(err)):
		terr = finJob.MarkCancelled(fin)
	case err != nil:
		terr = finJob.MarkFailed(err, fin)
	default:
		terr = finJob.MarkSucceeded(fin)
	}
	if terr != nil {
		w.log("job finalize rejected", "id", j.ID, "state", stateBefore, "err", terr)
		return
	}
	if uerr := w.jobs.Update(context.Background(), finJob); uerr != nil {
		w.log("job finalize failed", "id", j.ID, "err", uerr)
		// The terminal state was not persisted and the database still says
		// running: a same-group follow-up would be rejected by JobService, and
		// writing the repository directly would fake "two running". Do not
		// deliver.
		return
	}
	w.log("job finished", "id", j.ID, "type", j.Type, "state", finJob.State, "err", err)
	// Follow-ups are delivered only after the terminal state is persisted, and
	// only when this job succeeded: while it is still running a same-group job
	// cannot be created (mutex), and a failed / cancelled job must not schedule
	// follow-on actions either (a failed job has no new cues to export, for
	// instance).
	if finJob.State == indexing.JobSucceeded {
		if c := w.catchUpScope(j, j.OwnerID); c != nil {
			followUps = append(followUps, *c)
		}
		w.deliverFollowUps(j.OwnerID, followUps)
	}
}

// catchUpScope handles "the scope was merged and widened during execution": the
// runner reads the scope once at the start, so videos merged in afterwards were
// not processed; here, after the terminal state is persisted, the scope is read
// once more and, if larger than the execution-time snapshot, a catch-up job of
// the same type is queued (scope = the widened scope). Only lemmatize's scope
// is merged in place (see JobService.CreateLemmatize); other types never change
// scope, so this always returns nil for them.
//
// Why read after finalize: the merge's conditional update requires the job to
// be in flight. Reading after the terminal state is persisted catches every
// merge that landed before finalize; any merge after finalize fails and
// JobService creates a new job instead — the two paths are exclusive and
// complete, no merge slips through. Reading before the write would leave a
// window: the merge succeeded, this read misses it, yet the job already
// finished.
func (w *Worker) catchUpScope(ran indexing.Job, owner domain.OwnerID) *JobCreateInput {
	if ran.Type != indexing.JobLemmatize {
		return nil
	}
	cur, err := w.jobs.Get(context.Background(), owner, ran.ID)
	if err != nil {
		w.log("job scope catch-up skipped: cannot reload", "id", ran.ID, "err", err)
		return nil
	}
	if cur.Scope == ran.Scope {
		return nil
	}
	var sc JobScope
	if err := jsonUnmarshalScope(cur.Scope, &sc); err != nil {
		w.log("job scope catch-up skipped: unreadable scope", "id", ran.ID, "err", err)
		return nil
	}
	if isEmptyScope(sc) {
		return nil
	}
	w.log("job scope grew during run, queueing catch-up", "id", ran.ID, "scope", cur.Scope)
	in := JobCreateInput{Type: indexing.JobLemmatize, Scope: sc}
	return &in
}

// QueueFollowUp registers a follow-up for job jobID, delivered once it ends as
// succeeded; failed / cancelled jobs drop it. A duplicate registration on the
// same job (same type and scope) is kept once. false means the Worker is not
// running or the job has finished and the registration was not accepted — the
// caller must find another way and must not treat it as accepted.
func (w *Worker) QueueFollowUp(owner domain.OwnerID, jobID int64, in JobCreateInput) bool {
	w.lifecycle.Lock()
	running := w.started && !w.stopped
	w.lifecycle.Unlock()
	if !running {
		return false
	}
	// Register only for a job still in flight: a finished / cancelled job never
	// goes through execute again, so the registration would never be taken. The
	// query runs outside the lock; the race of the job finishing right between
	// the check and the registration leaves a registration nobody takes, which
	// Stop clears.
	cur, err := w.jobs.Get(context.Background(), owner, jobID)
	if err != nil || (cur.State != indexing.JobQueued && cur.State != indexing.JobRunning) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range w.deferred[jobID] {
		if d.Type == in.Type && scopesEqual(d.Scope, in.Scope) {
			return true
		}
	}
	w.deferred[jobID] = append(w.deferred[jobID], in)
	return true
}

// takeDeferred takes and clears the follow-ups registered on job jobID (called
// at finalize; callers with a failed / cancelled job simply drop the return).
func (w *Worker) takeDeferred(jobID int64) []JobCreateInput {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.deferred[jobID]
	delete(w.deferred, jobID)
	return out
}

// scopesEqual compares the serialized forms of two scopes (an empty scope and
// the zero value are equal).
func scopesEqual(a, b JobScope) bool {
	if isEmptyScope(a) || isEmptyScope(b) {
		return isEmptyScope(a) && isEmptyScope(b)
	}
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return string(ab) == string(bb)
}

// deliverFollowUps delivers the follow-ups the runner registered during
// execution. Each one succeeds or fails on its own; a failure is only logged: a
// follow-up is a convenience (like auto export) and must not affect the already
// successful job.
//
// It goes to the job repository directly instead of JobService.Create: this job
// is already terminal, so the same-group mutex no longer applies to it, and
// there is no need to run the exclusion check again (nor to make the Worker
// depend on JobService for it). The state machine is still guarded by the
// repository and the Mark* methods: only queued jobs are created here, and the
// terminal state is advanced by the execute that picks them up.
func (w *Worker) deliverFollowUps(owner domain.OwnerID, followUps []JobCreateInput) {
	for _, in := range followUps {
		scope := ""
		if !isEmptyScope(in.Scope) {
			if b, err := json.Marshal(in.Scope); err == nil {
				scope = string(b)
			}
		}
		job := &indexing.Job{OwnerID: owner, Type: in.Type, Scope: scope, State: indexing.JobQueued, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		if err := w.jobs.Create(context.Background(), job); err != nil {
			w.log("job follow-up creation failed", "owner", owner, "type", in.Type, "err", err)
			continue
		}
		w.log("job follow-up queued", "id", job.ID, "type", in.Type)
	}
	w.Wake()
}

// RequestCancel asks to cancel the running job with this id: its execution
// context is cancelled, the Runner exits at its next checkpoint, and execute's
// finalize then marks the job cancelled. No effect when the job is not running.
func (w *Worker) RequestCancel(id int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c, ok := w.cancel[id]; ok {
		c()
	}
}

func (w *Worker) log(msg string, args ...any) {
	if w.logger != nil {
		w.logger.Info(msg, args...)
	}
}

func isContextErr(err error) bool {
	return err == context.Canceled || err == context.DeadlineExceeded
}

func ptrFloat(f float64) *float64 { return &f }

// jobHandle hands the Job and the progress callback to the Runner.
//
// followUps are follow-ups the runner registers during execution (e.g. auto
// export after a successful regeneration), delivered by the Worker once this
// job's terminal state is persisted — the runner must not create a same-mutex-
// group job itself: this job is still running then and JobService's exclusion
// check rejects it. Locked: the runner calls QueueFollowUp on the job goroutine
// and the Worker calls FollowUps at finalize (same goroutine today, but the
// interface does not guarantee it).
type jobHandle struct {
	job  indexing.Job
	jobs jobRepo

	followMu  sync.Mutex
	followUps []JobCreateInput
}

func (h *jobHandle) ID() int64    { return h.job.ID }
func (h *jobHandle) Type() string { return h.job.Type }
func (h *jobHandle) Owner() int64 { return int64(h.job.OwnerID) }
func (h *jobHandle) Scope() JobScope {
	var sc JobScope
	if h.job.Scope != "" {
		// Errors ignored: scope is trusted JSON.
		_ = jsonUnmarshalScope(h.job.Scope, &sc)
	}
	return sc
}
func (h *jobHandle) SetProgress(p float64, detail string) {
	j := h.job
	j.Progress = ptrFloat(p)
	j.Detail = detail
	_ = h.jobs.Update(context.Background(), &j)
}

// QueueFollowUp registers a follow-up; it is delivered only after a successful
// finalize.
func (h *jobHandle) QueueFollowUp(in JobCreateInput) {
	h.followMu.Lock()
	defer h.followMu.Unlock()
	h.followUps = append(h.followUps, in)
}

// FollowUps returns a copy of the registered follow-ups (callable repeatedly
// after finalize).
func (h *jobHandle) FollowUps() []JobCreateInput {
	h.followMu.Lock()
	defer h.followMu.Unlock()
	return append([]JobCreateInput(nil), h.followUps...)
}

// Wake triggers one poll immediately (shortens the wait after a job is created).
// Asynchronous: the caller (an HTTP goroutine) returns 202 right away and is
// not blocked by job execution. No effect before Start or after Stop — there is
// no Worker running then, and a stray pickup goroutine would leak and touch the
// database after Stop returned.
func (w *Worker) Wake() {
	w.lifecycle.Lock()
	// wg.Add must happen under the lock while confirmed running, paired with
	// Stop's close + Wait: otherwise Wake could Add after Stop's Wait and that
	// goroutine would never be waited for.
	if !w.started || w.stopped {
		w.lifecycle.Unlock()
		return
	}
	w.wg.Add(1)
	w.lifecycle.Unlock()

	go func() {
		defer w.wg.Done()
		w.pick()
	}()
}
