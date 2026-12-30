// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// RescanScheduler is the scheduled rescan scheduler (requirement §4.3.4).
//
// Behaviour (the code comments are the contract):
//   - one scheduler instance per process, keeping a trigger plan per owner
//     (multi-user ready; this version has a single user, but the shape is not a
//     global singleton serving only the first user);
//   - interval semantics: **the timer restarts from the moment the setting is
//     saved** (not aligned to the hour). A setting change takes effect at once:
//     next trigger = save time + new interval; saving off cancels the plan;
//   - after a restart: plans live in memory only and are not persisted; at
//     startup they are recomputed as "startup time + interval", and **missed**
//     occurrences during the downtime are not run;
//   - trigger condition: due, and the owner has no phase job (scan / reindex /
//     rebuild-lemma / lemmatize queued or running). With a job running this
//     occurrence is **skipped** (not queued); the next cycle comes around;
//   - the triggered scan job has an empty scope (all enabled directories) and
//     goes through the full JobService.Create path (mutex check + the runner's
//     autoNext chaining), exactly like the user's manual "scan";
//   - no popups: it only inserts a queued row into the jobs table, which the
//     frontend sees naturally by polling the job list.
type RescanScheduler struct {
	settings settingsRepo
	jobs     *JobService
	users    userIDLister
	clock    domain.Clock
	logger   *slog.Logger

	mu   sync.Mutex
	next map[domain.OwnerID]time.Time // owner → next trigger time

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	waker    chan struct{}
}

// userIDLister is how the scheduler discovers owners (without depending on the
// full user aggregate).
type userIDLister interface {
	ListIDs(ctx domain.Context) ([]int64, error)
}

// NewRescanScheduler: clock is the time source of the trigger plans (tests
// inject a controllable clock).
func NewRescanScheduler(settings settingsRepo, jobs *JobService, users userIDLister, clock domain.Clock) *RescanScheduler {
	return &RescanScheduler{
		settings: settings,
		jobs:     jobs,
		users:    users,
		clock:    clock,
		next:     map[domain.OwnerID]time.Time{},
		waker:    make(chan struct{}, 1),
	}
}

// SetLogger injects the logger (assembly time, before Start).
func (s *RescanScheduler) SetLogger(l *slog.Logger) { s.logger = l }

// Start launches the scheduling loop: it first recomputes every plan (after a
// restart: "startup time + interval"), then checks for due plans periodically.
func (s *RescanScheduler) Start() {
	s.stop = make(chan struct{})
	s.refreshPlans(context.Background())
	s.wg.Add(1)
	go s.loop()
}

// Stop stops and waits for the goroutine to exit (graceful shutdown: no orphan
// goroutine). Idempotent.
func (s *RescanScheduler) Stop() {
	if s.stop == nil {
		return
	}
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

// Wake hints that "settings may have changed": SettingsService calls it after a
// successful save so the plans are recomputed from the new value right away (a
// setting change takes effect immediately). Non-blocking.
func (s *RescanScheduler) Wake() {
	select {
	case s.waker <- struct{}{}:
	default:
	}
}

// tickPeriod is the check granularity of the scheduling loop (the maximum
// delay of a due check).
const tickPeriod = 500 * time.Millisecond

func (s *RescanScheduler) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(tickPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.guard("check", s.check)
		case <-s.waker:
			s.guard("refreshPlans", func() { s.refreshPlans(context.Background()) })
		}
	}
}

// guard runs one scheduler pass and keeps the loop alive through a panic: the
// loop has no owner above it, so an unrecovered panic here would take the whole
// process down. The pass is simply skipped; the next tick comes around.
func (s *RescanScheduler) guard(what string, fn func()) {
	defer func() {
		if p := recover(); p != nil {
			if s.logger != nil {
				s.logger.Error("rescan scheduler pass panicked", "pass", what, "panic", p, "stack", string(debug.Stack()))
			}
		}
	}()
	fn()
}

// refreshPlans recomputes the trigger plans of every owner (startup / setting
// change).
func (s *RescanScheduler) refreshPlans(ctx context.Context) {
	ids, err := s.users.ListIDs(ctx)
	if err != nil {
		s.warn("scheduler: list users failed", "err", err)
		return
	}
	for _, id := range ids {
		s.replan(ctx, domain.OwnerID(id))
	}
}

