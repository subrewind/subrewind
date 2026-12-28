// SPDX-License-Identifier: AGPL-3.0-only

package indexing

import (
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
)

func TestCanTransition(t *testing.T) {
	valid := [][2]JobState{
		{JobQueued, JobRunning}, {JobQueued, JobCancelled}, {JobQueued, JobInterrupted},
		{JobRunning, JobSucceeded}, {JobRunning, JobFailed}, {JobRunning, JobCancelled}, {JobRunning, JobInterrupted},
		{JobInterrupted, JobQueued}, {JobInterrupted, JobCancelled},
	}
	for _, c := range valid {
		if !CanTransition(c[0], c[1]) {
			t.Errorf("%s -> %s must be valid", c[0], c[1])
		}
	}
	invalid := [][2]JobState{
		{JobSucceeded, JobRunning}, {JobFailed, JobQueued}, {JobCancelled, JobRunning},
		{JobQueued, JobSucceeded}, {JobRunning, JobQueued},
		// Terminal states cannot be left; a self-transition is not a transition.
		{JobSucceeded, JobSucceeded}, {JobRunning, JobRunning},
	}
	for _, c := range invalid {
		if CanTransition(c[0], c[1]) {
			t.Errorf("%s -> %s must be invalid", c[0], c[1])
		}
	}
}

func TestCheckTransition(t *testing.T) {
	if err := CheckTransition(JobQueued, JobRunning); err != nil {
		t.Errorf("legal transition must not error, got %v", err)
	}
	err := CheckTransition(JobSucceeded, JobRunning)
	if err == nil {
		t.Fatal("illegal transition must error")
	}
	// An illegal transition is a conflict: the interface layer maps it to 409, not 500.
	if !errors.Is(err, domain.ErrConflict) || !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("illegal transition must wrap ErrConflict and ErrInvalidTransition, got %v", err)
	}
}

// The Mark* methods make "validate + assign" atomic — fields change only on a
// legal transition and are left completely alone otherwise.
func TestJobMarkMethodsApplyLegalTransitions(t *testing.T) {
	const now = "2026-12-14T00:00:00Z"

	j := &Job{State: JobQueued}
	if err := j.MarkRunning(now); err != nil {
		t.Fatalf("queued → running: %v", err)
	}
	if j.State != JobRunning || j.StartedAt != now {
		t.Errorf("MarkRunning: state=%s startedAt=%q", j.State, j.StartedAt)
	}

	p := 0.5
	j.Progress = &p
	if err := j.MarkSucceeded(now); err != nil {
		t.Fatalf("running → succeeded: %v", err)
	}
	if j.State != JobSucceeded || j.Progress == nil || *j.Progress != 1 || j.FinishedAt != now {
		t.Errorf("MarkSucceeded: state=%s progress=%v finishedAt=%q", j.State, j.Progress, j.FinishedAt)
	}

	j = &Job{State: JobRunning}
	cause := errors.New("disk full")
	if err := j.MarkFailed(cause, now); err != nil {
		t.Fatalf("running → failed: %v", err)
	}
	if j.State != JobFailed || j.Error != "disk full" || j.FinishedAt != now {
		t.Errorf("MarkFailed: state=%s error=%q finishedAt=%q", j.State, j.Error, j.FinishedAt)
	}

	// running → cancelled: a cancellation is not an error, Error stays empty.
	j = &Job{State: JobRunning}
	if err := j.MarkCancelled(now); err != nil {
		t.Fatalf("running → cancelled: %v", err)
	}
	if j.State != JobCancelled || j.Error != "" || j.FinishedAt != now {
		t.Errorf("MarkCancelled (running): state=%s error=%q finishedAt=%q", j.State, j.Error, j.FinishedAt)
	}
	// queued → cancelled: cancelled before it ever started.
	j = &Job{State: JobQueued}
	if err := j.MarkCancelled(now); err != nil {
		t.Fatalf("queued → cancelled: %v", err)
	}
	if j.State != JobCancelled || j.FinishedAt != now {
		t.Errorf("MarkCancelled (queued): state=%s finishedAt=%q", j.State, j.FinishedAt)
	}
}

func TestJobMarkMethodsRejectIllegalAndLeaveFieldsUntouched(t *testing.T) {
	// An illegal transition returns ErrInvalidTransition and leaves the Job
	// exactly as it was — "the check failed but the field moved" must never happen.
	snapshot := func(j *Job) Job { return *j }

	cases := []struct {
		name string
		job  Job
		call func(j *Job) error
	}{
		{"terminal state cannot be picked up", Job{State: JobSucceeded}, func(j *Job) error { return j.MarkRunning("t") }},
		{"interrupted cannot be picked up", Job{State: JobInterrupted}, func(j *Job) error { return j.MarkRunning("t") }},
		{"interrupted cannot finish directly", Job{State: JobInterrupted, Error: "x"}, func(j *Job) error { return j.MarkSucceeded("t") }},
		{"terminal state cannot fail again", Job{State: JobCancelled}, func(j *Job) error { return j.MarkFailed(errors.New("y"), "t") }},
		{"terminal state cannot be cancelled again", Job{State: JobFailed, Error: "keep"}, func(j *Job) error { return j.MarkCancelled("t") }},
	}
	for _, c := range cases {
		j := c.job
		before := snapshot(&j)
		err := c.call(&j)
		if !errors.Is(err, domain.ErrConflict) || !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("%s: must return ErrInvalidTransition, got %v", c.name, err)
		}
		if j.State != before.State || j.Error != before.Error || j.FinishedAt != before.FinishedAt ||
			j.StartedAt != before.StartedAt || j.Progress != before.Progress {
			t.Errorf("%s: illegal transition must not touch any field: before=%+v after=%+v", c.name, before, j)
		}
	}
}

func TestValidJobType(t *testing.T) {
	// The constants themselves must be right: the jobs table's CHECK whitelist
	// and this list are two copies, and a mismatch gets the job rejected by the
	// database the moment it is enqueued.
	for _, valid := range []string{"scan", "reindex", "rebuild-lemma", "remove-directory", "lemmatize"} {
		if !ValidJobType(valid) {
			t.Errorf("%s must be valid", valid)
		}
	}
	if JobScan != "scan" || JobReindex != "reindex" || JobRebuildLemma != "rebuild-lemma" ||
		JobRemoveDirectory != "remove-directory" || JobLemmatize != "lemmatize" {
		t.Errorf("job type constants drifted")
	}
	// Types cut from the scope (regenerate, export-subtitle, cut-reference) and
	// the legacy transcode may have rows left in the database, but are no longer
	// legal: they can be listed, not created or executed.
	for _, bad := range []string{"", "cut", "SCAN", "scan ", "cut-reference", "Regenerate", "transcode", "regenerate", "export-subtitle"} {
		if ValidJobType(bad) {
			t.Errorf("%q must be invalid", bad)
		}
	}
}
