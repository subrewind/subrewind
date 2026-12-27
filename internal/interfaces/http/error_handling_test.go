// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain"
)

// captureLogger returns a Server logger writing text lines into the returned
// buffer, at the lowest level so Debug events are recorded too (the tests assert
// on the level each event was emitted at).
func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return slog.New(h), &buf
}

// TestRecoverPanicsWritesContractBody: a panicking handler must answer 500 in the
// Error body rather than dropping the connection (net/http's default), and the
// panic value must stay out of the body while reaching the log with a stack.
func TestRecoverPanicsWritesContractBody(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	mux := chi.NewRouter()
	s.Register(mux)
	mux.Get("/boom", func(http.ResponseWriter, *http.Request) {
		panic("secret: nil map write at /srv/subrewind/internal/db.go:42")
	})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v; body: %s", err, rec.Body.String())
	}
	if body["code"] != "internal_error" {
		t.Errorf("code = %q, want internal_error", body["code"])
	}
	if body["message"] != internalErrorMessage {
		t.Errorf("message = %q, want the fixed %q", body["message"], internalErrorMessage)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("panic value leaked into the response body: %s", rec.Body.String())
	}

	out := buf.String()
	if !strings.Contains(out, "http handler panicked") {
		t.Errorf("panic not logged; log: %s", out)
	}
	if !strings.Contains(out, "secret: nil map") {
		t.Errorf("panic value missing from the log (it is the only place it belongs); log: %s", out)
	}
	if !strings.Contains(out, "TestRecoverPanicsWritesContractBody") {
		t.Errorf("stack missing from the panic log; log: %s", out)
	}
	if !strings.Contains(out, "path=/boom") {
		t.Errorf("request path missing from the panic log; log: %s", out)
	}
}

// TestRecoverPanicsKeepsCORSHeaders: the recover middleware sits inside CORS, so
// a browser on an allowed origin can still read the 500 body.
func TestRecoverPanicsKeepsCORSHeaders(t *testing.T) {
	s := &Server{cors: newCORS([]string{"http://example.com"})}
	mux := chi.NewRouter()
	s.Register(mux)
	mux.Get("/boom", func(http.ResponseWriter, *http.Request) { panic("boom") })

	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://example.com" {
		t.Errorf("CORS header missing on recovered panic: Access-Control-Allow-Origin = %q", got)
	}
}

// TestRecoverPanicsRethrowsErrAbortHandler: http.ErrAbortHandler is net/http's
// own "give up on this connection" signal; swallowing it would turn a routine
// client disconnect into a logged 500.
func TestRecoverPanicsRethrowsErrAbortHandler(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.recoverPanics(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	defer func() {
		rec := recover()
		if rec != http.ErrAbortHandler {
			t.Errorf("ErrAbortHandler was swallowed: recovered %v", rec)
		}
		if strings.Contains(buf.String(), "panicked") {
			t.Errorf("ErrAbortHandler must not be logged as a panic; log: %s", buf.String())
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}

// TestWriteErrorInternalHidesCauseAndLogs: an unmapped error answers the fixed
// message, never err.Error(), and the cause goes to the log at Error level.
func TestWriteErrorInternalHidesCauseAndLogs(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	cause := errors.New("sql: no such table: users (path=/data/subrewind.db)")

	rec := httptest.NewRecorder()
	s.writeError(rec, httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil), cause)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["message"] != internalErrorMessage {
		t.Errorf("message = %q, want the fixed %q (the cause must not leak)", body["message"], internalErrorMessage)
	}
	if strings.Contains(rec.Body.String(), "no such table") {
		t.Errorf("internal error text leaked into the body: %s", rec.Body.String())
	}

	out := buf.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "http request failed") {
		t.Errorf("500 not logged at ERROR; log: %s", out)
	}
	for _, want := range []string{"no such table", "path=/api/v1/settings", "method=GET"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the 500 log; log: %s", want, out)
		}
	}
}

// TestWriteErrorClientErrorsNotLogged: a 4xx is the client's doing and leaves no
// error-level trace — otherwise a scanner hitting 404s would flood the log.
func TestWriteErrorClientErrorsNotLogged(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}

	rec := httptest.NewRecorder()
	s.writeError(rec, httptest.NewRequest(http.MethodGet, "/api/v1/themes/abc", nil), domain.ErrNotFound)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	// Domain errors keep their own message: it is meaningful to the client.
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["message"] != "not found" || body["code"] != "not_found" {
		t.Errorf("4xx body = %v, want the domain message kept", body)
	}
	if buf.Len() != 0 {
		t.Errorf("a 4xx must not be logged; log: %s", buf.String())
	}
}

