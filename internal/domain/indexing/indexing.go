// SPDX-License-Identifier: AGPL-3.0-only

// Package indexing defines the Cue and Job aggregates, the subtitle parsing and
// encoding-detection ports, and the repositories that write cues.
package indexing

import (
	"fmt"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/language"
)

// Cue is one subtitle line: a time range plus its text. It is the data source
// of a subtitle set, not a derivative of parsing — it may be edited by the user
// directly. LemmaText/LemmaJSON are derivatives of Text and must be cleared
// whenever the text changes.
type Cue struct {
	ID      int64
	SetID   int64
	StartMs int // subtitle-set coordinate; the stored value is never modified (the playback offset is added on read)
	EndMs   int
	Text    string // newlines normalized to \n
	// LemmaText is the lemmatized text, filled asynchronously by the lemmatize
	// job; empty until then.
	LemmaText string
	LemmaJSON string
	CreatedAt string
	UpdatedAt string
}

// ParsedCue is the parser's intermediate form. Ordinal is the cue's position
// in the file and serves only for logging and de-duplication; it is not stored
// (cues are ordered by (start_ms, id)).
type ParsedCue struct {
	Ordinal int
	StartMs int
	EndMs   int
	Text    string
}

// SubtitleParser parses subtitle content (SRT/VTT/ASS/SSA); the implementation
// is a pure-function layer in infrastructure.
type SubtitleParser interface {
	Parse(format string, content []byte) ([]ParsedCue, error)
}

// EncodingDetector detects the charset and converts to UTF-8; the
// implementation lives in infrastructure.
type EncodingDetector interface {
	DetectAndDecode(data []byte) (text string, encoding string, err error)
}

// SubtitleExtractor extracts an embedded subtitle stream from a video file
// (stream copy, nothing written to disk); the implementation lives in
// infrastructure.
type SubtitleExtractor interface {
	ExtractSubtitleStream(ctx domain.Context, path string, streamIndex int, format string) ([]byte, error)
}

// JobState is the state of a job (ubiquitous language §4, jobs.state).
type JobState string

const (
	JobQueued      JobState = "queued"
	JobRunning     JobState = "running"
	JobSucceeded   JobState = "succeeded"
	JobFailed      JobState = "failed"
	JobCancelled   JobState = "cancelled"
	JobInterrupted JobState = "interrupted"
)

// Job is one asynchronous operation: a non-reentrant, one-shot record.
// Terminal states (succeeded/failed/cancelled) can never be left — to redo the
// work, create a new job.
type Job struct {
	ID         int64
	OwnerID    domain.OwnerID
	Type       string // one of the Job* type constants below; ValidJobType guards the whitelist
	Scope      string // JSON, may be empty
	State      JobState
	Progress   *float64
	Detail     string
	Error      string
	CreatedAt  string
	StartedAt  string
	FinishedAt string
}

// Job type constants — the legal values of Job.Type. This list, ValidJobType
// and the jobs table's CHECK constraint are three copies of one whitelist:
// adding a type means changing all three (the CHECK needs a full table rebuild
// in a migration).
const (
	JobScan    = "scan"
	JobReindex = "reindex" // narrowed: only imports sets whose import_state='pending'; never re-parses on file change
	// JobRebuildLemma rebuilds the whole lemma index (clears it, then recomputes
	// per language in batches).
	JobRebuildLemma    = "rebuild-lemma"
	JobRemoveDirectory = "remove-directory"
	// JobLemmatize only fills in lemma data for cues that have none yet (the
	// scan creates cues synchronously and the lemma step catches up later); it
	// never clears or touches existing lemma data. scope.videoIds narrows it to
	// specific videos.
	JobLemmatize = "lemmatize"
)

// ValidJobType reports whether t is a legal job type.
//
// Old rows of removed types (transcode, regenerate, export-subtitle,
// cut-reference) may still exist in the database; they are listed but are no
// longer legal — they cannot be created and have no execution stage.
func ValidJobType(t string) bool {
	switch t {
	case JobScan, JobReindex, JobRebuildLemma, JobRemoveDirectory, JobLemmatize:
		return true
	}
	return false
}

// CanTransition reports whether from → to is a legal job state transition.
//
// Legal transitions:
//   - queued → running: a worker picks the job up;
//   - queued → cancelled: the user cancels before it started;
//   - queued → interrupted: startup recovery after a restart. A queued job that
//     never ran has lost its executor just like a running one (nobody will pick
//     it up), so it must become interrupted so the user can see it and
//     re-trigger; otherwise it stays queued forever, holding the mutual-exclusion
//     slot;
//   - running → succeeded / failed / cancelled: the worker finishes (done,
//     error, cancelled);
//   - running → interrupted: restart recovery;
//   - interrupted → queued / cancelled: the user retries or gives up.
//
// Terminal states (succeeded / failed / cancelled) can never be left: a job is
// a one-shot record and redoing the work means creating a new one.
func CanTransition(from, to JobState) bool {
	switch from {
	case JobQueued:
		return to == JobRunning || to == JobCancelled || to == JobInterrupted
	case JobRunning:
		return to == JobSucceeded || to == JobFailed || to == JobCancelled || to == JobInterrupted
	case JobInterrupted:
		return to == JobQueued || to == JobCancelled
	}
	return false
}

