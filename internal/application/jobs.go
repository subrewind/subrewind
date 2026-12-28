// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// in-flight jobs. A type in no group (scan / remove-directory) is still handled
// as "only one of the same type".
func (s *JobService) conflictsWithActive(ctx domain.Context, owner domain.OwnerID, jobType string) (bool, error) {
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
func (s *JobService) CreateLemmatize(ctx context.Context, owner domain.OwnerID, videoID int64) (*indexing.Job, error) {
	in := JobCreateInput{Type: indexing.JobLemmatize}
	if videoID != 0 {
		in.Scope = JobScope{VideoIDs: []int64{videoID}}
	}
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
			merged, err := s.mergeIntoLemmatize(ctx, lemma, videoID)
			if errors.Is(err, errScopeChanged) {
				continue // target just finished / another merge won: re-decide
			}
			return merged, err
		case rebuild != nil:
			if s.canceller == nil || !s.canceller.QueueFollowUp(owner, rebuild.ID, JobCreateInput{Type: indexing.JobLemmatize}) {
				return nil, domain.ErrConflict
			}
			return nil, nil
		}
		j, err := s.Create(ctx, owner, in)
		if errors.Is(err, domain.ErrConflict) {
			continue // a same-group job appeared between ListActive and Create: retry
		}
		return j, err
	}
	return nil, fmt.Errorf("lemmatize for video %d: active job kept changing after %d attempts", videoID, maxAttempts)
}

// mergeIntoLemmatize merges videoID into the scope of the in-flight lemmatize
// target. An empty target scope means whole library, which already covers
// everything: nothing is written (writing would narrow the full scope).
func (s *JobService) mergeIntoLemmatize(ctx context.Context, target *indexing.Job, videoID int64) (*indexing.Job, error) {
	if videoID == 0 {
		if target.Scope == "" {
			return target, nil
		}
		// A whole-library request merged into a scoped job: widen to whole
		// library (empty scope).
		ok, err := s.jobs.UpdateScopeIfUnchanged(ctx, target.ID, target.Scope, "")
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errScopeChanged
		}
		target.Scope = ""
		return target, nil
	}
	var sc JobScope
	if target.Scope != "" {
		if err := jsonUnmarshalScope(target.Scope, &sc); err != nil {
			return nil, fmt.Errorf("lemmatize job %d has unreadable scope %q: %w", target.ID, target.Scope, err)
		}
	}
	if target.Scope == "" || slices.Contains(sc.VideoIDs, videoID) {
		return target, nil // whole library / already included: no write
	}
	sc.VideoIDs = append(sc.VideoIDs, videoID)
	if isEmptyScope(sc) {
		// Defensive: after merging a non-zero videoID the scope cannot be
		// empty; if it happens the scope parsing went wrong and an empty scope
		// must not be written back.
		return nil, fmt.Errorf("lemmatize job %d: merged scope is empty", target.ID)
	}
	b, err := json.Marshal(sc)
	if err != nil {
		return nil, err
	}
	ok, err := s.jobs.UpdateScopeIfUnchanged(ctx, target.ID, target.Scope, string(b))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errScopeChanged
	}
	target.Scope = string(b)
	return target, nil
}

// errScopeChanged means the CAS was lost: the target's scope or state changed
// after the decision. It is only used for control flow inside the methods and
// re-decided by CreateLemmatize; it is not exposed.
var errScopeChanged = errors.New("job scope or state changed during merge")

// JobView is the job view used by the interface layer (an alias of
// indexing.Job).
type JobView = indexing.Job
