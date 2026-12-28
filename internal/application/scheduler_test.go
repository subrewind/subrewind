// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// memSettingsRepo is an in-memory settings repository (with the defaults filled
// in, same semantics as the sqlite implementation).
type memSettingsRepo struct {
	mu   sync.Mutex
	data map[domain.OwnerID]map[string]string
	// onLoad, when non-nil, is called on every LoadMap (the worker tests use it
	// to simulate "the database state changed during execution").
	onLoad func()
}

func newMemSettingsRepo() *memSettingsRepo {
	return &memSettingsRepo{data: map[domain.OwnerID]map[string]string{}}
}

func (r *memSettingsRepo) LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error) {
	if r.onLoad != nil {
		r.onLoad()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := map[string]string{}
	for k, v := range settings.Defaults {
		m[string(k)] = v
	}
	for k, v := range r.data[owner] {
		m[k] = v
	}
	return m, nil
}

func (r *memSettingsRepo) Put(ctx domain.Context, owner domain.OwnerID, key settings.Key, value string, now string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	own, ok := r.data[owner]
	if !ok {
		own = map[string]string{}
		r.data[owner] = own
	}
	own[string(key)] = value
	return nil
}

// memJobRepo is an in-memory job repository implementing the subset the
// scheduler path uses (Create / CountActive / List). List and ClaimQueued are
// also used by the worker tests through storeJobRepo (which embeds this type).
type memJobRepo struct {
	mu     sync.Mutex
	jobs   []indexing.Job
	nextID int64
}

func (r *memJobRepo) Create(ctx domain.Context, j *indexing.Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	j.ID = r.nextID
	r.jobs = append(r.jobs, *j)
	return nil
}

func (r *memJobRepo) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*indexing.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.jobs {
		if r.jobs[i].ID == id {
			j := r.jobs[i]
			return &j, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memJobRepo) List(ctx domain.Context, owner domain.OwnerID, q indexing.JobQuery, afterID int64, limit int) ([]indexing.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []indexing.Job
	for i := len(r.jobs) - 1; i >= 0; i-- {
		j := r.jobs[i]
		if j.ID >= afterID {
			continue
		}
		if q.State != "" && j.State != q.State {
			continue
		}
		if q.Type != "" && j.Type != q.Type {
			continue
		}
		out = append(out, j)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *memJobRepo) Update(ctx domain.Context, j *indexing.Job) error {
	return nil
}

// ClaimQueued has the same semantics as the sqlite implementation: the "still
// queued" check and the move to running happen under the lock (CAS). The
// scheduler tests never reach it; storeJobRepo (worker tests) embeds it to get
// the real pickup semantics.
func (r *memJobRepo) ClaimQueued(ctx domain.Context, j *indexing.Job) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.jobs {
		if r.jobs[i].ID != j.ID {
			continue
		}
		if r.jobs[i].State != indexing.JobQueued {
			return false, nil
		}
		r.jobs[i].State = indexing.JobRunning
		r.jobs[i].StartedAt = j.StartedAt
		return true, nil
	}
	return false, domain.ErrNotFound
}

func (r *memJobRepo) CountActive(ctx domain.Context, owner domain.OwnerID, jobType string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for _, j := range r.jobs {
		if j.OwnerID == owner && j.Type == jobType &&
			(j.State == indexing.JobQueued || j.State == indexing.JobRunning) {
			n++
		}
	}
	return n, nil
}

func (r *memJobRepo) MarkRunningAsInterrupted(ctx domain.Context) (int64, error) {
	return 0, nil
}

// ListActive / UpdateScopeIfUnchanged have the same semantics as the sqlite
// implementation (the CAS is done under the lock).
func (r *memJobRepo) ListActive(ctx domain.Context, owner domain.OwnerID, types []string) ([]indexing.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []indexing.Job
	for _, j := range r.jobs {
		if j.OwnerID != owner || (j.State != indexing.JobQueued && j.State != indexing.JobRunning) {
			continue
		}
		for _, t := range types {
			if j.Type == t {
				out = append(out, j)
				break
			}
		}
	}
	return out, nil
}

func (r *memJobRepo) UpdateScopeIfUnchanged(ctx domain.Context, id int64, expected, next string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.jobs {
		if r.jobs[i].ID != id {
			continue
		}
		if r.jobs[i].Scope != expected || (r.jobs[i].State != indexing.JobQueued && r.jobs[i].State != indexing.JobRunning) {
			return false, nil
		}
		r.jobs[i].Scope = next
		return true, nil
	}
	return false, nil
}

// counts counts the in-flight jobs per type (for assertions).
func (r *memJobRepo) counts(owner domain.OwnerID) map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int{}
	for _, j := range r.jobs {
		if j.OwnerID == owner && (j.State == indexing.JobQueued || j.State == indexing.JobRunning) {
			out[j.Type]++
		}
	}
	return out
}

// memUserIDLister is an in-memory owner lister.
type memUserIDLister struct {
	mu  sync.Mutex
	ids []int64
}

func (r *memUserIDLister) ListIDs(ctx domain.Context) ([]int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64{}, r.ids...), nil
}

