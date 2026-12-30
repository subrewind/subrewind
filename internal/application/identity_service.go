// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
)

// IdentityService covers account creation, token issuance and renewal,
// logout-everywhere, password change, and the current-user query.
//
// Every use case that writes a user follows the same shape: call aggregate
// methods to change in-memory state, then hand the aggregate to the repository
// Save. Which columns a use case changed is defined exactly once, in the
// aggregate method — there is no gap where the row changed but the object did
// not.
type IdentityService struct {
	users  identity.UserRepository
	hasher identity.PasswordHasher
	issuer identity.TokenIssuer
	clock  domain.Clock
	tokens identity.TokenPolicy
	// afterBootstrap runs after a successful bootstrap (seeds preset data for
	// the new user). Injected at wiring so the identity service need not know
	// every domain that wants "initial data for new users". A hook failure does
	// not fail the bootstrap: the user already exists and sign-in must not be
	// blocked by cosmetic preset data; the hook's writer must make it idempotent
	// and able to catch up on a re-run.
	afterBootstrap func(ctx domain.Context, owner domain.OwnerID) error
	logger         *slog.Logger
}

// NewIdentityService builds the service; tokens carries the token TTL and
// renewal interval.
func NewIdentityService(users identity.UserRepository, hasher identity.PasswordHasher,
	issuer identity.TokenIssuer, clock domain.Clock, tokens identity.TokenPolicy) *IdentityService {
	return &IdentityService{users: users, hasher: hasher, issuer: issuer, clock: clock, tokens: tokens}
}

// SetAfterBootstrap injects the post-bootstrap callback. The callback gets a
// fresh context with a 10-second timeout, not the bootstrap request's ctx — the
// request ctx is canceled as soon as the request returns and preset data has to
// be written before that. The callback must be idempotent: after a failure it
// re-runs the next time the list is empty.
func (s *IdentityService) SetAfterBootstrap(f func(ctx domain.Context, owner domain.OwnerID) error) {
	s.afterBootstrap = f
}

// SetLogger injects the logger (used to record afterBootstrap failures).
func (s *IdentityService) SetLogger(l *slog.Logger) { s.logger = l }

// Bootstrap creates the first account; ErrConflict when any user already
// exists.
//
// Bootstrap and the preset-data hook deliberately share no transaction: the
// hook is best-effort (see the afterBootstrap field comment) and folding it
// into the bootstrap transaction would let one preset write roll back the user.
func (s *IdentityService) Bootstrap(ctx domain.Context, username, password string) (*identity.User, error) {
	if !identity.ValidateUsername(username) {
		return nil, domain.ErrInvalidUsername
	}
	if !identity.ValidatePassword(password) {
		return nil, domain.ErrInvalidPassword
	}
	n, err := s.users.Count(ctx)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, domain.ErrConflict
	}
	hash, err := s.hasher.Hash(password)
	if err != nil {
		return nil, err
	}
	u := identity.NewUser(username, hash)
	if err := s.users.Save(ctx, u); err != nil {
		return nil, err
	}
	if s.afterBootstrap != nil {
		s.runAfterBootstrap(u.ID)
	}
	return u, nil
}

