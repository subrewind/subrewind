// SPDX-License-Identifier: AGPL-3.0-only

// Package httpx is the interfaces layer: routing, handlers, DTOs, auth and CSRF
// middleware, and error mapping.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/tts"
)

// ErrorBody is the uniform error body {"code","message"}; success or failure of
// a request is expressed by the HTTP status code.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// writeError maps domain / use case errors to a status code and error body.
//
// Specific errors are matched first (they all specialize the generic domain
// errors, so errors.Is still matches domain.ErrConflict and friends), then the
// generic mapping applies — in the reverse order the generic branch would always
// win and the specific code would never be sent.
//
//	ErrLanguageServiceUnavailable → 503 language_service_unavailable
//	tts.ErrNotConfigured          → 422 tts_not_configured
//	*tts.UpstreamError            → 502 tts_upstream_error
//	TTS upstream timeout          → 504 tts_upstream_timeout
//	domain.ErrNotFound            → 404 not_found
//	domain.ErrConflict            → 409 conflict
//	domain.ErrInvalid             → 422 validation_failed
//	domain.ErrForbidden           → 403 forbidden
//	domain.ErrUnauthorized        → 401 unauthorized
//	domain.ErrUnsupported         → 422 unsupported
//	anything else                 → 500 internal_error
func writeError(w http.ResponseWriter, err error) {
	code, status := "internal_error", http.StatusInternalServerError
	switch {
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
	case errors.Is(err, application.ErrLanguageServiceUnavailable):
		code, status = "language_service_unavailable", http.StatusServiceUnavailable
	case errors.Is(err, tts.ErrNotConfigured):
		code, status = "tts_not_configured", http.StatusUnprocessableEntity
	case isTTSUpstreamTimeout(err):
		code, status = "tts_upstream_timeout", http.StatusGatewayTimeout
	case isTTSUpstreamError(err):
		code, status = "tts_upstream_error", http.StatusBadGateway
	case errors.Is(err, domain.ErrUnsupported):
		code, status = "unsupported", http.StatusUnprocessableEntity
	}
	writeJSON(w, status, ErrorBody{Code: code, Message: err.Error()})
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
	var ne net.Error
	if errors.As(ue.Err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(ue.Err, context.DeadlineExceeded)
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeNoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}
