// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/grammar"
	"github.com/subrewind/subrewind/internal/domain/tts"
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

// TestAccessLogLevelByStatus: every request is logged at Info, whatever the
// status. A 2xx at Debug would be invisible at the default level — and a
// successful call is exactly what an operator is asked about. A 5xx is Info too:
// the access line carries status and elapsed, writeError adds the cause.
func TestAccessLogLevelByStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{"success", http.StatusOK},
		{"redirect", http.StatusFound},
		{"client error", http.StatusNotFound},
		{"server error", http.StatusInternalServerError},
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
			if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "msg=http") {
				t.Errorf("access log must be Info with msg=http: %q", out)
			}
			if !strings.Contains(out, "status="+strconv.Itoa(tc.status)) {
				t.Errorf("status missing from the access log: %q", out)
			}
			for _, want := range []string{"method=GET", "path=/x", "elapsedMs="} {
				if !strings.Contains(out, want) {
					t.Errorf("%q missing from the access log: %q", want, out)
				}
			}
		})
	}
}

// TestAccessLogVisibleAtDefaultLevel: the production logger runs at Info; a
// successful request must show up there without SUBREWIND_LOG_LEVEL=debug.
func TestAccessLogVisibleAtDefaultLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))

	if !strings.Contains(buf.String(), "level=INFO msg=http") {
		t.Errorf("2xx access log missing at the Info level: %q", buf.String())
	}
}

// TestWriteErrorGatewayErrorsLoggedAtWarn: 502/503/504 are logged at Warn with
// the code, the method, the path and the cause. Before, only a 500 was logged,
// so an upstream failure left no trace of why — the access log showed the
// status and nothing else.
func TestWriteErrorGatewayErrorsLoggedAtWarn(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"503 unavailable", application.ErrLanguageServiceUnavailable, "language_service_unavailable"},
		{"502 upstream status", &grammar.UpstreamError{StatusCode: 404, Detail: "no such image"}, "language_upstream_error"},
		{"504 upstream timeout", &grammar.UpstreamUnreachableError{Err: context.DeadlineExceeded}, "language_upstream_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			s := &Server{logger: logger}

			rec := httptest.NewRecorder()
			s.writeError(rec, httptest.NewRequest(http.MethodPost, "/api/v1/grammar/parse", nil), tc.err)

			if rec.Code < 500 || rec.Code == 500 {
				t.Fatalf("status = %d, want a non-500 5xx", rec.Code)
			}
			out := buf.String()
			for _, want := range []string{"level=WARN", "http request failed", "code=" + tc.code, "method=POST", "path=/api/v1/grammar/parse"} {
				if !strings.Contains(out, want) {
					t.Errorf("%q missing from the 5xx log; log: %s", want, out)
				}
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

// TestAccessLogRecordsTheWholeExchange: the line carries what was sent and what
// came back — query, headers, request body, status, response headers, response
// body — and the request id that ties it to the 5xx / panic lines. The handler
// must still see the complete request body the access log read.
func TestAccessLogRecordsTheWholeExchange(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("handler could not read the body: %v", err)
		}
		if string(body) != "request-body" {
			t.Errorf("handler read %q, want the original request body", body)
		}
		w.Header().Set("X-TTS-Cached", "false")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("answer-body"))
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/grammar/parse?q=hello", strings.NewReader("request-body"))
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	out := buf.String()
	for _, want := range []string{
		"method=POST", "path=/api/v1/grammar/parse", `query="q=hello"`,
		"reqBody=request-body", "status=201", "respBody=answer-body",
		"reqHeaders=", "respHeaders=", "elapsedMs=", "requestId=",
		"Content-Type:application/json", "X-Tts-Cached:false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the access log: %q", want, out)
		}
	}
	if strings.Contains(out, "secret-token") {
		t.Errorf("credential leaked into the access log: %q", out)
	}
	if !strings.Contains(out, "[redacted]") {
		t.Errorf("the Authorization header must appear as [redacted]; log: %q", out)
	}
	if rec.Header().Get(requestIDHeader) == "" {
		t.Errorf("the request id must be returned in the %s header", requestIDHeader)
	}
}