// runAfterBootstrap runs the hook on a standalone context: without a timeout a
// repository call inside the hook could hang forever and the bootstrap request
// would never return. Failures are only logged.
func (s *IdentityService) runAfterBootstrap(owner int64) {
	defer func() {
		if r := recover(); r != nil && s.logger != nil {
			s.logger.Error("after-bootstrap hook panicked", "owner", owner, "panic", r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.afterBootstrap(ctx, domain.OwnerID(owner)); err != nil {
		if s.logger != nil {
			s.logger.Warn("after-bootstrap hook failed", "owner", owner, "err", err)
		}
		return
	}
}

// EnsureAdmin guarantees that a user row exists and returns it. It backs the
// auth-off mode (SUBREWIND_AUTH=off), where the middleware attributes every
// request to this user: all nine business tables key their rows by owner_id, so
// "no owner" would mean a server that can store nothing.
//
// An existing row is reused rather than a fresh "admin" created. Every request
// must run under the row the data already belongs to, and the list's first
// entry is the only candidate the service can find without hard-coding an ID:
// on an existing deployment the owner_id values scattered across the business
// tables point at whatever user was created first, which may well be "alice".
// The username is kept as is; the built-in account is "the first row of the
// users table", not necessarily a user named admin.
//
// Two processes starting at once may both see an empty list and both insert;
// the users_username unique index lets only one through. A Save error is
// therefore followed by one re-read: a non-empty list means the other process
// won and its row is returned; an empty list means the error was real and is
// returned unchanged.
//
// The preset-data hook runs for an existing row too, not only for a fresh one.
// It is idempotent (ThemeService.Seed skips names already present), so a
// re-run is free, and it repairs a database whose account was created but
// whose seeding once failed — the hook failure is only logged, so the next
// startup is the recovery path.
func (s *IdentityService) EnsureAdmin(ctx domain.Context) (*identity.User, error) {
	u, err := s.firstUser(ctx)
	if err != nil {
		return nil, err
	}
	if u == nil {
		pw, err := randomPassword()
		if err != nil {
			return nil, err
		}
		hash, err := s.hasher.Hash(pw)
		if err != nil {
			return nil, err
		}
		u = identity.NewUser("admin", hash)
		if err := s.users.Save(ctx, u); err != nil {
			// Lost a startup race with another process: reuse its row.
			winner, lerr := s.firstUser(ctx)
			if lerr == nil && winner != nil {
				u = winner
			} else {
				return nil, err
			}
		}
	}
	if s.afterBootstrap != nil {
		s.runAfterBootstrap(u.ID)
	}
	return u, nil
}

// firstUser returns the first user in the repository, nil when there is none.
func (s *IdentityService) firstUser(ctx domain.Context) (*identity.User, error) {
	ids, err := s.users.ListIDs(ctx)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return s.users.GetByID(ctx, ids[0])
}

// randomPassword produces the password of the built-in admin: 32 bytes from
// crypto/rand, base64-encoded without padding (43 characters, within the 8–256
// rule of ValidatePassword). The users table requires a password_hash, and
// a random one keeps the row locked even if SUBREWIND_AUTH is later turned on
// by mistake or on purpose: nobody can sign in as admin without running
// reset-password first. That is the natural extension of "auth is off": the
// account is usable, not guessable.
func randomPassword() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(buf), nil
}

// IssueToken exchanges a username and password for a JWT.
func (s *IdentityService) IssueToken(ctx domain.Context, username, password string) (string, time.Time, error) {
	u, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", time.Time{}, domain.ErrUnauthorized
		}
		return "", time.Time{}, err
	}
	if !s.hasher.Verify(password, u.PasswordHash) {
		return "", time.Time{}, domain.ErrUnauthorized
	}
	// The issue time must not precede the revocation watermark (guard against a
	// clock set back behind it).
	now := s.clock.Now()
	if !u.CanIssueToken(now) {
		return "", time.Time{}, domain.ErrUnauthorized
	}
	token, exp, err := s.issuer.Issue(u, s.tokens.TTL, now)
	return token, exp, err
}

// RenewToken reissues a **already verified** token, returning an empty string
// when the renewal interval has not elapsed (the caller has nothing to do).
//
// issuedAt is the token's issue time (already extracted during verification; it
// is not parsed again here). An expired token never reaches this method —
// VerifyToken rejects it — so renewal cannot extend a token that should already
// be dead. The caller is responsible for delivering the new token back to the
// client (response header / cookie).
//
// The user is re-read by userID instead of reusing the snapshot the caller held
// during verification: a concurrent logout-everywhere may sit between the two.
// Trusting the snapshot's stale watermark would mint a fresh valid token for a
// just-revoked one, and logout-everywhere is precisely about being
// deterministic.
func (s *IdentityService) RenewToken(ctx domain.Context, userID int64, issuedAt time.Time) (string, time.Time, error) {
	now := s.clock.Now()
	if !identity.ShouldRenewToken(issuedAt, now, s.tokens.RenewAfter) {
		return "", time.Time{}, nil
	}
	u, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return "", time.Time{}, domain.ErrUnauthorized
	}
	// The watermark is compared against issuedAt, not "now".
	if !u.CanRenewToken(issuedAt) {
		return "", time.Time{}, domain.ErrUnauthorized
	}
	return s.issuer.Issue(u, s.tokens.TTL, now)
}

