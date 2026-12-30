// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"errors"
	"net/http"
	"runtime/debug"
)

// internalErrorMessage is the body of a recovered panic and of any unmapped
// error (see writeError). It never carries the panic value: a stack frame or a
// nil-dereference site tells an attacker more about the server than it tells the
// user.
const internalErrorMessage = "internal server error"

// recoverPanics turns a panic in a handler or an inner middleware into a 500 in
// the contract Error body. Without it net/http recovers the panic itself, logs
// one line to stderr and drops the connection — the client sees a truncated
// response with no status and no body, and the server log has neither the
// request nor the stack.
//
// http.ErrAbortHandler is re-panicked: it is net/http's own signal that a
// handler gave up on a connection (typically because the client went away), and
// the server deliberately suppresses the stack trace for it.
func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec)
			}

			s.errorLogger().ErrorContext(r.Context(), "http handler panicked",
				"requestId", requestIDOf(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"panic", rec,
				"stack", string(debug.Stack()),
			)
			// If the handler already wrote bytes the 200 is committed and this
			// WriteHeader is a no-op (net/http logs "superfluous response
			// WriteHeader"); the client then sees a truncated 200, which is still
			// better than a dropped connection. ErrorBody is two strings and
			// cannot fail to encode; the return value is the client disconnecting.
			_ = writeJSON(w, http.StatusInternalServerError, ErrorBody{
				Code:    "internal_error",
				Message: internalErrorMessage,
			})
		}()
		next.ServeHTTP(w, r)
	})
}