// TestAccessLogSkipsMediaPaths: media data endpoints are not business calls —
// an HLS player fetches a segment every few seconds and their bodies are video,
// so logging them would bury the calls an operator is asked about. The play
// ticket is a business call (JSON, once per session) and stays in the log.
func TestAccessLogSkipsMediaPaths(t *testing.T) {
	media := []string{
		"/api/v1/videos/12/stream",
		"/api/v1/videos/12/play/sess-1/index.m3u8",
		"/api/v1/videos/12/play/sess-1/init.mp4",
		"/api/v1/videos/12/play/sess-1/seg_7.m4s",
		"/api/v1/extension/download",
	}
	for _, path := range media {
		t.Run(path, func(t *testing.T) {
			logger, buf := captureLogger()
			s := &Server{logger: logger}
			h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("media bytes"))
			}))

			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))

			if buf.Len() != 0 {
				t.Errorf("media path must not be logged; log: %s", buf.String())
			}
		})
	}

	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"mode":"original"}`))
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/videos/12/play", nil))
	if !strings.Contains(buf.String(), "path=/api/v1/videos/12/play") {
		t.Errorf("the play ticket is a business call and must be logged; log: %s", buf.String())
	}
}

// TestWriteError5xxNamesTheSystemNotTheCause: a 5xx body says which system
// failed and how, never what the failure was. The upstream's own text (its
// status code and body snippet) is a detail for the log; a client that can read
// it learns about the server's dependencies without being able to act on them.
func TestWriteError5xxNamesTheSystemNotTheCause(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		code    string
		message string
		secret  string
	}{
		{
			"language upstream answered an error",
			&grammar.UpstreamError{StatusCode: 404, Detail: "no such image"},
			"language_upstream_error", "language service returned an error", "no such image",
		},
		{
			"language upstream timed out",
			&grammar.UpstreamUnreachableError{Err: context.DeadlineExceeded},
			"language_upstream_timeout", "language service timed out", "deadline exceeded",
		},
		{
			"tts upstream answered an error",
			&tts.UpstreamError{StatusCode: 500, Detail: "Traceback: voice not found"},
			"tts_upstream_error", "tts service returned an error", "voice not found",
		},
		{
			"built-in language service is down",
			application.ErrLanguageServiceUnavailable,
			"language_service_unavailable", "language service is unavailable", "language service unavailable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			s := &Server{logger: logger}

			rec := httptest.NewRecorder()
			s.writeError(rec, httptest.NewRequest(http.MethodPost, "/api/v1/grammar/parse", nil), tc.err)

			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not JSON: %v; body: %s", err, rec.Body.String())
			}
			if body["code"] != tc.code || body["message"] != tc.message {
				t.Errorf("body = %v, want code %q and message %q", body, tc.code, tc.message)
			}
			if strings.Contains(rec.Body.String(), tc.secret) {
				t.Errorf("the cause leaked into the body: %s", rec.Body.String())
			}
			// The log is where the cause belongs.
			if !strings.Contains(buf.String(), tc.secret) {
				t.Errorf("the cause is missing from the log; log: %s", buf.String())
			}
		})
	}
}

// TestRequestIDTiesTheLinesTogether: a failing request writes two lines (the
// cause and the access record) and the id must be in both, or the two can only
// be matched by guessing from the timestamps.
func TestRequestIDTiesTheLinesTogether(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(s.wrap(func(http.ResponseWriter, *http.Request) error {
		return errors.New("sql: no such table: users")
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil))

	out := buf.String()
	if strings.Count(out, "requestId=") != 2 {
		t.Fatalf("want the request id in both the error line and the access line; log: %s", out)
	}
	var id string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if i := strings.Index(line, "requestId="); i >= 0 {
			got := line[i+len("requestId="):]
			if j := strings.IndexByte(got, ' '); j >= 0 {
				got = got[:j]
			}
			if id == "" {
				id = got
			} else if got != id {
				t.Errorf("two different request ids in one request: %q and %q", id, got)
			}
		}
	}
	if id == "" {
		t.Error("no request id found")
	}
}

// TestAccessLogKeepsTheWholeRequestBodyForTheHandler: the log keeps a 64 KiB
// prefix, the handler must still receive every byte. Replaying a shortened
// prefix would drop the byte past the limit and shift everything after it — a
// capture upload past 64 KiB would then fail to parse with a 422.
func TestAccessLogKeepsTheWholeRequestBodyForTheHandler(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	body := strings.Repeat("a", maxLoggedBodyBytes) + "TAIL"
	var got string
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("handler could not read the body: %v", err)
		}
		got = string(b)
		w.WriteHeader(http.StatusOK)
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/online-videos/captures", strings.NewReader(body)))

	if got != body {
		t.Fatalf("handler read %d bytes, want %d — the prefix replay dropped bytes", len(got), len(body))
	}
	if !strings.Contains(buf.String(), "reqBodyTruncated=true") {
		t.Errorf("a truncated request body must be flagged; log: %s", buf.String())
	}
}

// TestAccessLogRedactsCredentialsInBodies: a login writes the password into the
// request and the issued JWT into the response; neither may reach a log file
// that stays on disk for a week. The field names stay — "the request carried no
// password" is a different problem from "the password was wrong".
func TestAccessLogRedactsCredentialsInBodies(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accessToken":"jwt-value","expiresAt":"2026-12-30T00:00:00Z"}`))
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tokens", strings.NewReader(`{"username":"admin","password":"hunter2"}`))
	h.ServeHTTP(httptest.NewRecorder(), req)

	out := buf.String()
	for _, secret := range []string{"hunter2", "jwt-value"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q leaked into the access log: %s", secret, out)
		}
	}
	if n := strings.Count(out, "[redacted]"); n < 2 {
		t.Errorf("want the password and the token redacted, got %d redactions; log: %s", n, out)
	}
	if !strings.Contains(out, "password") || !strings.Contains(out, "accessToken") {
		t.Errorf("field names must stay visible; log: %s", out)
	}
}