// RevokeAllTokens performs logout-everywhere by raising the revocation
// watermark.
func (s *IdentityService) RevokeAllTokens(ctx domain.Context, userID int64) error {
	u, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	u.RevokeTokensBefore(s.clock.Now())
	return s.users.Save(ctx, u)
}

// ChangePassword verifies the current password first, then applies the change.
func (s *IdentityService) ChangePassword(ctx domain.Context, userID int64, current, newPw string) (*identity.User, error) {
	if !identity.ValidatePassword(newPw) {
		return nil, domain.ErrInvalidPassword
	}
	u, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !s.hasher.Verify(current, u.PasswordHash) {
		return nil, domain.ErrUnauthorized
	}
	hash, err := s.hasher.Hash(newPw)
	if err != nil {
		return nil, err
	}
	u.ChangePassword(hash)
	if err := s.users.Save(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// ResetPassword sets a new password **without knowing the old one** (the owner
// runs `subrewind reset-password` on the server).
//
// Two differences from ChangePassword:
//   - The old password is not verified — that is the whole point. The caller
//     must guarantee the operator is entitled to do this (in a single-user
//     system, whoever can run commands on the server is the owner).
//   - Every token already issued for the user is **revoked** afterward. A lost
//     password may mean a leak, so old tokens must not keep working; each
//     client gets a 401 on its next request and signs in again with the new
//     password.
//
// This is the sanctioned path for "forgot password". The earlier trick of
// deleting the user's row was dangerous: every business table references users
// with ON DELETE CASCADE and the server runs with foreign keys on — deleting
// through any connection that honors them would wipe the whole database.
//
// Password change and watermark raise are applied to the same aggregate and
// persisted by a single Save: one UPDATE is atomic in itself, leaving no
// "password changed but watermark not raised" half-state — which would be worse
// than not resetting at all (the owner believes the leaked credentials are dead
// when they are not).
func (s *IdentityService) ResetPassword(ctx domain.Context, username, newPw string) (*identity.User, error) {
	if !identity.ValidatePassword(newPw) {
		return nil, domain.ErrInvalidPassword
	}
	u, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		return nil, err
	}
	hash, err := s.hasher.Hash(newPw)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	u.ChangePassword(hash)
	u.RevokeTokensBefore(now)
	if err := s.users.Save(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// GetUser returns the current user.
func (s *IdentityService) GetUser(ctx domain.Context, userID int64) (*identity.User, error) {
	return s.users.GetByID(ctx, userID)
}

// VerifyToken validates a token (including the revocation watermark) and
// returns the user plus the token's issue time. Callers use the issue time to
// decide on renewal (RenewToken); the token is parsed exactly once.
func (s *IdentityService) VerifyToken(ctx domain.Context, token string) (*identity.User, time.Time, error) {
	sub, iat, err := s.issuer.Verify(token, time.Unix(0, 0))
	if err != nil {
		return nil, time.Time{}, domain.ErrUnauthorized
	}
	u, err := s.users.GetByID(ctx, sub)
	if err != nil {
		return nil, time.Time{}, domain.ErrUnauthorized
	}
	if !u.CanIssueToken(iat) {
		return nil, time.Time{}, domain.ErrUnauthorized
	}
	return u, iat, nil
}

// UserView is the user view used by the interfaces layer (a type alias for
// identity.User).
type UserView = identity.User