// replan recomputes one owner's trigger plan: the timer restarts from "now"
// (not aligned to the hour). An illegal interval (including off) removes the
// plan: treated as off, with a warning.
func (s *RescanScheduler) replan(ctx context.Context, owner domain.OwnerID) {
	m, err := s.settings.LoadMap(ctx, owner)
	if err != nil {
		s.warn("scheduler: load settings failed", "owner", int64(owner), "err", err)
		return
	}
	raw := m[string(settings.KeyScanRescan)]
	d, ok := ParseRescanInterval(raw)
	if !ok {
		// The normal path (PATCH validation) never writes an illegal value;
		// this only guards against dirty data written to the database directly.
		s.warn("scheduler: unparseable rescanInterval, treating as off",
			"owner", int64(owner), "value", raw)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d <= 0 {
		delete(s.next, owner)
		return
	}
	s.next[owner] = s.clock.Now().Add(d)
}

// check checks every plan for due on each tick (copies a snapshot; no I/O under
// the lock).
func (s *RescanScheduler) check() {
	s.mu.Lock()
	plans := make(map[domain.OwnerID]time.Time, len(s.next))
	for o, t := range s.next {
		plans[o] = t
	}
	s.mu.Unlock()
	if len(plans) == 0 {
		return
	}
	now := s.clock.Now()
	for owner, due := range plans {
		if now.Before(due) {
			continue
		}
		s.fire(owner, due)
	}
}

// fire is the due moment: idle → trigger one scan; a phase job running → skip
// this occurrence (no queueing). Both outcomes move the next cycle to "original
// due time + interval" (the period does not drift with trigger delay; a skip
// also advances, so a due plan is not re-checked every tick). Before advancing,
// verify the plan was not replaced by replan.
func (s *RescanScheduler) fire(owner domain.OwnerID, due time.Time) {
	ctx := context.Background()

	m, err := s.settings.LoadMap(ctx, owner)
	if err != nil {
		s.warn("scheduler: load settings failed", "owner", int64(owner), "err", err)
		return
	}
	d, ok := ParseRescanInterval(m[string(settings.KeyScanRescan)])
	if !ok || d <= 0 {
		// The setting was changed to off / illegal after the plan took effect:
		// just cancel the plan.
		s.mu.Lock()
		if t, exists := s.next[owner]; exists && t.Equal(due) {
			delete(s.next, owner)
		}
		s.mu.Unlock()
		return
	}
	s.advance(owner, due, d)

	busy, err := s.jobs.PhaseJobActive(ctx, owner)
	if err != nil {
		// A failed query is treated as "skip": better to miss one trigger than
		// to pile up jobs while the state is unknown.
		s.warn("scheduler: phase-job query failed, skip this cycle", "owner", int64(owner), "err", err)
		return
	}
	if busy {
		s.info("scheduler: phase job active, skip this rescan", "owner", int64(owner))
		return
	}
	if _, err := s.jobs.CreateScheduledScan(ctx, owner); err != nil {
		// ErrConflict = a scan happens to be queued/running (the creation
		// path's mutex check as the backstop), same semantics as the busy
		// branch; other errors are logged as warnings.
		s.info("scheduler: scheduled rescan not created", "owner", int64(owner), "err", err)
		return
	}
	s.info("scheduler: scheduled rescan queued", "owner", int64(owner))
}

// advance moves the next cycle to due + interval; a plan replaced by replan (a
// setting change) is left alone.
func (s *RescanScheduler) advance(owner domain.OwnerID, due time.Time, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.next[owner]; ok && t.Equal(due) {
		s.next[owner] = due.Add(d)
	}
}

// nextTime returns the owner's next trigger time (for tests; the zero value
// when there is no plan).
func (s *RescanScheduler) nextTime(owner domain.OwnerID) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next[owner]
}

func (s *RescanScheduler) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

func (s *RescanScheduler) info(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Info(msg, args...)
	}
}

// ParseRescanInterval parses the scan.rescanInterval value into a duration.
//   - off / empty string → (0, true): never triggers (the empty string is a
//     defensive case: LoadMap fills defaults, so it only appears in dirty data);
//   - hourly / daily / weekly → fixed intervals;
//   - custom:<seconds> → the number of seconds (<= 0 is illegal);
//   - anything else → (0, false): illegal (the caller treats it as off and warns).
func ParseRescanInterval(v string) (time.Duration, bool) {
	switch v {
	case "off", "":
		return 0, true
	case "hourly":
		return time.Hour, true
	case "daily":
		return 24 * time.Hour, true
	case "weekly":
		return 7 * 24 * time.Hour, true
	}
	rest, ok := strings.CutPrefix(v, "custom:")
	if !ok {
		return 0, false
	}
	secs, err := strconv.Atoi(rest)
	if err != nil || secs <= 0 {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}