// ErrInvalidTransition is an illegal job state transition.
var ErrInvalidTransition = fmt.Errorf("%w: invalid job state transition", domain.ErrConflict)

// CheckTransition validates from → to and returns ErrInvalidTransition (which
// errors.Is matches domain.ErrConflict) when the move is illegal.
func CheckTransition(from, to JobState) error {
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
	}
	return nil
}

// The Mark* methods are the Job aggregate's state transitions. "Validate, then
// assign" is one atomic action: the fields change only when the transition is
// legal, and stay untouched (with ErrInvalidTransition returned) otherwise. The
// application layer must always go through them and never assign a field first
// and call CheckTransition separately — that leaves a window where the check is
// skipped.
//
// The fields stay exported (repositories scan-fill them, jobHandle reports
// progress through them), so this is a convention rather than compiler-enforced:
// assigning j.State directly compiles fine. Progress reporting (Progress/Detail)
// is not a state transition and is not covered here.
//
// now is supplied by the caller (an RFC3339 string, the column's shape); the
// methods never read the system clock — where time comes from is the
// application layer's business (it owns the injectable clock).

// MarkRunning picks the job up: queued → running, recording the start time.
func (j *Job) MarkRunning(now string) error {
	if err := CheckTransition(j.State, JobRunning); err != nil {
		return err
	}
	j.State = JobRunning
	j.StartedAt = now
	return nil
}

// MarkSucceeded finishes the job: running → succeeded, progress set to 1.
func (j *Job) MarkSucceeded(now string) error {
	if err := CheckTransition(j.State, JobSucceeded); err != nil {
		return err
	}
	done := 1.0
	j.Progress = &done
	j.State = JobSucceeded
	j.FinishedAt = now
	return nil
}

// MarkFailed finishes the job: running → failed, recording the cause. A nil
// cause clears the reason (a failure always has a cause; nil is accepted only
// so the signature tolerates edge cases).
func (j *Job) MarkFailed(cause error, now string) error {
	if err := CheckTransition(j.State, JobFailed); err != nil {
		return err
	}
	if cause != nil {
		j.Error = cause.Error()
	} else {
		j.Error = ""
	}
	j.State = JobFailed
	j.FinishedAt = now
	return nil
}

// MarkCancelled cancels the job, either while running (running → cancelled) or
// before it started (queued → cancelled). Error is left alone: a cancellation
// is not an error and gets no reason written into it.
func (j *Job) MarkCancelled(now string) error {
	if err := CheckTransition(j.State, JobCancelled); err != nil {
		return err
	}
	j.State = JobCancelled
	j.FinishedAt = now
	return nil
}

// MarkRetried puts an interrupted job back in the queue (interrupted → queued):
// startup recovery. The job keeps its id, type and scope; the stale progress,
// detail, error and timestamps of the interrupted run are cleared so the record
// reads as a fresh queue entry. CreatedAt stays — it is when the job was
// requested, which did not change.
func (j *Job) MarkRetried() error {
	if err := CheckTransition(j.State, JobQueued); err != nil {
		return err
	}
	j.State = JobQueued
	j.Progress = nil
	j.Detail = ""
	j.Error = ""
	j.StartedAt = ""
	j.FinishedAt = ""
	return nil
}

