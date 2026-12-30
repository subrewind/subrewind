// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// JobService creates, lists and cancels jobs (the state machine is advanced by
// the Worker / Runner side).
type JobService struct {
	jobs      jobRepo
	clock     domain.Clock
	canceller jobCanceller
	logger    *slog.Logger
}

// SetLogger injects the logger (assembly time). Only startup recovery logs;
// nil keeps it silent so tests need no setup.
func (s *JobService) SetLogger(l *slog.Logger) { s.logger = l }

func (s *JobService) logWarn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

func (s *JobService) logInfo(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Info(msg, args...)
	}
}

type jobRepo interface {
	Create(ctx domain.Context, j *indexing.Job) error
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*indexing.Job, error)
	List(ctx domain.Context, owner domain.OwnerID, q indexing.JobQuery, afterID int64, limit int) ([]indexing.Job, error)
	Update(ctx domain.Context, j *indexing.Job) error
	ClaimQueued(ctx domain.Context, j *indexing.Job) (bool, error)
	CountActive(ctx domain.Context, owner domain.OwnerID, jobType string) (int64, error)
	ListActive(ctx domain.Context, owner domain.OwnerID, types []string) ([]indexing.Job, error)
	UpdateScopeIfUnchanged(ctx domain.Context, id int64, expected, next string) (bool, error)
	MarkRunningAsInterrupted(ctx domain.Context) (int64, error)
}

// interruptedLister is the one extra read startup recovery needs beyond
// jobRepo. It is a separate port so the test doubles for JobService (which
// never recover a restart) do not have to carry it.
type interruptedLister interface {
	ListInterrupted(ctx domain.Context) ([]indexing.Job, error)
}

// jobCanceller is the application-internal port to the "job executor": wake it
// to pick up queued jobs, ask it to interrupt a running job, or attach a
// follow-up to an in-flight job that is delivered once it succeeds. It is
// implemented by the Worker in this package.
//
// The use-case layer talks to the executor through this port instead of the
// interface layer reaching the Worker directly: "there is an in-process
// poller" is an application-layer implementation detail the interface layer
// must not know (otherwise handlers decide job states themselves and pick which
// background component to call, leaking business orchestration into the
// interface layer).
type jobCanceller interface {
	// Wake triggers one pickup immediately.
	Wake()
	// RequestCancel asks the executor to interrupt a running job.
	RequestCancel(id int64)
	// QueueFollowUp registers a follow-up for in-flight job jobID, delivered
	// once it ends as succeeded. false means it was not accepted (the Worker is
	// not running / the job is no longer in flight); the caller must not treat
	// it as registered.
	QueueFollowUp(owner domain.OwnerID, jobID int64, in JobCreateInput) bool
}

// NewJobService accepts a nil canceller (a wiring that does not drive the
// executor: pure queries, scheduler tests). Job creation then does not wake the
// poller, cancelling a running job only changes the database without a signal,
// and a lemmatize conflicting with rebuild-lemma cannot register a follow-up
// (falls back to ErrConflict).
func NewJobService(jobs jobRepo, clock domain.Clock, canceller jobCanceller) *JobService {
	return &JobService{jobs: jobs, clock: clock, canceller: canceller}
}

func (s *JobService) wake() {
	if s.canceller != nil {
		s.canceller.Wake()
	}
}

// JobScope is a job's range. DirectoryIDs and VideoIDs given together must both
// hold (AND); an empty scope means no filter.
type JobScope struct {
	DirectoryIDs []int64  `json:"directoryIds,omitempty"`
	VideoIDs     []int64  `json:"videoIds,omitempty"`
	Langs        []string `json:"langs,omitempty"`
}

// JobCreateInput is the input for creating a job. Type must be a legal job
// type; remove-directory cannot be created through it (its scope is fixed: only
// a directory removal creates it via CreateImplicitRemove). The serialized form
// of Scope is exactly indexing.Job.Scope.
type JobCreateInput struct {
	Type  string
	Scope JobScope
}

func isEmptyScope(sc JobScope) bool {
	return len(sc.DirectoryIDs) == 0 && len(sc.VideoIDs) == 0 && len(sc.Langs) == 0
}

