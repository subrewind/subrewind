// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// Status contract of the cancel endpoint (DELETE /jobs/{jobId}):
//   - queued job → 202 + the view is already cancelled;
//   - running job → 202 + the view is still running, the worker finalizes it
//     as cancelled afterwards;
//   - terminal job → 409;
//   - missing job → 404.

// blockingRunner keeps a job in running until its ctx is cancelled.
type blockingRunner struct {
	started chan struct{} // closed on the first Run (the test learns the job reached running)
}

func (r *blockingRunner) Run(ctx context.Context, _ application.JobHandle) error {
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	<-ctx.Done()
	return ctx.Err()
}

// setupCancelTest builds the server, bootstraps a token and swaps the Worker's
// runner for the blocking one (otherwise the real JobRunner would run a scan).
// The Worker is not started: each test decides whether to pick up.
func setupCancelTest(t *testing.T) (*Server, *application.App, string, *blockingRunner) {
	t.Helper()
	s, app := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)
	runner := &blockingRunner{started: make(chan struct{})}
	app.Worker.SetRunner(runner)
	return s, app, token, runner
}

// startWorker starts the Worker and stops it when the test ends.
func startWorker(t *testing.T, app *application.App) {
	t.Helper()
	app.Worker.Start()
	t.Cleanup(app.Worker.Stop)
}

// createJob creates a job and returns its id.
func createJob(t *testing.T, mux chi.Router, token string) int64 {
	t.Helper()
	rec, body := doJSON(t, mux, "POST", "/api/v1/jobs", token, map[string]any{"type": "scan"}, nil, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create job: %d %v", rec.Code, body)
	}
	id, _ := body["id"].(float64)
	if id == 0 {
		t.Fatalf("job id missing: %v", body)
	}
	return int64(id)
}

// waitState polls the job until its state becomes want or the deadline passes.
func waitState(t *testing.T, mux chi.Router, token string, id int64, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var body map[string]any
	for time.Now().Before(deadline) {
		rec, b := doJSON(t, mux, "GET", "/api/v1/jobs/"+strconv.FormatInt(id, 10), token, nil, nil, nil)
		if rec.Code == 200 {
			body = b
			if s, _ := b["state"].(string); s == want {
				return b
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("job %d did not reach state %q in time, last = %v", id, want, body)
	return nil
}

// Cancelling a running job: 202 (not 500), the view is still running, the
// worker is interrupted and finally finalizes the job as cancelled.
func TestCancelRunningJobAccepted(t *testing.T) {
	s, app, token, runner := setupCancelTest(t)
	startWorker(t, app)
	id := createJob(t, s.router, token)

	// Wait for the job to actually reach running (the Worker picks it up after
	// being woken by Create).
	select {
	case <-runner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not start")
	}
	waitState(t, s.router, token, id, "running")

	rec, body := doJSON(t, s.router, "DELETE", "/api/v1/jobs/"+strconv.FormatInt(id, 10), token, nil, nil, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cancel running job must be 202, got %d %v", rec.Code, body)
	}
	if body["error"] != nil {
		t.Fatalf("202 must not carry an error body: %v", body)
	}
	if st, _ := body["state"].(string); st != "running" {
		t.Errorf("view state = %q, want running (finalization happens in the worker)", st)
	}

	// The Worker cancels → the runner exits → execute finalizes as cancelled.
	final := waitState(t, s.router, token, id, "cancelled")
	if final["error"] != nil {
		t.Errorf("cancel is not an error, error = %v", final["error"])
	}
}

// Cancelling a queued job: 202, the view is already cancelled (it has not
// started, no runner to interrupt). The Worker stays stopped, so the job stays
// queued for sure: Create's Wake is a no-op before Start.
func TestCancelQueuedJobAccepted(t *testing.T) {
	s, _, token, _ := setupCancelTest(t)
	id := createJob(t, s.router, token)

	rec, body := doJSON(t, s.router, "DELETE", "/api/v1/jobs/"+strconv.FormatInt(id, 10), token, nil, nil, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cancel queued job must be 202, got %d %v", rec.Code, body)
	}
	if st, _ := body["state"].(string); st != "cancelled" {
		t.Errorf("queued cancel must be immediately cancelled, got %q", st)
	}
	if fa, ok := body["finishedAt"]; !ok || fa == nil {
		t.Errorf("cancelled job must have finishedAt, got %v", body)
	}
}

// Cancelling a terminal job: 409 + an error body.
func TestCancelTerminalJobConflict(t *testing.T) {
	s, _, token, _ := setupCancelTest(t)
	id := createJob(t, s.router, token)
	markJobState(t, s, id, indexing.JobSucceeded)

	rec, body := doJSON(t, s.router, "DELETE", "/api/v1/jobs/"+strconv.FormatInt(id, 10), token, nil, nil, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel terminal job must be 409, got %d %v", rec.Code, body)
	}
	if body["code"] != "conflict" {
		t.Errorf("error code = %v, want conflict", body["code"])
	}
}

// A missing job: 404.
func TestCancelMissingJobNotFound(t *testing.T) {
	s, _, token, _ := setupCancelTest(t)
	rec, _ := doJSON(t, s.router, "DELETE", "/api/v1/jobs/999999", token, nil, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cancel missing job must be 404, got %d", rec.Code)
	}
}

// markJobState sets the job's state in the database directly (bypassing the
// state machine; test fixture only).
func markJobState(t *testing.T, s *Server, id int64, state indexing.JobState) {
	t.Helper()
	j, err := s.app.Jobs.Get(context.Background(), 1, id)
	if err != nil {
		t.Fatal(err)
	}
	j.State = state
	j.FinishedAt = "2026-01-01T00:00:00Z"
	if err := s.app.Repos.Jobs.Update(context.Background(), j); err != nil {
		t.Fatal(err)
	}
}
