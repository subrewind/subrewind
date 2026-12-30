// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// JobRepository.ClaimQueued's CAS semantics are proven against real SQLite: the
// conditional update plus RowsAffected lets exactly one caller win. This is the
// root fix for the worker's concurrent pickup race, and an in-memory fake in the
// application layer's tests cannot stand in for it — only a real database shows
// the atomicity of the SQL.

// jobRepoFixture opens a migrated database with one user (jobs.owner_id has a
// foreign key) and returns the job repository.
func jobRepoFixture(t *testing.T) *JobRepository {
	t.Helper()
	db := mediaFixture(t)
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at)
		VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	return NewJobRepository(db)
}

// seedJob creates one queued job.
func seedJob(t *testing.T, r *JobRepository) *indexing.Job {
	t.Helper()
	j := &indexing.Job{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobQueued, CreatedAt: "2026-01-01T00:00:00Z"}
	if err := r.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return j
}

// Claiming a queued job succeeds and lands running + started_at.
func TestClaimQueuedSucceedsOnQueued(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	j := seedJob(t, r)

	// The worker first computes the target fields on its snapshot with
	// MarkRunning, then lands them with the CAS.
	if err := j.MarkRunning("2026-01-02T03:04:05Z"); err != nil {
		t.Fatal(err)
	}
	ok, err := r.ClaimQueued(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("claim on a queued job must succeed")
	}
	got, err := r.Get(ctx, 1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != indexing.JobRunning {
		t.Errorf("state = %s, want running", got.State)
	}
	if got.StartedAt != "2026-01-02T03:04:05Z" {
		t.Errorf("started_at = %q, want the time given by the caller", got.StartedAt)
	}
}

// No longer queued (lost the race / cancelled / interrupted / finished): claim
// returns false and leaves the row untouched.
func TestClaimQueuedFailsWhenNotQueued(t *testing.T) {
	for _, state := range []indexing.JobState{indexing.JobRunning, indexing.JobCancelled, indexing.JobInterrupted, indexing.JobSucceeded} {
		r := jobRepoFixture(t)
		ctx := context.Background()
		j := seedJob(t, r)
		cur, _ := r.Get(ctx, 1, j.ID)
		cur.State = state
		cur.StartedAt = "original-start"
		if err := r.Update(ctx, cur); err != nil {
			t.Fatal(err)
		}

		// Stale snapshot: the caller still believes the job is queued, so
		// MarkRunning on the snapshot passes.
		snapshot := *j
		if err := snapshot.MarkRunning("new-start"); err != nil {
			t.Fatalf("%s: precondition, MarkRunning on stale snapshot should pass: %v", state, err)
		}
		ok, err := r.ClaimQueued(ctx, &snapshot)
		if err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if ok {
			t.Errorf("%s: claim must fail when the row is not queued", state)
		}
		got, _ := r.Get(ctx, 1, j.ID)
		if got.State != state {
			t.Errorf("%s: row must be untouched, got state %s", state, got.State)
		}
		if got.StartedAt != "original-start" {
			t.Errorf("%s: loser must not overwrite started_at, got %q", state, got.StartedAt)
		}
	}
}

// Concurrent claims on one job: exactly one wins. Both pickup paths arrive with
// a stale "queued" snapshot; the conditional update in the database admits one.
func TestClaimQueuedConcurrentOnlyOneWins(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	j := seedJob(t, r)

	const n = 8
	start := make(chan struct{})
	results := make([]bool, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			snapshot := *j
			_ = snapshot.MarkRunning("2026-01-02T03:04:05Z")
			<-start
			ok, err := r.ClaimQueued(ctx, &snapshot)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			results[i] = ok
		}(i)
	}
	close(start)
	wg.Wait()

	wins := 0
	for _, ok := range results {
		if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("exactly one claim must win, got %d of %d: %v", wins, n, results)
	}
	got, _ := r.Get(ctx, 1, j.ID)
	if got.State != indexing.JobRunning {
		t.Errorf("state = %s, want running", got.State)
	}
}

// A missing job: claim returns false (neither an error nor true).
func TestClaimQueuedMissingJob(t *testing.T) {
	r := jobRepoFixture(t)
	j := &indexing.Job{ID: 999, OwnerID: 1, State: indexing.JobQueued}
	ok, err := r.ClaimQueued(context.Background(), j)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("claim on a missing job must return false")
	}
}