// TestWriteErrorWithoutLoggerIsSilent: a Server with no logger (tests, zero-value
// wiring) must not fall back to the default stderr handler.
func TestWriteErrorWithoutLoggerIsSilent(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.writeError(rec, httptest.NewRequest(http.MethodGet, "/", nil), errors.New("boom"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

// TestAccessLogLevelByStatus: 4xx at Info (visible at the default level), 2xx and
// 5xx at Debug (5xx is already logged with its cause by writeError).
func TestAccessLogLevelByStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   string
	}{
		{"success stays debug", http.StatusOK, "level=DEBUG"},
		{"redirect stays debug", http.StatusFound, "level=DEBUG"},
		{"client error is info", http.StatusNotFound, "level=INFO"},
		{"server error stays debug (logged elsewhere)", http.StatusInternalServerError, "level=DEBUG"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			s := &Server{logger: logger}
			h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))

			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))

			out := buf.String()
			if !strings.Contains(out, tc.want) {
				t.Errorf("access log level: want %q in %q", tc.want, out)
			}
			if !strings.Contains(out, "status="+strconv.Itoa(tc.status)) {
				t.Errorf("status missing from the access log: %q", out)
			}
		})
	}
}

// TestAccessLogDefaultStatusIs200: a handler that writes a body without an
// explicit WriteHeader has answered 200.
func TestAccessLogDefaultStatusIs200(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	if !strings.Contains(buf.String(), "status=200") {
		t.Errorf("implicit 200 not captured; log: %s", buf.String())
	}
}

// TestStatusRecorderPassesFlushThrough: wrapping the ResponseWriter must not hide
// http.Flusher from a streaming handler.
func TestStatusRecorderPassesFlushThrough(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &statusRecorder{ResponseWriter: rec, status: http.StatusOK}
	f, ok := interface{}(w).(http.Flusher)
	if !ok {
		t.Fatal("statusRecorder is not an http.Flusher")
	}
	f.Flush()
	if !rec.Flushed {
		t.Error("Flush did not reach the underlying writer")
	}
}

// TestWrapAnswersReturnedError: a handler reports failure by returning the error;
// wrap is what turns it into the contract body, so the handler itself never
// writes an error response.
func TestWrapAnswersReturnedError(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.wrap(func(http.ResponseWriter, *http.Request) error {
		return domain.ErrConflict
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/themes", nil))

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if body["code"] != "conflict" || len(body) != 2 {
		t.Errorf("body = %v, want exactly {code:conflict,message}", body)
	}
	if buf.Len() != 0 {
		t.Errorf("a 409 must not be logged; log: %s", buf.String())
	}
}

// TestWrapLeavesNilAlone: a handler that wrote its own response returns nil and
// wrap must not touch what it wrote (no second status, no body appended).
func TestWrapLeavesNilAlone(t *testing.T) {
	s := &Server{}
	h := s.wrap(func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("RIFF"))
		return nil
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))

	if rec.Code != http.StatusCreated || rec.Body.String() != "RIFF" {
		t.Errorf("nil-returning handler's response was altered: status %d, body %q", rec.Code, rec.Body.String())
	}
}

// TestWriteJSONUnencodableAnswers500: writeJSON encodes before writing, so a value
// that cannot be encoded reaches the client as a 500 with a body rather than a
// committed 200 with a truncated one.
func TestWriteJSONUnencodableAnswers500(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.wrap(func(w http.ResponseWriter, _ *http.Request) error {
		return writeJSON(w, http.StatusOK, map[string]any{"nan": math.NaN()})
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 for an unencodable body; body: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v; body: %s", err, rec.Body.String())
	}
	if body["code"] != "internal_error" || body["message"] != internalErrorMessage {
		t.Errorf("body = %v, want the fixed internal_error answer", body)
	}
	if !strings.Contains(buf.String(), "encode response") {
		t.Errorf("encoding failure not logged with its cause; log: %s", buf.String())
	}
}

// TestRouteLevelHandlersGoThroughWrap: NotFound / MethodNotAllowed are wrapped
// handlers too, so a route-level miss still gets the contract body.
func TestRouteLevelHandlersGoThroughWrap(t *testing.T) {
	s := &Server{}
	mux := chi.NewRouter()
	s.Register(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "not_found" || body["message"] != "route not found" {
		t.Errorf("route-level 404 body = %v, want the fixed route-not-found wording", body)
	}
}

// TestAuthMiddlewareUsesServerErrorMapping: the auth middleware has no Server at
// hand, so Register injects the mapping; a rejection must come out in the
// contract Error body exactly as a handler error would.
func TestAuthMiddlewareUsesServerErrorMapping(t *testing.T) {
	logger, buf := captureLogger()
	s, _ := newTestServer(t)
	s.SetLogger(logger)

	rec, body := doJSON(t, s.router, http.MethodGet, "/api/v1/settings", "", nil, nil, nil)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if body["code"] != "unauthorized" || len(body) != 2 {
		t.Errorf("auth rejection body = %v, want exactly {code:unauthorized,message}", body)
	}
	if buf.Len() != 0 {
		t.Errorf("a 401 must not be logged; log: %s", buf.String())
	}
}
