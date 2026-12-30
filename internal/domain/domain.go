// SPDX-License-Identifier: AGPL-3.0-only

// Package domain is SubRewind's domain layer: aggregates, value objects,
// invariants, domain service ports, and repository interfaces. It has zero
// external dependencies and imports no internal package.
//
// Aggregate fields stay exported (repositories scan-fill them, interface-layer
// DTOs read them directly), so the invariants on aggregate methods are a
// convention rather than compiler-enforced: mutating a field directly instead
// of going through a method compiles fine. New code must go through the methods.
package domain

import (
	"context"
	"errors"
	"time"
)

// OwnerID identifies the owner of user-scoped data; repositories for settings
// and themes isolate rows by it.
type OwnerID int64

// Domain errors. The interface layer maps them uniformly to status codes and
// {"code","message"} bodies.
var (
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrInvalid      = errors.New("invalid")
	ErrForbidden    = errors.New("forbidden")
	ErrUnsupported  = errors.New("unsupported")
	ErrUnauthorized = errors.New("unauthorized")

	// ErrInvalidUsername / ErrInvalidPassword are specific flavors of ErrInvalid:
	// errors.Is still matches ErrInvalid (so the status code and code stay the
	// same), but the message names the offending field. Returning just "invalid"
	// left callers that bypass the UI (curl, other terminals) unable to tell what
	// was wrong — requirement §4.1.6 mandates an explicit explanation. The rules
	// themselves live in identity.ValidateUsername / ValidatePassword (by
	// character count: username 1–64, password 8–256).
	ErrInvalidUsername = invalidBecause("username must be 1–64 characters")
	ErrInvalidPassword = invalidBecause("password must be 8–256 characters")
)

// specificInvalid is an error with a specific message that still unwraps to
// ErrInvalid, so errors.Is(err, ErrInvalid) holds and the interface layer's
// mapping is untouched.
type specificInvalid struct {
	reason string
}

func (e specificInvalid) Error() string { return e.reason }
func (specificInvalid) Unwrap() error   { return ErrInvalid }

// invalidBecause builds an error carrying reason that still matches ErrInvalid.
func invalidBecause(reason string) error { return specificInvalid{reason: reason} }

// InvalidBecause is the exported form of invalidBecause: use cases outside this
// package raise ErrInvalid with a field-specific message (the response body
// carries it, and a caller bypassing the UI can act on it — requirement §4.1.6).
// The status code and "code" stay validation_failed / 422.
func InvalidBecause(reason string) error { return invalidBecause(reason) }

// specificForbidden is to ErrForbidden what specificInvalid is to ErrInvalid:
// a reason the client can act on ("outside the browsable roots", "permission
// denied"), with errors.Is(err, ErrForbidden) still holding.
type specificForbidden struct {
	reason string
}

func (e specificForbidden) Error() string { return e.reason }
func (specificForbidden) Unwrap() error   { return ErrForbidden }

// ForbiddenBecause raises ErrForbidden with a specific message; the status code
// and "code" stay forbidden / 403.
func ForbiddenBecause(reason string) error { return specificForbidden{reason: reason} }

// TxManager abstracts the application layer's transaction boundary;
// infrastructure provides the implementation (see sqlite.TxManager).
//
// Usage: pass the multi-step repository writes that must live or die together
// in fn, and forward the ctx fn receives unchanged to every repository call —
// the transaction travels through that ctx. fn returning nil commits; any error
// rolls the whole thing back. Calling WithTx inside fn does not open a new
// transaction, it reuses the outer one (nesting is safe).
//
// The application layer draws the boundary (only it knows which steps form one
// atomic use case); the domain defines the port and neither knows nor cares
// whether database/sql or anything else sits underneath. Do not wrap
// long-running work in a transaction: SQLite has a single writer, so every
// other write waits for the duration.
type TxManager interface {
	WithTx(ctx Context, fn func(Context) error) error
}

// Clock abstracts the passage of time so tests can pin it.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// RealClock returns the system clock (UTC).
func RealClock() Clock { return realClock{} }

// Context carries cancellation signals — a thin port over the standard
// library's context.Context.
type Context = context.Context