// UpdateScopeIfUnchanged's CAS: scope is rewritten only when it still equals
// expected and the job is still in flight. An empty expected matches the NULL
// scope of a full-scan job through IS.
func TestUpdateScopeIfUnchanged(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()

	// Full-scan job (scope NULL) → merge one video in.
	full := seedJob(t, r)
	ok, err := r.UpdateScopeIfUnchanged(ctx, full.ID, "", `{"videoIds":[7]}`)
	if err != nil || !ok {
		t.Fatalf("merge into NULL-scope job: ok=%v err=%v, want ok", ok, err)
	}
	// A second merge with the old expected must not overwrite (lost-update guard
	// for concurrent merges).
	if ok, _ := r.UpdateScopeIfUnchanged(ctx, full.ID, "", `{"videoIds":[8]}`); ok {
		t.Fatal("stale expected scope must not overwrite")
	}
	if ok, _ := r.UpdateScopeIfUnchanged(ctx, full.ID, `{"videoIds":[7]}`, `{"videoIds":[7,8]}`); !ok {
		t.Fatal("merge with current expected scope must succeed")
	}
	got, _ := r.Get(ctx, 1, full.ID)
	if got.Scope != `{"videoIds":[7,8]}` {
		t.Errorf("scope = %q", got.Scope)
	}

	// A finished job (succeeded) is not in flight: no write.
	done := seedJob(t, r)
	d, _ := r.Get(ctx, 1, done.ID)
	d.State = indexing.JobSucceeded
	if err := r.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.UpdateScopeIfUnchanged(ctx, done.ID, "", `{"videoIds":[9]}`); ok {
		t.Fatal("merge into a finished job must fail the CAS")
	}
}

// ListActive: the owner's in-flight jobs of the given types, id ascending;
// terminal states, other owners and other types are left out. An empty type list
// matches nothing (an empty IN () would be a syntax error).
func TestListActive(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	if _, err := r.db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at)
		VALUES(2,'u2','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	a := &indexing.Job{OwnerID: 1, Type: indexing.JobLemmatize, State: indexing.JobQueued, CreatedAt: "t"}
	b := &indexing.Job{OwnerID: 1, Type: indexing.JobRebuildLemma, State: indexing.JobRunning, CreatedAt: "t"}
	c := &indexing.Job{OwnerID: 2, Type: indexing.JobLemmatize, State: indexing.JobQueued, CreatedAt: "t"}
	d := &indexing.Job{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobQueued, CreatedAt: "t"}
	for _, j := range []*indexing.Job{a, b, c, d} {
		if err := r.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.ListActive(ctx, 1, []string{indexing.JobLemmatize, indexing.JobRebuildLemma})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID {
		t.Errorf("ListActive = %+v, want jobs %d,%d in id order", got, a.ID, b.ID)
	}
	if got, _ := r.ListActive(ctx, 1, nil); len(got) != 0 {
		t.Errorf("empty type list must match nothing, got %+v", got)
	}
}

// CountActive counts queued + running of one type for the owner.
func TestCountActive(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	if _, err := r.db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at)
		VALUES(2,'u2','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	for _, j := range []*indexing.Job{
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobQueued, CreatedAt: "t"},
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobRunning, CreatedAt: "t"},
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobSucceeded, CreatedAt: "t"},
		{OwnerID: 2, Type: indexing.JobScan, State: indexing.JobQueued, CreatedAt: "t"},
		{OwnerID: 1, Type: indexing.JobLemmatize, State: indexing.JobQueued, CreatedAt: "t"},
	} {
		if err := r.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.CountActive(ctx, 1, indexing.JobScan); err != nil || n != 2 {
		t.Fatalf("CountActive(scan, owner 1) = %d (%v), want 2", n, err)
	}
	if n, err := r.CountActive(ctx, 2, indexing.JobScan); err != nil || n != 1 {
		t.Fatalf("CountActive(scan, owner 2) = %d (%v), want 1", n, err)
	}
}

// MarkRunningAsInterrupted covers both running and queued jobs — a queued job
// that never ran has lost its executor just like a running one. Terminal states
// are untouched, and the count is the number of rows affected.
func TestMarkRunningAsInterrupted(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	jobs := []*indexing.Job{
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobQueued, CreatedAt: "t"},
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobRunning, CreatedAt: "t", StartedAt: "s"},
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobSucceeded, CreatedAt: "t"},
		{OwnerID: 1, Type: indexing.JobScan, State: indexing.JobCancelled, CreatedAt: "t"},
	}
	for _, j := range jobs {
		if err := r.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	n, err := r.MarkRunningAsInterrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("affected = %d, want 2 (queued + running)", n)
	}
	for i, j := range jobs {
		got, err := r.Get(ctx, 1, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := indexing.JobInterrupted
		if i >= 2 {
			want = jobs[i].State
		}
		if got.State != want {
			t.Errorf("job %d state = %s, want %s", j.ID, got.State, want)
		}
	}
	// The interrupted jobs are what startup recovery lists to re-queue.
	list, err := r.ListInterrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != jobs[0].ID || list[1].ID != jobs[1].ID {
		t.Fatalf("ListInterrupted = %+v, want jobs %d,%d", list, jobs[0].ID, jobs[1].ID)
	}
	// Running it again finds nothing in flight.
	if n, err := r.MarkRunningAsInterrupted(ctx); err != nil || n != 0 {
		t.Fatalf("second run affected = %d (%v), want 0", n, err)
	}
}

