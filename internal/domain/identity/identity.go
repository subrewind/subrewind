// SPDX-License-Identifier: AGPL-3.0-only

// Package identity defines the User aggregate and the domain concepts around
// token issuance and the revocation watermark.
package identity

import (
	"time"
	"unicode/utf8"

	"github.com/subrewind/subrewind/internal/domain"
)

// User is a user of the system; the first version has exactly one.
type User struct {
	ID int64
	// Version is the optimistic-lock version, maintained by the repository: Save
	// uses it for a compare-and-swap and increments it on success. Like ID it is
	// assigned by the persistence layer; business methods never touch it.
	Version             int64
	Username            string
	PasswordHash        string
	TokensRevokedBefore time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// NewUser builds a user that is not yet persisted. The revocation watermark
// starts at the Unix epoch: any real token's issue time is later, so nothing is
// revoked by mistake. This matches the users table's tokens_revoked_before
// column default — Save writes every aggregate field, and without an initial
// value the zero time.Time would persist "0001" where the column default says
// "1970". It takes no time arguments; the timestamp-stamping convention lives
// in UserRepository.Save.
func NewUser(username, passwordHash string) *User {
	return &User{
		Username:            username,
		PasswordHash:        passwordHash,
		TokensRevokedBefore: time.Unix(0, 0).UTC(),
	}
}

// ValidateUsername reports whether name satisfies the username constraints
// (1–64 characters). Length is counted in characters (utf8.RuneCountInString),
// not bytes: the rule has to be explainable to users, and nobody can convert
// "64 bytes" into how many CJK characters that is. The clients' input rules
// (web accountInputRules, macOS AccountInputRules) apply the same rule.
func ValidateUsername(name string) bool {
	n := utf8.RuneCountInString(name)
	return n >= 1 && n <= 64
}

// ValidatePassword reports whether pw satisfies the password constraints
// (8–256 characters). Length is counted in characters, for the same reason as
// ValidateUsername.
func ValidatePassword(pw string) bool {
	n := utf8.RuneCountInString(pw)
	return n >= 8 && n <= 256
}

// The methods below are the User aggregate's invariants around the revocation
// watermark (ubiquitous language §2, tokens_revoked_before). Both the decision
// and the mutation live here; the application layer calls methods and never
// compares or writes TokensRevokedBefore directly.
//
// The field stays exported (the repository scan-fills it), so this too is a
// convention rather than compiler-enforced: writing the field directly
// compiles fine. New code must go through the methods, keeping "how the
// watermark is compared and which fields move when it rises" defined in one
// place.

// CanIssueToken reports whether a token issued at iat would be valid, i.e.
// iat is not before the revocation watermark.
func (u *User) CanIssueToken(iat time.Time) bool {
	return !iat.Before(u.TokensRevokedBefore)
}

// CanRenewToken reports whether a token issued at issuedAt may renew: its issue
// time is not before the watermark. Renewal inherits the old token's revocation
// status — once the watermark rises, previously issued tokens cannot renew.
func (u *User) CanRenewToken(issuedAt time.Time) bool {
	return u.CanIssueToken(issuedAt)
}

// ChangePassword replaces the password hash with hash. In-memory only: the
// caller hands u to a repository Save afterwards, and the change is invisible to
// other requests until then. UpdatedAt is not touched — the timestamp-stamping
// convention lives in UserRepository.Save.
func (u *User) ChangePassword(hash string) {
	u.PasswordHash = hash
}

// RevokeTokensBefore raises the revocation watermark to watermark. It backs the
// "log out all devices" and "reset password" use cases (ubiquitous language §2:
// both raise the watermark). Unconditional overwrite — the caller's timestamp
// is the new watermark. Like ChangePassword, it does not touch UpdatedAt.
func (u *User) RevokeTokensBefore(watermark time.Time) {
	u.TokensRevokedBefore = watermark
}

// ShouldRenewToken reports whether a still-valid token should renew now: yes
// once renewAfter has elapsed since it was issued. The caller must first
// confirm the token has not expired — an expired token cannot renew.
//
// The test is "how long since issue" rather than "how long left": a renewed
// token's TTL restarts at renewal time, so "how long idle forces a logout"
// depends only on ttl and renewAfter, not on when the first login happened.
// Worst case is a final use that falls just short of renewAfter; the token then
// still has ttl - renewAfter left, and returning within that window renews it.
// With ttl=14 days and renewAfter=24h, 13 consecutive idle days force a new login.
func ShouldRenewToken(issuedAt, now time.Time, renewAfter time.Duration) bool {
	return !now.Before(issuedAt.Add(renewAfter))
}

// PasswordHasher is the password-hashing domain service port (argon2id); the
// implementation lives in infrastructure.
type PasswordHasher interface {
	Hash(password string) (string, error)
	Verify(password, encodedHash string) bool
}

// TokenIssuer signs and verifies JWTs (HS256); the implementation lives in
// infrastructure.
type TokenIssuer interface {
	// Issue signs a token for u valid for ttl from now, returning the token and
	// its expiry time.
	Issue(u *User, ttl time.Duration, now time.Time) (token string, expiresAt time.Time, err error)
	// Verify checks signature and expiry, returning sub and iat. An iat earlier
	// than revocationBefore yields domain.ErrUnauthorized.
	Verify(token string, revocationBefore time.Time) (sub int64, iat time.Time, err error)
}

// TokenPolicy is the token TTL and renewal interval. Renewal is only meaningful
// while renewAfter < ttl; at renewAfter >= ttl a token can never renew before
// it expires.
type TokenPolicy struct {
	TTL        time.Duration
	RenewAfter time.Duration
}

// UserRepository is the persistence port for User.
//
// The write path is Save only: whatever changed on the aggregate, Save writes
// the whole row back, and no column-scoped update exists. That keeps "mutate
// once in memory, write once to the store" in strict one-to-one correspondence
// — which columns a given change touches is defined once, in the aggregate
// method — and rules out half-updated states like "password changed but the
// watermark not raised" that only arise when a change is split into two
// statements.
type UserRepository interface {
	Count(ctx domain.Context) (int64, error)
	GetByUsername(ctx domain.Context, username string) (*User, error)
	GetByID(ctx domain.Context, id int64) (*User, error)
	// Save inserts or updates u (ID==0 means insert), leaving u.ID set on
	// success; every field of u is persisted.
	//
	// Updates use an optimistic lock: the Version from load time is a
	// compare-and-swap key, and a mismatch returns domain.ErrConflict — someone
	// else wrote the row after it was loaded, and the whole-row overwrite is
	// refused instead of silently clobbering their change. The repository stamps
	// created_at / updated_at itself; callers do not pass them.
	Save(ctx domain.Context, u *User) error
	// ListIDs lists every user id; the rescan scheduler uses it to discover the
	// owners it has to schedule a rescan for.
	ListIDs(ctx domain.Context) ([]int64, error)
}