// JobRepository is the repository port for jobs.
type JobRepository interface {
	Create(ctx domain.Context, j *Job) error
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*Job, error)
	List(ctx domain.Context, owner domain.OwnerID, q JobQuery, afterID int64, limit int) ([]Job, error)
	Update(ctx domain.Context, j *Job) error
	// ClaimQueued is the worker's pickup: if and only if the job is still
	// queued in the database right now, atomically set it to running and record
	// started_at (a compare-and-set). true means this call won the right to
	// execute; false means someone else got there first (or the job was already
	// cancelled / interrupted) and the caller must back off.
	//
	// Why it exists: the worker has two concurrent pickup paths (the periodic
	// poll and the Wake after a job is created), both of which are
	// "List(queued) → Update(running)" in two steps with no mutual exclusion.
	// CheckTransition works on an in-memory snapshot and cannot stop that race
	// — both goroutines see queued, both checks pass, and the same job runs
	// twice. Only collapsing "condition + write" into one SQL statement puts the
	// check on the data:
	//
	//	UPDATE jobs SET state='running', started_at=? WHERE id=? AND state='queued'
	//
	// then checking RowsAffected == 1. This is the concurrency-safe landing
	// point of CanTransition(queued → running).
	ClaimQueued(ctx domain.Context, j *Job) (bool, error)
	CountActive(ctx domain.Context, owner domain.OwnerID, jobType string) (int64, error)
	// ListActive lists the owner's jobs of any of types that are queued or
	// running (id ascending). "Merge into the running job" on a mutual-exclusion
	// conflict needs to find that job first: CountActive only gives a count,
	// not the id or scope.
	ListActive(ctx domain.Context, owner domain.OwnerID, types []string) ([]Job, error)
	// UpdateScopeIfUnchanged changes scope from expected to next if and only if
	// the job is still queued / running and its scope still equals expected (a
	// CAS). true means the merge took effect; false means the job already
	// finished or another merge rewrote the scope, and the caller must re-decide
	// rather than write from a stale snapshot. expected is compared with IS: the
	// scope of a full-scan job is NULL and `=` is never true for NULL.
	UpdateScopeIfUnchanged(ctx domain.Context, id int64, expected, next string) (bool, error)
	// MarkRunningAsInterrupted is startup recovery: marks the jobs left
	// in-flight when the process exited as interrupted. In-flight covers both
	// running and queued — a queued job that never ran has lost its executor
	// too (see CanTransition on queued → interrupted). Returns the number of
	// rows affected.
	MarkRunningAsInterrupted(ctx domain.Context) (int64, error)
	// ListInterrupted lists every interrupted job across owners (startup
	// recovery re-queues them).
	ListInterrupted(ctx domain.Context) ([]Job, error)
	// CountActiveAcrossOwners counts the queued and running jobs of every
	// owner. A restore replaces every owner's data and its shutdown would wait
	// on a running job, so the guard before it is global rather than per
	// owner like CountActive.
	CountActiveAcrossOwners(ctx domain.Context) (int64, error)
}

// CueLemmaScope is the range of a lemma query. The zero value means no filter
// (the whole table). A non-zero Owner restricts to cues whose video belongs to
// that owner; a non-empty VideoIDs restricts to those videos' cues; a non-empty
// DirectoryIDs restricts to cues whose video lies in those directories. All set
// are ANDed.
type CueLemmaScope struct {
	Owner        domain.OwnerID
	VideoIDs     []int64
	DirectoryIDs []int64
}

// JobQuery filters the job list.
type JobQuery struct {
	State JobState
	Type  string
}

// CueRepository is the repository port for cues. Methods are grouped by the
// writer that owns them — the importer and the lemmatizer — and each writer
// uses only its own group: a trigger on the cues table guards "changing the
// text must clear the lemma data", so going through the wrong entry point is
// rejected by the database.
//
// Both groups are scoped by Cue.SetID and take no owner parameter: ownership of
// the subtitle set has already been checked by the caller (the application
// layer), so the repository does not repeat the permission check.
type CueRepository interface {
	// Importer (reindex): parsing happens outside the transaction; DeleteBySet
	// and InsertBatch share one transaction, so on failure the old cues stay
	// untouched.
	DeleteBySet(ctx domain.Context, setID int64) error
	// InsertBatch inserts in bulk; the repository fills each cue's ID, CreatedAt
	// and UpdatedAt.
	InsertBatch(ctx domain.Context, setID int64, cues []Cue) error

	// Queries
	Get(ctx domain.Context, id int64) (*Cue, error)
	// ListBySet orders by (start_ms, id) — there is no ordinal, so this is the
	// only cue order.
	ListBySet(ctx domain.Context, setID int64) ([]Cue, error)
	CountBySet(ctx domain.Context, setID int64) (int64, error)

	// Lemmatizer (the lemma index jobs). The language lives on the subtitle set,
	// so filtering by language has to JOIN subtitle_sets.
	UpdateLemma(ctx domain.Context, id int64, lemmaText, lemmaJSON string) error
	// ClearAllLemma clears every lemma datum (rebuild-lemma; the trigger keeps
	// the FTS table in step symmetrically).
	ClearAllLemma(ctx domain.Context) error
	ListPendingLemma(ctx domain.Context, lang string, afterID int64, limit int) ([]Cue, error)
	CountRemainingLemma(ctx domain.Context, lang string) (int64, error)
	// ListPendingLemmaScoped / CountRemainingLemmaScoped are the scoped versions
	// of the two above (used by lemmatize): they only look at rows whose cue
	// belongs to a video inside scope. Everything else (lemma_text IS NULL,
	// filtering by the set's language, id ascending, afterID cursor) is
	// unchanged.
	ListPendingLemmaScoped(ctx domain.Context, lang string, scope CueLemmaScope, afterID int64, limit int) ([]Cue, error)
	CountRemainingLemmaScoped(ctx domain.Context, lang string, scope CueLemmaScope) (int64, error)
	CountTotal(ctx domain.Context) (int64, error)
	CountByDirectory(ctx domain.Context, owner domain.OwnerID, directoryID int64) (int64, error)
	// LemmaIndexProgress returns the lemma index progress: total is the number
	// of cues needing normalization under any of langs (or with no language
	// marked), done is how many of those have lemma_text filled. Used by the
	// handshake.
	LemmaIndexProgress(ctx domain.Context, langs []language.Tag) (total int64, done int64, err error)
}
