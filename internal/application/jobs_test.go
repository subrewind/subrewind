// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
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
// ErrConflict; once the first is terminal a new one is accepted. scan and
// reindex are exempt (they queue instead — see below), so reindex is the
// control here.
func TestCreateSameTypeMutex(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second rebuild-lemma while one is queued must conflict, got %v", err)
	}
	first, _ := repo.Get(context.Background(), 1, 1)
	first.State = indexing.JobSucceeded
	if err := repo.Update(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); err != nil {
		t.Fatalf("after the first finished a new one must be accepted, got %v", err)
	}
}

// A scan is idempotent per directory: the same directories while one is in
// flight return that job instead of queueing a second one; a scan of other
// directories queues behind it (the Worker runs one job at a time, so there is
// nothing to interleave). A full scan covers any request; a full request is
// only covered by a full scan.
func TestCreateScanIsIdempotentPerDirectory(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	ctx := context.Background()
	dir := func(ids ...int64) JobScope { return JobScope{DirectoryIDs: ids} }

	first, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: dir(1)})
	if err != nil {
		t.Fatal(err)
	}
	again, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: dir(1)})
	if err != nil || again.ID != first.ID {
		t.Fatalf("same directory while in flight = %+v (%v), want the first job %d", again, err, first.ID)
	}
	other, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: dir(2)})
	if err != nil || other.ID == first.ID {
		t.Fatalf("other directory = %+v (%v), want a second queued job", other, err)
	}
	if n := len(repo.byType(indexing.JobScan)); n != 2 {
		t.Fatalf("scan jobs = %d, want 2", n)
	}

	// A full scan in flight covers every request, including a scoped one.
	for _, j := range repo.byType(indexing.JobScan) {
		j.State = indexing.JobSucceeded
		if err := repo.Update(ctx, &j); err != nil {
			t.Fatal(err)
		}
	}
	full, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan})
	if err != nil {
		t.Fatal(err)
	}
	covered, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: dir(7)})
	if err != nil || covered.ID != full.ID {
		t.Fatalf("scoped request under a full scan = %+v (%v), want the full job %d", covered, err, full.ID)
	}

	// A scoped scan in flight does not cover a full request.
	for _, j := range repo.byType(indexing.JobScan) {
		j.State = indexing.JobSucceeded
		if err := repo.Update(ctx, &j); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: dir(1)}); err != nil {
		t.Fatal(err)
	}
	wider, err := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: dir(1, 2)})
	if err != nil || len(repo.byType(indexing.JobScan)) != 5 {
		t.Fatalf("wider request under a scoped scan = %+v (%v), want a fifth queued job", wider, err)
	}
}

// reindex is not mutually exclusive either: two of them queue, the Worker runs
// them one after the other.
func TestCreateReindexQueuesInsteadOfConflicting(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	for range 2 {
		if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobReindex}); err != nil {
			t.Fatalf("second reindex must queue, got %v", err)
		}
	}
	if n := len(repo.byType(indexing.JobReindex)); n != 2 {
		t.Fatalf("reindex jobs = %d, want 2", n)
	}
}

// The mutex is per owner: another owner's in-flight job blocks nothing.
func TestCreateMutexIsPerOwner(t *testing.T) {
	repo := &storeJobRepo{}
	svc := NewJobService(repo, domain.RealClock(), nil)
	if _, err := svc.Create(context.Background(), 1, JobCreateInput{Type: indexing.JobRebuildLemma}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(context.Background(), 2, JobCreateInput{Type: indexing.JobRebuildLemma}); err != nil {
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

// Startup recovery: every interrupted job goes back to queued with its type
// and scope intact, the stale run's progress / detail / timestamps are
// cleared, and the executor is woken once. A job that is no longer
// interrupted by the time recovery gets to it is left alone.
func TestRequeueInterruptedAtStartup(t *testing.T) {
	db, err := infsq.Open(t.TempDir() + "/requeue.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at)
		VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	repo := infsq.NewJobRepository(db)
	canceller := &recordingCanceller{}
	svc := NewJobService(repo, domain.RealClock(), canceller)
	ctx := context.Background()

	// Three jobs as a crash leaves them: running lemmatize scoped to a
	// directory, a queued scan, and a finished reindex that must not move.
	lem, _ := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobLemmatize, Scope: JobScope{DirectoryIDs: []int64{7}}})
	scan, _ := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobScan, Scope: JobScope{DirectoryIDs: []int64{7}}})
	done, _ := svc.Create(ctx, 1, JobCreateInput{Type: indexing.JobReindex})
	for _, j := range []*indexing.Job{lem, scan, done} {
		cur, _ := repo.Get(ctx, 1, j.ID)
		if j.ID == lem.ID {
			if err := cur.MarkRunning("2026-01-01T00:00:00Z"); err != nil {
				t.Fatal(err)
			}
		}
		if j.ID == done.ID {
			if err := cur.MarkRunning("2026-01-01T00:00:00Z"); err != nil {
				t.Fatal(err)
			}
			if err := cur.MarkSucceeded("2026-01-01T00:00:01Z"); err != nil {
				t.Fatal(err)
			}
		}
		if err := repo.Update(ctx, cur); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := svc.MarkInterruptedAtStartup(ctx); err != nil || n != 2 {
		t.Fatalf("MarkInterruptedAtStartup = %d (%v), want 2", n, err)
	}

	wakesBefore := canceller.wakeCalls()
	requeued, err := svc.RequeueInterruptedAtStartup(ctx)
	if err != nil || requeued != 2 {
		t.Fatalf("RequeueInterruptedAtStartup = %d (%v), want 2", requeued, err)
	}
	if w := canceller.wakeCalls() - wakesBefore; w != 1 {
		t.Errorf("requeue must wake the executor once, got %d", w)
	}
	for _, j := range []*indexing.Job{lem, scan} {
		got, _ := repo.Get(ctx, 1, j.ID)
		if got.State != indexing.JobQueued {
			t.Errorf("job %d state = %s, want queued", j.ID, got.State)
		}
		if got.Scope != j.Scope {
			t.Errorf("job %d scope = %q, want %q", j.ID, got.Scope, j.Scope)
		}
		if got.Progress != nil || got.Detail != "" || got.Error != "" || got.StartedAt != "" || got.FinishedAt != "" {
			t.Errorf("job %d must read as a fresh queue entry, got %+v", j.ID, got)
		}
	}
	got, _ := repo.Get(ctx, 1, done.ID)
	if got.State != indexing.JobSucceeded {
		t.Errorf("a finished job must not be touched, got %s", got.State)
	}
	// Recovery is idempotent: nothing is left to re-queue.
	if n, err := svc.RequeueInterruptedAtStartup(ctx); err != nil || n != 0 {
		t.Errorf("second RequeueInterruptedAtStartup = %d (%v), want 0", n, err)
	}
}