// schedFixture assembles a testable scheduler and its dependencies. The clock is
// the fakeClock shared with the token tests.
type schedFixture struct {
	clock  *fakeClock
	sett   *memSettingsRepo
	jobs   *memJobRepo
	users  *memUserIDLister
	jobSvc *JobService
	sched  *RescanScheduler
	owner  domain.OwnerID
}

func newSchedFixture(t *testing.T) *schedFixture {
	t.Helper()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f := &schedFixture{
		clock: &fakeClock{now: now},
		sett:  newMemSettingsRepo(),
		jobs:  &memJobRepo{},
		users: &memUserIDLister{ids: []int64{1}},
		owner: domain.OwnerID(1),
	}
	f.jobSvc = NewJobService(f.jobs, f.clock, nil)
	f.sched = NewRescanScheduler(f.sett, f.jobSvc, f.users, f.clock)
	return f
}

// setRescan writes the setting directly (bypassing PATCH validation, simulating
// a value read at the repository level).
func (f *schedFixture) setRescan(v string) {
	_ = f.sett.Put(context.Background(), f.owner, settings.KeyScanRescan, v, "now")
}

// queuedScans counts the queued scan jobs created.
func (f *schedFixture) queuedScans() int { return f.jobs.counts(f.owner)["scan"] }

