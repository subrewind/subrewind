// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// A type with a fixed scope cannot be created through the general entry point:
// remove-directory is created by a directory removal. Returns ErrInvalid (the
// interface layer maps it to 422), nothing is persisted and the executor is not
// woken — otherwise a queued job nobody knows how to execute would sit there
// holding the mutex slot.
func TestCreateRejectsFixedScopeTypes(t *testing.T) {
	repo := &storeJobRepo{}
	canceller := &recordingCanceller{}
	svc := NewJobService(repo, domain.RealClock(), canceller)

	j, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRemoveDirectory})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("Create(type=remove-directory) error = %v, want ErrInvalid", err)
	}
	if j != nil {
		t.Errorf("Create(type=remove-directory) must not return a job, got %+v", j)
	}
	if n := repo.count(); n != 0 {
		t.Errorf("Create(type=remove-directory) must not persist anything, got %d job(s)", n)
	}
	if w := canceller.wakeCalls(); w != 0 {
		t.Errorf("Create(type=remove-directory) must not wake the worker, got %d wake(s)", w)
	}
	// Types that were removed (export-subtitle, regenerate) are likewise
	// rejected: they are no longer legal and can no longer be created.
	for _, typ := range []string{"export-subtitle", "regenerate", "transcode"} {
		if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: typ}); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("Create(type=%s) error = %v, want ErrInvalid", typ, err)
		}
	}
	if n := repo.count(); n != 0 {
		t.Errorf("no job must be persisted, got %d", n)
	}
}

// Control: the general entry point still creates the other types; the rejection
// targets only the types above.
func TestCreateStillAcceptsGeneralTypes(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	j, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan})
	if err != nil {
		t.Fatalf("scan must still be creatable: %v", err)
	}
	if j.Type != indexing.JobScan || j.State != indexing.JobQueued || repo.count() != 1 {
		t.Errorf("scan job = %+v, count = %d", j, repo.count())
	}
}

// Same-type mutex: a second job of a type with one in flight is rejected with
// ErrConflict; once the first is terminal a new one is accepted.
func TestCreateSameTypeMutex(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second scan while one is queued must conflict, got %v", err)
	}
	first, _ := repo.Get(context.Background(), 1, 1)
	first.State = indexing.JobSucceeded
	if err := repo.Update(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan}); err != nil {
		t.Fatalf("after the first finished a new scan must be accepted, got %v", err)
	}
}

// The mutex is per owner: another owner's in-flight job blocks nothing.
func TestCreateMutexIsPerOwner(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 2, JobCreateInput{Type: indexing.JobScan}); err != nil {
		t.Fatalf("owner 2 must not be blocked by owner 1's job, got %v", err)
	}
}

// A scope is serialized into the job and read back by the handle.
func TestCreateSerializesScope(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	j, err := svc.Create(context.Background(), 1, JobCreateInput{
		Type:  indexing.JobScan,
		Scope: JobScope{DirectoryIDs: []int64{3, 4}, VideoIDs: []int64{9}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var sc JobScope
	if err := jsonUnmarshalScope(j.Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if len(sc.DirectoryIDs) != 2 || sc.DirectoryIDs[0] != 3 || sc.DirectoryIDs[1] != 4 || len(sc.VideoIDs) != 1 || sc.VideoIDs[0] != 9 {
		t.Errorf("scope round-trip = %+v", sc)
	}
	empty, err := svc.Create(context.Background(), 2, JobCreateInput{Type: indexing.JobScan})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Scope != "" {
		t.Errorf("an empty scope must serialize to the empty string, got %q", empty.Scope)
	}
}

// CreateImplicitRemove serializes exactly one directoryId.
func TestCreateImplicitRemoveScope(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	j, err := svc.CreateImplicitRemove(context.Background(), 1, 42)
	if err != nil {
		t.Fatal(err)
	}
	var sc JobScope
	if err := jsonUnmarshalScope(j.Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if j.Type != indexing.JobRemoveDirectory || len(sc.DirectoryIDs) != 1 || sc.DirectoryIDs[0] != 42 {
		t.Errorf("remove-directory job = %+v scope = %+v", j, sc)
	}
	// A second one while the first is in flight conflicts.
	if _, err := svc.CreateImplicitRemove(context.Background(), 1, 43); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second remove-directory must conflict, got %v", err)
	}
}

// PhaseJobActive counts every phase type, including lemmatize.
func TestPhaseJobActive(t *testing.T) {
	for _, typ := range []string{indexing.JobScan, indexing.JobReindex, indexing.JobRebuildLemma, indexing.JobLemmatize} {
		repo := &storeJobRepo{}
		svc := NewJobService(repo, domain.RealClock(), nil)
		if active, _ := svc.PhaseJobActive(context.Background(), 1); active {
			t.Fatalf("%s: no job yet, must not be active", typ)
		}
		if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: typ}); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if active, _ := svc.PhaseJobActive(context.Background(), 1); !active {
			t.Errorf("%s queued must count as an active phase job", typ)
		}
	}
	// remove-directory is not a phase job.
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.CreateImplicitRemove(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	if active, _ := svc.PhaseJobActive(context.Background(), 1); active {
		t.Error("remove-directory must not count as a phase job")
	}
}

// List passes state / type through to the repository unvalidated.
func TestJobServiceList(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobScan}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobReindex}); err != nil {
		t.Fatal(err)
	}
	all, err := svc.List(context.Background(), 1, "", "", 1<<40, 100)
	if err != nil || len(all) != 2 {
		t.Fatalf("List all = %d (%v), want 2", len(all), err)
	}
	scans, err := svc.List(context.Background(), 1, "", indexing.JobScan, 1<<40, 100)
	if err != nil || len(scans) != 1 || scans[0].Type != indexing.JobScan {
		t.Errorf("List scan = %+v (%v)", scans, err)
	}
	// An illegal state matches nothing: empty, no error.
	none, err := svc.List(context.Background(), 1, "bogus", "", 1<<40, 100)
	if err != nil || len(none) != 0 {
		t.Errorf("List bogus state = %+v (%v), want empty", none, err)
	}
}
