// SPDX-License-Identifier: AGPL-3.0-only

// Package httpx is the interfaces layer: routing, handlers, DTOs, auth and CSRF
// middleware, and error mapping.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/backup"
	"github.com/subrewind/subrewind/internal/domain/grammar"
	"github.com/subrewind/subrewind/internal/domain/tts"
)

// ErrorBody is the uniform error body {"code","message"}; success or failure of
// a request is expressed by the HTTP status code.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// errPayloadTooLarge reports a request body over the interface layer's own
// limit (8 MB for a capture). It is an interface-layer fact, not a domain
// error: the limit exists to protect the server and no use case ever sees an
// oversized body, so the sentinel lives here and not in domain / application.
var errPayloadTooLarge = errors.New("payload too large")

// writeError maps a domain / use case error to a status code and error body.
//
// Specific errors are matched first (they all specialize the generic domain
// errors, so errors.Is still matches domain.ErrConflict and friends), then the
// generic mapping applies — in the reverse order the generic branch would always
// win and the specific code would never be sent.
//
//	ErrTooManyStreams             → 503 too_many_streams (+ Retry-After: 5)
//	ErrUnsupportedCapabilities    → 422 unsupported_capabilities
//	ErrLanguageServiceUnavailable → 503 language_service_unavailable (built-in subprocess only; restart recovers)
//	Language upstream timeout     → 504 language_upstream_timeout (external service, language.url)
//	*grammar.UpstreamError etc.   → 502 language_upstream_error (external service, language.url)
//	tts.ErrNotConfigured          → 422 tts_not_configured
//	TTS upstream timeout          → 504 tts_upstream_timeout
//	*tts.UpstreamError            → 502 tts_upstream_error
//	ErrOnlineSubtitleExists       → 409 online_subtitle_exists
//	ErrUnsupportedPageURL         → 422 unsupported_page_url
//	ErrUnsupportedSubtitleFormat  → 422 unsupported_subtitle_format
//	ErrSubtitleParseFailed        → 422 subtitle_parse_failed
//	backup.ErrRestorePending      → 409 restore_pending
//	backup.ErrRestoreBusy         → 409 restore_busy
//	backup.ErrBackupSchemaTooNew  → 422 backup_schema_too_new
//	backup.ErrInvalidBackup       → 422 invalid_backup
//	backup.ErrBackupCorrupt       → 422 backup_corrupt
//	errPayloadTooLarge            → 413 payload_too_large
//	domain.ErrNotFound            → 404 not_found
//	domain.ErrConflict            → 409 conflict
//	domain.ErrInvalid             → 422 validation_failed
//	domain.ErrForbidden           → 403 forbidden
//	domain.ErrUnauthorized        → 401 unauthorized
//	domain.ErrUnsupported         → 422 unsupported
//	anything else                 → 500 internal_error
//
// Every 5xx is logged with the request that caused it: the access-log line
// carries the exchange but not the cause, so the cause would otherwise be lost.
// A 500 is Error (a server fault the operator must look at); the other 5xx
// (502/503/504, upstream and availability errors) are Warn. Both carry the
// request id the access log assigned, which is what ties the lines together.
//
// No 5xx body repeats err.Error(). A 500 answers the fixed
// internalErrorMessage: the cause is an internal one (SQL error, nil map, a
// wrapped path) and would tell the client more about the server than it can act
// on. A 502/503/504 answers serverErrorMessage — which system failed and how
// (unavailable, timed out, answered with an error), not what the failure was:
// the user acts on "the language service is down", while "language upstream
// returned 404: <512 bytes of the upstream's body>" is a detail for the log,
// where it cannot be used to probe the server's dependencies. The error itself
// still travels to the log in full, so nothing is lost by not sending it.
//
// 4xx keeps the error's own message (the caller has to know what to fix) and is
// not logged here at all — the access log already has it at Info.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	code, status := "internal_error", http.StatusInternalServerError
	switch {
	case errors.Is(err, application.ErrTooManyStreams):
		code, status = "too_many_streams", http.StatusServiceUnavailable
		// The cap is a concurrency limit, not a failure: the caller may retry
		// once a session frees up.
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, application.ErrUnsupportedCapabilities):
		code, status = "unsupported_capabilities", http.StatusUnprocessableEntity
	case errors.Is(err, application.ErrLanguageServiceUnavailable):
		code, status = "language_service_unavailable", http.StatusServiceUnavailable
	// The external language service (language.url). Timeout first: like the TTS
	// branches below, a timeout is also "unreachable" and 504 is the more
	// accurate answer. These two must stay ahead of the generic branches.
	case isLanguageUpstreamTimeout(err):
		code, status = "language_upstream_timeout", http.StatusGatewayTimeout
	case isLanguageUpstreamError(err):
		code, status = "language_upstream_error", http.StatusBadGateway
	case errors.Is(err, tts.ErrNotConfigured):
		code, status = "tts_not_configured", http.StatusUnprocessableEntity
	case isTTSUpstreamTimeout(err):
		code, status = "tts_upstream_timeout", http.StatusGatewayTimeout
	case isTTSUpstreamError(err):
		code, status = "tts_upstream_error", http.StatusBadGateway
	// The capture-specific sentinels carry their own codes (the extension
	// tells "already captured, ask the user whether to overwrite" and
	// "unrecognised page, this is not a video page" apart by them), so they
	// must be matched before the generic branches below. They are not
	// aliases of the generic domain errors, so the order is what keeps the
	// specific code from being swallowed by a generic one.
	case errors.Is(err, application.ErrOnlineSubtitleExists):
		code, status = "online_subtitle_exists", http.StatusConflict
	case errors.Is(err, application.ErrUnsupportedPageURL):
		code, status = "unsupported_page_url", http.StatusUnprocessableEntity
	case errors.Is(err, application.ErrUnsupportedSubtitleFormat):
		code, status = "unsupported_subtitle_format", http.StatusUnprocessableEntity
	case errors.Is(err, application.ErrSubtitleParseFailed):
		code, status = "subtitle_parse_failed", http.StatusUnprocessableEntity
	// The directory picker's own deadline on a listing (a hung network volume);
	// not an upstream, but the same "it did not answer" meaning as 504 below.
	case errors.Is(err, application.ErrBrowseTimeout):
		code, status = "browse_timeout", http.StatusGatewayTimeout
	// Backup / restore carry their own codes so the client can tell "wait for
	// the job" (restore_busy) from "a restore is already on its way"
	// (restore_pending) from "this archive is not one of ours" (invalid_backup)
	// from "it is ours but broken" (backup_corrupt) from "written by a newer
	// server" (backup_schema_too_new). None is an alias of a generic domain
	// error, so they are matched by identity ahead of the generic branches.
	case errors.Is(err, backup.ErrRestorePending):
		code, status = "restore_pending", http.StatusConflict
	case errors.Is(err, backup.ErrRestoreBusy):
		code, status = "restore_busy", http.StatusConflict
	case errors.Is(err, backup.ErrBackupSchemaTooNew):
		code, status = "backup_schema_too_new", http.StatusUnprocessableEntity
	case errors.Is(err, backup.ErrInvalidBackup):
		code, status = "invalid_backup", http.StatusUnprocessableEntity
	case errors.Is(err, backup.ErrBackupCorrupt):
		code, status = "backup_corrupt", http.StatusUnprocessableEntity
	case errors.Is(err, errPayloadTooLarge):
		code, status = "payload_too_large", http.StatusRequestEntityTooLarge
	case errors.Is(err, domain.ErrNotFound):
		code, status = "not_found", http.StatusNotFound
	case errors.Is(err, domain.ErrConflict):
		code, status = "conflict", http.StatusConflict
	case errors.Is(err, domain.ErrInvalid):
		code, status = "validation_failed", http.StatusUnprocessableEntity
	case errors.Is(err, domain.ErrForbidden):
		code, status = "forbidden", http.StatusForbidden
	case errors.Is(err, domain.ErrUnauthorized):
		code, status = "unauthorized", http.StatusUnauthorized
	case errors.Is(err, domain.ErrUnsupported):
		code, status = "unsupported", http.StatusUnprocessableEntity
	}
	message := err.Error()
	switch {
	case status == http.StatusInternalServerError:
		s.errorLogger().ErrorContext(r.Context(), "http request failed",
			"requestId", requestIDOf(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"code", code,
			"status", status,
			"err", err,
		)
		message = internalErrorMessage
	case status >= http.StatusInternalServerError:
		s.errorLogger().WarnContext(r.Context(), "http request failed",
			"requestId", requestIDOf(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"code", code,
			"status", status,
			"err", err,
		)
		message = serverErrorMessage(code)
	}
	_ = writeJSON(w, status, ErrorBody{Code: code, Message: message})
}

// serverErrorMessage is the client-facing text of a 5xx answer: which system
// failed and how, in the words of the contract. It names the dependency (the
// language service, the TTS service, this server's playback sessions) and the
// kind of failure, because that is what the user can act on — and nothing
// else, because the rest is the log's job (see writeError).
func serverErrorMessage(code string) string {
	switch code {
	case "too_many_streams":
		return "too many concurrent streams; retry later"
	case "language_service_unavailable":
		return "language service is unavailable"
	case "language_upstream_timeout":
		return "language service timed out"
	case "language_upstream_error":
		return "language service returned an error"
	case "tts_upstream_timeout":
		return "tts service timed out"
	case "tts_upstream_error":
		return "tts service returned an error"
	case "browse_timeout":
		return "the directory did not answer in time"
	}
	return internalErrorMessage
}

// isLanguageUpstreamTimeout reports a timeout of the external language service
// (http.Client.Timeout or a ctx deadline). It must run before
// isLanguageUpstreamError, for the same reason as the TTS pair.
func isLanguageUpstreamTimeout(err error) bool {
	var uu *grammar.UpstreamUnreachableError
	if !errors.As(err, &uu) {
		return false
	}
	return upstreamTimedOut(uu.Err)
}

// isLanguageUpstreamError reports an external language service failure: the
// service answered something it should not have (*grammar.UpstreamError) or
// could not be reached (*grammar.UpstreamUnreachableError, non-timeout).
func isLanguageUpstreamError(err error) bool {
	var ue *grammar.UpstreamError
	if errors.As(err, &ue) {
		return true
	}
	var uu *grammar.UpstreamUnreachableError
	return errors.As(err, &uu)
}

// isTTSUpstreamTimeout reports a TTS upstream timeout (http.Client.Timeout or a
// ctx deadline). It must run before isTTSUpstreamError: a timeout's underlying
// error is also a net.Error and both mean "upstream's fault", but 504 is more
// accurate than 502 — it tells the caller "waiting longer may help" rather than
// "the upstream is broken".
func isTTSUpstreamTimeout(err error) bool {
	var ue *tts.UpstreamUnreachableError
	if !errors.As(err, &ue) {
		return false
	}
	return upstreamTimedOut(ue.Err)
}

// isTTSUpstreamError reports a TTS upstream failure: the upstream returned
// something it should not have (*tts.UpstreamError) or could not be reached
// (*tts.UpstreamUnreachableError, non-timeout).
func isTTSUpstreamError(err error) bool {
	var ue *tts.UpstreamError
	if errors.As(err, &ue) {
		return true
	}
	var uu *tts.UpstreamUnreachableError
	return errors.As(err, &uu)
}

// upstreamTimedOut reports whether the error a client returned for a failed
// request is a timeout: either net.Error.Timeout() (http.Client.Timeout, a
// dial timeout) or the request context's deadline. The two upstream types
// (tts, grammar) wrap the client error the same way, so the test is shared.
func upstreamTimedOut(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// errorLogger returns the logger for HTTP-layer events; a Server without one
// (tests, zero-value wiring) discards them rather than falling back to the
// default stderr handler, which would flood test output.
func (s *Server) errorLogger() *slog.Logger {
	if s == nil || s.logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.logger
}

// handlerFunc is a handler that reports failure by returning an error instead of
// writing the response itself; nil means the response has been written.
type handlerFunc func(w http.ResponseWriter, r *http.Request) error

// wrap turns a handlerFunc into an http.HandlerFunc (the type chi's route
// methods take) and is the only place outside the middleware that calls
// writeError: a handler returns its error and the answer — status, body, the
// 500 log line — is decided here once, so a handler cannot forget to and cannot
// get the mapping wrong. Mounted with r.Get(path, s.wrap(s.handleX)).
func (s *Server) wrap(h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			s.writeError(w, r, err)
		}
	}
}

// writeJSON encodes v before touching w: an unencodable value (a channel, a
// cyclic structure, NaN in a float field) then still answers 500 through the
// handler's error instead of a committed 200 with a truncated body. Encoding
// into a buffer first costs one copy of a body that is small by construction
// (DTOs), which the TTS audio path does not use.
func writeJSON(w http.ResponseWriter, status int, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// The status is committed; a failed write is the client's connection going
	// away, which net/http reports in its own way.
	_, _ = w.Write(append(body, '\n'))
	return nil
}

func writeNoContent(w http.ResponseWriter) error {
	w.WriteHeader(http.StatusNoContent)
	return nil
}
