// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"log/slog"
	"net/http"
	"time"
)

// LogRequests wraps next with the access log; see logRequests for what is logged
// at which level. It is applied by the caller outside the chi router (cmd), so
// it covers the whole mux exactly as a net/http middleware would.
func (s *Server) LogRequests(next http.Handler) http.Handler { return s.logRequests(next) }

// logRequests is the access log. Successful requests are a Debug event: they are
// a volume record, useful only while tracing a specific call. A 4xx is Info — it
// is the client's doing (bad input, expired token, wrong path) and the only
// trace of a misbehaving client, so it must be visible at the default level. A
// 5xx is left to writeError / recoverPanics, which already log it with the cause
// at Error level; a second access-log line would only repeat the status without
// it, so here it stays Debug like a success.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		level := slog.LevelDebug
		if rec.status >= http.StatusBadRequest && rec.status < http.StatusInternalServerError {
			level = slog.LevelInfo
		}
		s.errorLogger().Log(r.Context(), level, "http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"elapsed", time.Since(start).String(),
		)
	})
}

// statusRecorder captures the status code a handler wrote, so the access log can
// report it. Everything else is passed through untouched. A handler that writes
// no status at all has answered 200, which is what net/http sends.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Flush and Unwrap keep the optional interfaces net/http and chi look for: a
// streaming handler's Flush must reach the real writer, and ResponseController
// needs Unwrap to find Hijacker / FlushError / CloseNotify beneath.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