// Interval parsing.
func TestParseRescanInterval(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"off", 0, true},
		{"hourly", time.Hour, true},
		{"daily", 24 * time.Hour, true},
		{"weekly", 7 * 24 * time.Hour, true},
		{"custom:5", 5 * time.Second, true},
		{"custom:3600", time.Hour, true},
		{"custom:86400", 24 * time.Hour, true},
		// The empty string is treated as off (defensive: LoadMap fills defaults,
		// the empty string only appears in dirty data).
		{"", 0, true},
		// Illegal.
		{"never", 0, false},
		{"custom:", 0, false},
		{"custom:0", 0, false},
		{"custom:-5", 0, false},
		{"custom:abc", 0, false},
		{"custom:5x", 0, false},
		{"Custom:5", 0, false},
		{"hourly ", 0, false},
	}
	for _, c := range cases {
		got, ok := ParseRescanInterval(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseRescanInterval(%q) = (%v, %v), want (%v, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// replan / trigger plans.
func TestSchedulerReplanSetsNextFromNow(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:60")
	f.sched.refreshPlans(context.Background())
	want := f.clock.Now().Add(60 * time.Second)
	if got := f.sched.nextTime(f.owner); !got.Equal(want) {
		t.Errorf("next = %v, want %v (the timer restarts from the save time)", got, want)
	}
}

func TestSchedulerOffNeverTriggers(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("off")
	f.sched.refreshPlans(context.Background())
	// Advancing for a long time yields neither a plan nor a job.
	for i := 0; i < 200; i++ {
		f.clock.advance(time.Hour)
		f.sched.check()
	}
	if got := f.sched.nextTime(f.owner); !got.IsZero() {
		t.Errorf("off must leave no plan, got next = %v", got)
	}
	if n := f.queuedScans(); n != 0 {
		t.Errorf("off must never trigger, got %d scan jobs", n)
	}
}

// Firing.
func TestSchedulerFiresWhenIdle(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:10")
	f.sched.refreshPlans(context.Background())

	// Advance 9 seconds: not due yet.
	f.clock.advance(9 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		t.Fatalf("before due, no scan expected, got %d", n)
	}
	// Due: one trigger, empty scope.
	f.clock.advance(1 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 1 {
		t.Fatalf("at due, want 1 scan job, got %d", n)
	}
	// The created job is indeed a queued scan with no scope.
	f.jobs.mu.Lock()
	j := f.jobs.jobs[0]
	f.jobs.mu.Unlock()
	if j.State != indexing.JobQueued || j.Type != indexing.JobScan || j.Scope != "" {
		t.Errorf("created job = %+v, want empty-scope queued scan", j)
	}
	// The next cycle moves to due + interval (no drift with the trigger time).
	want := f.clock.Now().Add(10 * time.Second)
	if got := f.sched.nextTime(f.owner); !got.Equal(want) {
		t.Errorf("next = %v, want %v", got, want)
	}
}

func TestSchedulerSkipsWhenPhaseJobActive(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:10")
	f.sched.refreshPlans(context.Background())

	// Create a running reindex (a phase job).
	_ = f.jobs.Create(context.Background(), &indexing.Job{
		OwnerID: f.owner, Type: indexing.JobReindex, State: indexing.JobRunning,
	})

	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		t.Fatalf("busy must skip, got %d scan jobs", n)
	}
	// A skip also advances: the next cycle is at due + 10s, and once the job
	// is no longer running it fires.
	want := f.clock.Now().Add(10 * time.Second)
	if got := f.sched.nextTime(f.owner); !got.Equal(want) {
		t.Errorf("next = %v, want %v (a skip still advances one cycle)", got, want)
	}
	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		// The running reindex is still there (the fake repo does not advance
		// states).
		t.Fatalf("still busy, expected skip, got %d scan jobs", n)
	}
	// Finish it (succeeded): the next cycle fires.
	f.jobs.mu.Lock()
	f.jobs.jobs[0].State = indexing.JobSucceeded
	f.jobs.mu.Unlock()
	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 1 {
		t.Errorf("idle at next cycle: want 1 scan, got %d", n)
	}
}

func TestSchedulerSkipDoesNotQueueDuplicate(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:10")
	f.sched.refreshPlans(context.Background())
	// A scan is queued (from another source).
	_ = f.jobs.Create(context.Background(), &indexing.Job{
		OwnerID: f.owner, Type: indexing.JobScan, State: indexing.JobQueued,
	})
	// Several consecutive ticks are due and busy: no duplicate (JobService mutex
	// + the plan already advanced).
	for i := 0; i < 5; i++ {
		f.clock.advance(time.Second)
		f.sched.check()
	}
	if n := f.queuedScans(); n != 1 {
		t.Errorf("want exactly 1 scan (the pre-existing one), got %d", n)
	}
}

// Setting changes.
func TestSchedulerSettingChangeRestartsTimer(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:100")
	f.sched.refreshPlans(context.Background())

	// After 40 seconds change the setting to 30 seconds: the timer restarts
	// from "now".
	f.clock.advance(40 * time.Second)
	f.setRescan("custom:30")
	f.sched.refreshPlans(context.Background())

	// 29 more seconds (69 total) does not fire — the old 100s interval is void.
	f.clock.advance(29 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		t.Fatalf("restarted timer must count from change, got %d jobs", n)
	}
	// At 70 seconds (30 after the change) it fires.
	f.clock.advance(1 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 1 {
		t.Fatalf("want 1 job at new interval, got %d", n)
	}
}

func TestSchedulerSettingChangeToOffCancels(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:10")
	f.sched.refreshPlans(context.Background())
	f.clock.advance(5 * time.Second)

	f.setRescan("off")
	f.sched.refreshPlans(context.Background())
	if got := f.sched.nextTime(f.owner); !got.IsZero() {
		t.Errorf("off must cancel plan, got %v", got)
	}
	f.clock.advance(10 * time.Hour)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		t.Errorf("cancelled plan must not fire, got %d jobs", n)
	}
}

// An illegal setting value (dirty data written directly): treated as off.
func TestSchedulerInvalidValueTreatedAsOff(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("garbage")
	f.sched.refreshPlans(context.Background())
	if got := f.sched.nextTime(f.owner); !got.IsZero() {
		t.Errorf("invalid value must be treated as off, got plan %v", got)
	}
}

// Restart semantics: plans live in memory only. A new scheduler (simulating a
// restart) recomputes "startup time + interval" and does not backfill.
func TestSchedulerRestartDoesNotBackfill(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:10")
	f.sched.refreshPlans(context.Background())
	// The first cycle fired once.
	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 1 {
		t.Fatalf("first cycle, want 1 job, got %d", n)
	}
	// "Restart": the new scheduler restarts the timer from the current time.
	restarted := NewRescanScheduler(f.sett, f.jobSvc, f.users, f.clock)
	restarted.refreshPlans(context.Background())
	want := f.clock.Now().Add(10 * time.Second)
	if got := restarted.nextTime(f.owner); !got.Equal(want) {
		t.Errorf("restart next = %v, want %v (startup time + interval, no backfill)", got, want)
	}
	// Advance 9 seconds (the old plan was due in 1): no trigger.
	f.clock.advance(9 * time.Second)
	restarted.check()
	if n := f.queuedScans(); n != 1 {
		t.Errorf("restart must not backfill, jobs = %d", n)
	}
}

// Wake (the SettingsService onChange hook) makes the scheduler replan
// immediately: the change takes effect without waiting for the loop's tick.
func TestSchedulerWakeReplans(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("off")
	f.sched.refreshPlans(context.Background())
	if got := f.sched.nextTime(f.owner); !got.IsZero() {
		t.Fatalf("precondition: off leaves no plan, got %v", got)
	}
	f.setRescan("custom:10")
	// No direct refreshPlans: Wake must be enough.
	f.sched.Wake()
	// The loop is not started in this test, so drain the waker the way loop
	// would: a Wake only enqueues the signal; the replan itself is loop's job.
	// Start the scheduler so the signal is consumed and the plan recomputed.
	f.sched.Start()
	defer f.sched.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !f.sched.nextTime(f.owner).IsZero() {
			break
		}
		time.Sleep(time.Millisecond)
	}
	want := f.clock.Now().Add(10 * time.Second)
	if got := f.sched.nextTime(f.owner); !got.Equal(want) {
		t.Errorf("after Wake next = %v, want %v", got, want)
	}
}

// Several owners.
func TestSchedulerPerOwnerPlans(t *testing.T) {
	f := newSchedFixture(t)
	f.users.ids = []int64{1, 2}
	f.setRescan("custom:10")
	_ = f.sett.Put(context.Background(), domain.OwnerID(2), settings.KeyScanRescan, "custom:100", "now")
	f.sched.refreshPlans(context.Background())

	// Owner 1 is due and fires; owner 2 is not due yet.
	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.jobs.counts(domain.OwnerID(1))["scan"]; n != 1 {
		t.Fatalf("owner 1 want 1 job, got %d", n)
	}
	if n := f.jobs.counts(domain.OwnerID(2))["scan"]; n != 0 {
		t.Fatalf("owner 2 must not fire yet, got %d", n)
	}
}

// Graceful shutdown.
func TestSchedulerStopExitsGoroutine(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:1")
	f.sched.Start()
	// Stop must return within a bounded time (the WaitGroup waits for the
	// goroutine to exit).
	done := make(chan struct{})
	go func() {
		f.sched.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return within 5s: orphan goroutine")
	}
	// A second Stop is safe (idempotent).
	f.sched.Stop()
}

// Stop before Start is a no-op (no nil-channel close panic).
func TestSchedulerStopWithoutStartIsNoop(t *testing.T) {
	f := newSchedFixture(t)
	f.sched.Stop() // must be safe and not block
}

// lemmatize and rebuild-lemma share a mutex group, so the scheduler's "a phase
// job is running" check must count it too: a scheduled rescan let in while
// lemmatize runs would have the rebuild-lemma queued by autoNext after the scan
// rejected by the mutex (only a warn) and the lemma chain would break there.
// It is treated as a phase job on par with rebuild-lemma.
func TestSchedulerSkipsWhenLemmatizeActive(t *testing.T) {
	f := newSchedFixture(t)
	f.setRescan("custom:10")
	f.sched.refreshPlans(context.Background())

	_ = f.jobs.Create(context.Background(), &indexing.Job{
		OwnerID: f.owner, Type: indexing.JobLemmatize, State: indexing.JobRunning,
	})

	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		t.Fatalf("lemmatize running must skip the rescan, got %d scan jobs", n)
	}
	// A queued lemmatize counts as running too: the Worker picks it up right
	// away, no material difference from running.
	f.jobs.mu.Lock()
	f.jobs.jobs[0].State = indexing.JobQueued
	f.jobs.mu.Unlock()
	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 0 {
		t.Fatalf("queued lemmatize must skip the rescan too, got %d scan jobs", n)
	}
	// Once finished the next cycle fires again.
	f.jobs.mu.Lock()
	f.jobs.jobs[0].State = indexing.JobSucceeded
	f.jobs.mu.Unlock()
	f.clock.advance(10 * time.Second)
	f.sched.check()
	if n := f.queuedScans(); n != 1 {
		t.Errorf("idle after lemmatize finished: want 1 scan, got %d", n)
	}
}