// TestAccessLogClientIPIgnoresForgedXForwardedFor: behind a trusted proxy the
// client address is the rightmost entry that proxy did not write. Reading the
// leftmost one would log whatever the client put in the header.
func TestAccessLogClientIPIgnoresForgedXForwardedFor(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger, auth: NewAuthenticator(nil, "auto", []string{"10.0.0.0/8"}, 0)}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	req.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if !strings.Contains(buf.String(), "remote=203.0.113.9") {
		t.Errorf("the forged entry must be ignored; log: %s", buf.String())
	}

	// An untrusted peer gets its header ignored altogether.
	buf.Reset()
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
	req2.RemoteAddr = "198.51.100.7:1234"
	req2.Header.Set("X-Forwarded-For", "6.6.6.6")
	h.ServeHTTP(httptest.NewRecorder(), req2)

	if !strings.Contains(buf.String(), "remote=198.51.100.7") {
		t.Errorf("an untrusted peer's X-Forwarded-For must be ignored; log: %s", buf.String())
	}
}

// TestAccessLogSkipsBinaryResponseBody: the speech endpoint is a business call
// whose answer is audio. Its status, headers and timing belong in the log, 64
// KiB of PCM does not.
func TestAccessLogSkipsBinaryResponseBody(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write([]byte("RIFF....WAVE"))
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/tts/speech", nil))

	out := buf.String()
	if !strings.Contains(out, "path=/api/v1/tts/speech") || !strings.Contains(out, "status=200") {
		t.Errorf("the call itself must be logged; log: %s", out)
	}
	if strings.Contains(out, "RIFF") {
		t.Errorf("the audio body must not be logged; log: %s", out)
	}
}

// TestAccessLogRecordsAbortedRequests: a handler that gives up on the connection
// (http.ErrAbortHandler, re-panicked by recoverPanics) never sends a status, but
// the request must still leave a line — otherwise it vanishes from the log.
func TestAccessLogRecordsAbortedRequests(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	func() {
		defer func() { _ = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/videos", nil))
	}()

	if !strings.Contains(buf.String(), "aborted=true") {
		t.Errorf("an aborted request must be recorded; log: %s", buf.String())
	}
}

// TestStatusRecorderKeepsTheFirstStatus: a second WriteHeader is a no-op for
// net/http, so the access line must report the status the client actually got.
func TestStatusRecorderKeepsTheFirstStatus(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.WriteHeader(http.StatusInternalServerError)
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/themes", nil))

	if !strings.Contains(buf.String(), "status=201") {
		t.Errorf("the first status must be the one logged; log: %s", buf.String())
	}
}