// mutexGroups maps "only one at a time" onto type groups: when any type of a
// group is queued/running, no other type of the group may be created either.
//
// rebuild-lemma and lemmatize share a group: the former starts with
// ClearAllLemma over the whole library, the latter fills NULL lemmas one by one
// — run concurrently, lemmatize's fresh writes get cleared, or rebuild-lemma's
// clear is followed by lemmatize writing back from a stale snapshot; either
// interleaving leaves a mixed index ("some lemmas are from before the rebuild").
//
// scan and reindex are deliberately not in any group. The Worker runs one job
// at a time, so two queued scans cannot interleave; what mutual exclusion
// bought for them was a 409 on the second click, which only told the user
// "something is running" without offering a way to wait for it. A scan for
// another directory now queues instead, and a scan for the same directory is
// deduplicated (see Create).
var mutexGroups = [][]string{
	lemmaGroup,
}

// lemmaGroup is the lemma group: rebuild-lemma and lemmatize are mutually
// exclusive, but their scope semantics differ (the former is whole-library and
// ignores scope; the latter is limited by scope.videoIds) and so does the
// handling on conflict, hence the separate name — CreateLemmatize uses it to
// find "the one in flight".
var lemmaGroup = []string{indexing.JobRebuildLemma, indexing.JobLemmatize}

// conflictsWithActive tells whether jobType conflicts with one of the owner's
// in-flight jobs. A type in no group (remove-directory) is still handled as
// "only one of the same type"; scan and reindex are exempt — see mutexGroups.
func (s *JobService) conflictsWithActive(ctx domain.Context, owner domain.OwnerID, jobType string) (bool, error) {
	if jobType == indexing.JobScan || jobType == indexing.JobReindex {
		return false, nil
	}
	types := []string{jobType}
	for _, g := range mutexGroups {
		if slices.Contains(g, jobType) {
			types = g
			break
		}
	}
	for _, t := range types {
		n, err := s.jobs.CountActive(ctx, owner, t)
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// Create checks mutual exclusion and creates the job (queued); the Worker
// picks it up.
//
// A scan is idempotent per directory: when an in-flight scan already covers
// the requested directories, that job is returned instead of a second one
// being queued (the caller cannot tell "already running" from "started now"
// by the state alone, but it gets the one job that will do the work). A scan
// of different directories queues behind it.
func (s *JobService) Create(ctx domain.Context, owner domain.OwnerID, in JobCreateInput) (*indexing.Job, error) {
	if !indexing.ValidJobType(in.Type) {
		return nil, domain.ErrInvalid
	}
	if in.Type == indexing.JobRemoveDirectory {
		// A type with a fixed scope is not created through the general entry
		// point: remove-directory is created implicitly by a directory removal,
		// otherwise a caller could build a job with an arbitrary, meaningless
		// scope.
		return nil, domain.ErrInvalid
	}
	if in.Type == indexing.JobScan {
		if existing, err := s.findCoveringScan(ctx, owner, in.Scope); err != nil || existing != nil {
			return existing, err
		}
	}
	// Mutual exclusion: only one queued/running of the same type (or group).
	busy, err := s.conflictsWithActive(ctx, owner, in.Type)
	if err != nil {
		return nil, err
	}
	if busy {
		return nil, domain.ErrConflict
	}
	scope := ""
	if !isEmptyScope(in.Scope) {
		if b, err := json.Marshal(in.Scope); err == nil {
			scope = string(b)
		}
	}
	j := &indexing.Job{
		OwnerID:   owner,
		Type:      in.Type,
		Scope:     scope,
		State:     indexing.JobQueued,
		CreatedAt: isoNow(s.clock),
	}
	if err := s.jobs.Create(ctx, j); err != nil {
		return nil, err
	}
	got, err := s.jobs.Get(ctx, owner, j.ID)
	if err != nil {
		return nil, err
	}
	// The job is persisted: wake the executor to pick it up now instead of
	// waiting for the next poll.
	s.wake()
	return got, nil
}

// CreateImplicitRemove creates a remove-directory job on behalf of a directory
// removal.
func (s *JobService) CreateImplicitRemove(ctx domain.Context, owner domain.OwnerID, directoryID int64) (*indexing.Job, error) {
	n, err := s.jobs.CountActive(ctx, owner, indexing.JobRemoveDirectory)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, domain.ErrConflict
	}
	scope, _ := json.Marshal(JobScope{DirectoryIDs: []int64{directoryID}})
	j := &indexing.Job{
		OwnerID:   owner,
		Type:      indexing.JobRemoveDirectory,
		Scope:     string(scope),
		State:     indexing.JobQueued,
		CreatedAt: isoNow(s.clock),
	}
	if err := s.jobs.Create(ctx, j); err != nil {
		return nil, err
	}
	got, err := s.jobs.Get(ctx, owner, j.ID)
	if err != nil {
		return nil, err
	}
	s.wake()
	return got, nil
}

// Get fetches a job. Isolated by owner: a missing job and a job of another
// owner both return ErrNotFound.
func (s *JobService) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*indexing.Job, error) {
	return s.jobs.Get(ctx, owner, id)
}