// List pages newest first with the state / type filters and the id < afterID
// cursor; Get isolates by owner and reports ErrNotFound.
func TestJobListAndGet(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	var created []*indexing.Job
	for _, typ := range []string{indexing.JobScan, indexing.JobLemmatize, indexing.JobScan, indexing.JobReindex} {
		j := &indexing.Job{OwnerID: 1, Type: typ, State: indexing.JobQueued, CreatedAt: "t"}
		if err := r.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
		created = append(created, j)
	}
	// Newest first.
	got, err := r.List(ctx, 1, indexing.JobQuery{}, 1<<62, 10)
	if err != nil || len(got) != 4 || got[0].ID != created[3].ID || got[3].ID != created[0].ID {
		t.Fatalf("List = %+v (%v), want 4 newest first", got, err)
	}
	// Type filter keeps insertion order (newest first).
	got, err = r.List(ctx, 1, indexing.JobQuery{Type: indexing.JobScan}, 1<<62, 10)
	if err != nil || len(got) != 2 || got[0].ID != created[2].ID || got[1].ID != created[0].ID {
		t.Fatalf("List(scan) = %+v (%v)", got, err)
	}
	// Cursor: everything older than the third job.
	got, err = r.List(ctx, 1, indexing.JobQuery{}, created[1].ID, 10)
	if err != nil || len(got) != 1 || got[0].ID != created[0].ID {
		t.Fatalf("List(after %d) = %+v (%v), want [%d]", created[1].ID, got, err, created[0].ID)
	}
	// State filter on a state nobody has.
	if got, _ := r.List(ctx, 1, indexing.JobQuery{State: indexing.JobFailed}, 1<<62, 10); len(got) != 0 {
		t.Fatalf("List(failed) = %+v, want none", got)
	}
	// Other owner: nothing by Get; nothing by List either.
	if _, err := r.Get(ctx, 2, created[0].ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner Get = %v, want ErrNotFound", err)
	}
	if got, _ := r.List(ctx, 2, indexing.JobQuery{}, 1<<62, 10); len(got) != 0 {
		t.Fatalf("other owner List = %+v, want none", got)
	}
}

// Update writes state / progress / detail / error / timestamps back and Get
// round-trips the nullable columns (NULL, not empty strings, in the database).
func TestJobUpdateRoundTrip(t *testing.T) {
	r := jobRepoFixture(t)
	ctx := context.Background()
	j := seedJob(t, r)
	if err := j.MarkRunning("2026-01-02T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	p := 0.5
	j.Progress, j.Detail = &p, "half way"
	if err := r.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	got, err := r.Get(ctx, 1, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != indexing.JobRunning || got.Progress == nil || *got.Progress != 0.5 || got.Detail != "half way" {
		t.Fatalf("after Update: %+v", got)
	}
	if err := j.MarkFailed(errors.New("boom"), "2026-01-02T01:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := r.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	got, _ = r.Get(ctx, 1, j.ID)
	if got.State != indexing.JobFailed || got.Error != "boom" || got.FinishedAt != "2026-01-02T01:00:00Z" {
		t.Fatalf("after failure: %+v", got)
	}
	// Clearing progress / detail writes NULL (nullStr / nullFloat), so Get
	// reports nil / "" and not a zero value.
	j.Progress, j.Detail = nil, ""
	if err := r.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	var nullProgress, nullDetail int
	if err := r.db.QueryRow(`SELECT (progress IS NULL), (detail IS NULL) FROM jobs WHERE id=?`, j.ID).Scan(&nullProgress, &nullDetail); err != nil {
		t.Fatal(err)
	}
	if nullProgress != 1 || nullDetail != 1 {
		t.Fatalf("cleared fields must be NULL, got progress NULL=%d detail NULL=%d", nullProgress, nullDetail)
	}
}