// List lists jobs. state is the raw query parameter from the interface layer:
// its value is not validated and is passed through to the repository (an
// illegal value matches no row and yields an empty list, as before typing).
func (s *JobService) List(ctx domain.Context, owner domain.OwnerID, state, jobType string, afterID int64, limit int) ([]indexing.Job, error) {
	return s.jobs.List(ctx, owner, indexing.JobQuery{State: indexing.JobState(state), Type: jobType}, afterID, limit)
}

// RequestCancel requests a cancellation (a terminal job yields 409). On success
// it returns the job's current view and err is nil — "cancellation requested"
// is an accepted asynchronous action, not an error:
//   - queued: not started yet, goes straight to the terminal state cancelled;
//   - running: the state is not changed here (the persisted transition is done
//     by the Worker when it finishes), only the executor is told to interrupt;
//     the job is marked cancelled by the executor when it exits. The returned
//     view is still running.
func (s *JobService) RequestCancel(ctx domain.Context, owner domain.OwnerID, id int64) (*indexing.Job, error) {
	j, err := s.jobs.Get(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	switch j.State {
	case indexing.JobQueued:
		if err := j.MarkCancelled(isoNow(s.clock)); err != nil {
			return nil, err
		}
		if err := s.jobs.Update(ctx, j); err != nil {
			return nil, err
		}
		return j, nil
	case indexing.JobRunning:
		if err := indexing.CheckTransition(j.State, indexing.JobCancelled); err != nil {
			return nil, err
		}
		if s.canceller != nil {
			s.canceller.RequestCancel(j.ID)
		}
		return j, nil
	case indexing.JobSucceeded, indexing.JobFailed, indexing.JobCancelled, indexing.JobInterrupted:
		// Terminal states cannot be left. interrupted can go back to queued /
		// cancelled in the state machine, but the application layer has no use
		// case for it yet.
		return nil, domain.ErrConflict
	}
	return nil, domain.ErrInvalid
}

// MarkInterruptedAtStartup is startup recovery: jobs left queued / running when
// the process exited are marked interrupted. Returns the number of rows.
func (s *JobService) MarkInterruptedAtStartup(ctx domain.Context) (int64, error) {
	return s.jobs.MarkRunningAsInterrupted(ctx)
}

// RequeueInterruptedAtStartup completes startup recovery: every interrupted job
// — the ones just marked and any left over from an earlier restart — goes back
// to queued with the same id, type and scope, and the executor is woken once.
//
// Why re-queue instead of leaving the user a retry: an interrupted job's own
// stages are resumable by construction (reindex only reads pending sets,
// lemmatize only reads cues without lemmas, scan is idempotent), so re-running
// the same job continues where it stopped rather than starting over. Without
// this the record sat in `interrupted` forever, and a half-built lemma index
// had nothing left to finish it — that was the "lemma index stuck at half"
// defect.
//
// A job whose re-queue is rejected by the state machine is left as it is and
// logged; it was not interrupted any more by the time we got to it.
func (s *JobService) RequeueInterruptedAtStartup(ctx context.Context) (requeued int, err error) {
	lister, ok := s.jobs.(interruptedLister)
	if !ok {
		return 0, nil
	}
	stale, err := lister.ListInterrupted(ctx)
	if err != nil {
		return 0, err
	}
	for i := range stale {
		j := &stale[i]
		if err := j.MarkRetried(); err != nil {
			s.logWarn("startup recovery: interrupted job could not be re-queued", "id", j.ID, "type", j.Type, "err", err)
			continue
		}
		if err := s.jobs.Update(ctx, j); err != nil {
			return requeued, err
		}
		requeued++
		s.logInfo("startup recovery: re-queued interrupted job", "id", j.ID, "type", j.Type, "scope", j.Scope)
	}
	if requeued > 0 {
		s.wake()
	}
	return requeued, nil
}

// findCoveringScan returns the owner's in-flight scan that already covers
// every requested directory, or nil. An in-flight full scan (no scope) covers
// anything; a scoped one covers the request when its directory set is a
// superset of the request's. A request with no directories (full scan) is only
// covered by an in-flight full scan.
func (s *JobService) findCoveringScan(ctx domain.Context, owner domain.OwnerID, scope JobScope) (*indexing.Job, error) {
	active, err := s.jobs.ListActive(ctx, owner, []string{indexing.JobScan})
	if err != nil || len(active) == 0 {
		return nil, err
	}
	for i := range active {
		var sc JobScope
		if active[i].Scope != "" {
			if err := jsonUnmarshalScope(active[i].Scope, &sc); err != nil {
				continue
			}
		}
		if len(sc.DirectoryIDs) == 0 {
			return &active[i], nil
		}
		if len(scope.DirectoryIDs) == 0 {
			continue
		}
		covers := true
		for _, id := range scope.DirectoryIDs {
			if !slices.Contains(sc.DirectoryIDs, id) {
				covers = false
				break
			}
		}
		if covers {
			return &active[i], nil
		}
	}
	return nil, nil
}

// PhaseJobActive tells whether the owner has a phase job (scan / reindex /
// rebuild-lemma / lemmatize) queued or running. The rescan scheduler uses it to
// implement "only trigger while no phase runs" (§4.3.4).
//
// lemmatize is treated like rebuild-lemma: both are in the same mutex group, so
// a scheduled rescan let in while lemmatize runs would have its autoNext
// rebuild-lemma rejected by mutual exclusion (only a warn) and the automatic
// chain would break.
func (s *JobService) PhaseJobActive(ctx domain.Context, owner domain.OwnerID) (bool, error) {
	for _, jt := range []string{indexing.JobScan, indexing.JobReindex, indexing.JobRebuildLemma, indexing.JobLemmatize} {
		n, err := s.jobs.CountActive(ctx, owner, jt)
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

// CreateScheduledScan lets the scheduler trigger a scheduled rescan: empty
// scope (all enabled directories), the same path as a manual "scan" (mutual
// exclusion check and autoNext chaining are reused). Returns ErrConflict when a
// job of the same type is running (the scheduler skips this cycle, no queueing).
func (s *JobService) CreateScheduledScan(ctx domain.Context, owner domain.OwnerID) (*indexing.Job, error) {
	return s.Create(ctx, owner, JobCreateInput{Type: indexing.JobScan})
}

// CreateLemmatize queues a lemma catch-up job: it only fills lemmas for cues
// that have none and never touches existing lemmas.
//
// When it is called: after the scan creates cues. The scan creates the cues
// synchronously and the lemma step catches up later; videoID narrows the scope
// to a video, 0 means whole library (the manual / operations entry for "a
// batch of cues never got lemmas").
//
// On conflict with an in-flight job it is **neither rejected nor dropped**;
// the conflict is resolved per target (every video must be covered by some job,
// otherwise its cues never get lemmas — that was the cause of "only 2 of 195
// imported cues got lemmas"):
//   - the in-flight one is lemmatize (queued or running): videoID is merged
//     into its scope (de-duplicated, a SQL conditional update as CAS). When
//     merged into a running job the runner may already have read the scope; the
//     missed part is caught by the Worker's catch-up job on finalize (see
//     Worker.catchUpScope). Returns the merged job;
//   - the in-flight one is rebuild-lemma: it is a whole rebuild, but it only
//     processes cues that existed before it started, so cues created while it
//     runs are missed — a **whole-library lemmatize** is attached to it as a
//     follow-up, delivered once the rebuild succeeded. The job does not exist
//     yet, so nil is returned. Without a running Worker (pure-query wiring) it
//     cannot be registered and falls back to ErrConflict.
//
// Merging and finalizing are concurrent paths: a failed conditional update means
// the job just finished (or another merge won), so re-decide — retries are
// bounded; exhaustion means the table keeps changing and an error is returned
// rather than silently giving up.
func (s *JobService) CreateLemmatize(ctx context.Context, owner domain.OwnerID, scope JobScope) (*indexing.Job, error) {
	const maxAttempts = 5
	for range maxAttempts {
		active, err := s.jobs.ListActive(ctx, owner, lemmaGroup)
		if err != nil {
			return nil, err
		}
		// At most one lemmatize is in flight in the group (mutual exclusion);
		// it is merged into first, rebuild-lemma is the fallback.
		var lemma, rebuild *indexing.Job
		for i := range active {
			if active[i].Type == indexing.JobLemmatize {
				lemma = &active[i]
				break
			}
			rebuild = &active[i]
		}
		switch {
		case lemma != nil:
			merged, err := s.mergeIntoLemmatize(ctx, lemma, scope)
			if errors.Is(err, errScopeChanged) {
				continue // target just finished / another merge won: re-decide
			}
			return merged, err
		case rebuild != nil:
			if s.canceller == nil || !s.canceller.QueueFollowUp(owner, rebuild.ID, JobCreateInput{Type: indexing.JobLemmatize, Scope: scope}) {
				return nil, domain.ErrConflict
			}
			return nil, nil
		}
		j, err := s.Create(ctx, owner, JobCreateInput{Type: indexing.JobLemmatize, Scope: scope})
		if errors.Is(err, domain.ErrConflict) {
			continue // a same-group job appeared between ListActive and Create: retry
		}
		return j, err
	}
	return nil, fmt.Errorf("lemmatize for scope %+v: active job kept changing after %d attempts", scope, maxAttempts)
}

// mergeIntoLemmatize widens the in-flight lemmatize target so it also covers
// scope. An empty target scope already means whole library, which covers
// everything: nothing is written then (writing would narrow the full scope).
func (s *JobService) mergeIntoLemmatize(ctx context.Context, target *indexing.Job, scope JobScope) (*indexing.Job, error) {
	if target.Scope == "" {
		return target, nil
	}
	var sc JobScope
	if err := jsonUnmarshalScope(target.Scope, &sc); err != nil {
		return nil, fmt.Errorf("lemmatize job %d has unreadable scope %q: %w", target.ID, target.Scope, err)
	}
	merged := unionScopes(sc, scope)
	next := ""
	if !isEmptyScope(merged) {
		b, err := json.Marshal(merged)
		if err != nil {
			return nil, err
		}
		next = string(b)
	}
	if next == target.Scope {
		return target, nil // already covered: no write
	}
	ok, err := s.jobs.UpdateScopeIfUnchanged(ctx, target.ID, target.Scope, next)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errScopeChanged
	}
	target.Scope = next
	return target, nil
}

// unionScopes returns a scope covering both a and b. The runner ANDs
// directoryIds with videoIds, so two scopes filtering on different dimensions
// cannot be unioned without narrowing: the result is then the whole library —
// a wider lemmatize only costs time, a narrower one silently leaves cues
// without lemmas behind. langs is not read by lemmatize at all, so a scope
// carrying one is widened for the same reason.
func unionScopes(a, b JobScope) JobScope {
	if isEmptyScope(a) || isEmptyScope(b) || len(a.Langs) > 0 || len(b.Langs) > 0 {
		return JobScope{}
	}
	if (len(a.DirectoryIDs) > 0 && len(b.VideoIDs) > 0) ||
		(len(a.VideoIDs) > 0 && len(b.DirectoryIDs) > 0) {
		return JobScope{}
	}
	out := JobScope{
		DirectoryIDs: unionInt64(a.DirectoryIDs, b.DirectoryIDs),
		VideoIDs:     unionInt64(a.VideoIDs, b.VideoIDs),
	}
	if isEmptyScope(out) {
		return JobScope{}
	}
	return out
}

func unionInt64(a, b []int64) []int64 {
	out := append([]int64(nil), a...)
	for _, v := range b {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// errScopeChanged means the CAS was lost: the target's scope or state changed
// after the decision. It is only used for control flow inside the methods and
// re-decided by CreateLemmatize; it is not exposed.
var errScopeChanged = errors.New("job scope or state changed during merge")

// JobView is the job view used by the interface layer (an alias of
// indexing.Job).
type JobView = indexing.Job
