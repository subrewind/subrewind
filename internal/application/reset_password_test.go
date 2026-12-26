// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
)

// Tests for the ResetPassword use case. The newRenewalService fixture uses a
// real SQLite repository, so "old tokens are dead" is measured, not inferred
// from method-call counts. Sign-in means IssueToken(ctx, username, password):
// it both verifies the password and issues a token.

const (
	originalPW = "password123" // used by newRenewalService at bootstrap
	newPW      = "new-password-9"
)

func TestResetPasswordAllowsSignInWithNewPassword(t *testing.T) {
	svc, _, _ := newRenewalService(t)
	ctx := context.Background()

	if _, err := svc.ResetPassword(ctx, "u", newPW); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}

	// The old password no longer signs in.
	if _, _, err := svc.IssueToken(ctx, "u", originalPW); !errors.Is(err, domain.ErrUnauthorized) {
		t.Errorf("sign-in with the old password must be rejected, got err=%v", err)
	}
	// The new one works.
	if _, _, err := svc.IssueToken(ctx, "u", newPW); err != nil {
		t.Errorf("sign-in with the new password must succeed, got err=%v", err)
	}
}

func TestResetPasswordRevokesExistingTokens(t *testing.T) {
	svc, clock, _ := newRenewalService(t)
	ctx := context.Background()

	old1, _, err := svc.IssueToken(ctx, "u", originalPW)
	if err != nil {
		t.Fatal(err)
	}
	old2, _, err := svc.IssueToken(ctx, "u", originalPW)
	if err != nil {
		t.Fatal(err)
	}
	// Precondition: both tokens verify before the reset.
	for name, tok := range map[string]string{"first": old1, "second": old2} {
		if _, _, err := svc.VerifyToken(ctx, tok); err != nil {
			t.Fatalf("precondition failed: token before reset (%s) must verify, got err=%v", name, err)
		}
	}

	// Advance the clock so the reset lands after the old tokens were issued;
	// otherwise the watermark would equal iat and, by semantics, not revoke.
	clock.advance(time.Hour)
	if _, err := svc.ResetPassword(ctx, "u", newPW); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}

	// A lost password may mean a leak: every token issued before the reset must
	// be dead.
	for name, tok := range map[string]string{"first": old1, "second": old2} {
		if _, _, err := svc.VerifyToken(ctx, tok); !errors.Is(err, domain.ErrUnauthorized) {
			t.Errorf("token issued before the reset (%s) must be revoked, got err=%v", name, err)
		}
	}
	// Tokens issued after the reset still verify.
	fresh, _, err := svc.IssueToken(ctx, "u", newPW)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.VerifyToken(ctx, fresh); err != nil {
		t.Errorf("token from post-reset sign-in must verify, got err=%v", err)
	}
}

func TestResetPasswordKeepsDataAndUser(t *testing.T) {
	// A reset must not touch anything beyond the user row — that is its
	// essential difference from "delete the user row".
	svc, _, u := newRenewalService(t)
	ctx := context.Background()

	got, err := svc.ResetPassword(ctx, "u", newPW)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != u.ID {
		t.Errorf("user id must not change: before=%d after=%d", u.ID, got.ID)
	}
	if n, err := svc.users.Count(ctx); err != nil || n != 1 {
		t.Errorf("user count must stay 1, got %d (err=%v)", n, err)
	}
	if !got.CreatedAt.Equal(u.CreatedAt) {
		t.Errorf("user creation time must not change: before=%v after=%v", u.CreatedAt, got.CreatedAt)
	}
}

func TestResetPasswordRejectsWeakPassword(t *testing.T) {
	svc, _, _ := newRenewalService(t)
	ctx := context.Background()

	if _, err := svc.ResetPassword(ctx, "u", "short"); !errors.Is(err, domain.ErrInvalidPassword) {
		t.Errorf("a password under 8 characters must be rejected, got err=%v", err)
	}
	// Same rule as bootstrap and password change (counted in characters):
	// 7 han characters fall short, 8 pass.
	seven := string([]rune("密密密密密密密"))
	if _, err := svc.ResetPassword(ctx, "u", seven); !errors.Is(err, domain.ErrInvalidPassword) {
		t.Errorf("a 7-character password must be rejected, got err=%v", err)
	}
	// A rejected reset leaves the old password working.
	if _, _, err := svc.IssueToken(ctx, "u", originalPW); err != nil {
		t.Errorf("the old password must still sign in after a rejected reset, got err=%v", err)
	}
	// 8 han characters pass (21 bytes < 24; counted in bytes, 7 would pass —
	// that is exactly the inconsistency this rule once had).
	eight := string([]rune("密密密密密密密密"))
	if _, err := svc.ResetPassword(ctx, "u", eight); err != nil {
		t.Errorf("an 8-character password must be accepted, got err=%v", err)
	}
}

func TestResetPasswordUnknownUser(t *testing.T) {
	svc, _, _ := newRenewalService(t)
	ctx := context.Background()

	_, err := svc.ResetPassword(ctx, "nobody", newPW)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("an unknown user must yield ErrNotFound, got err=%v", err)
	}
	// The failure must not create a new user.
	if n, _ := svc.users.Count(ctx); n != 1 {
		t.Errorf("user count must stay 1, got %d", n)
	}
	// The existing user's password must be untouched and its tokens unrevoked.
	if _, _, err := svc.IssueToken(ctx, "u", originalPW); err != nil {
		t.Errorf("the existing user's password must not be modified, got err=%v", err)
	}
}

func TestResetPasswordUsernameIsExactMatch(t *testing.T) {
	svc, _, _ := newRenewalService(t)
	ctx := context.Background()

	// Usernames match exactly (like sign-in and bootstrap). Not
	// case-insensitive on purpose: that would make "U" and "u" the same person,
	// while everywhere else matching is exact — the rule stays uniform.
	if _, err := svc.ResetPassword(ctx, "U", newPW); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a differently cased username must not match, got err=%v", err)
	}
	if _, _, err := svc.IssueToken(ctx, "u", originalPW); err != nil {
		t.Errorf("the original password must still sign in, got err=%v", err)
	}
}

func TestResetPasswordNewSessionCanRenew(t *testing.T) {
	// A post-reset sign-in is a brand new session: the new token renews normally.
	svc, clock, _ := newRenewalService(t)
	ctx := context.Background()

	if _, err := svc.ResetPassword(ctx, "u", newPW); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	// IssueToken's second return value is the **expiry**, not the issue time.
	// Renewal is decided by the issue time, which has to be parsed out of the
	// token (issuedAtOf) — feeding exp into RenewToken just yields "interval not
	// elapsed".
	fresh, _, err := svc.IssueToken(ctx, "u", newPW)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(25 * time.Hour)
	renewed, _, err := svc.RenewToken(ctx, 1, issuedAtOf(t, svc, fresh))
	if err != nil {
		t.Fatalf("the token from a post-reset sign-in must renew: %v", err)
	}
	if renewed == "" || renewed == fresh {
		t.Errorf("renewal must return a different token (len=%d)", len(renewed))
	}
	// The renewed token verifies.
	if _, _, err := svc.VerifyToken(ctx, renewed); err != nil {
		t.Errorf("the renewed token must verify, got err=%v", err)
	}
}

// userSaveFailingRepo makes Save always fail while everything else goes through
// the real SQLite repository. It proves the password and the watermark are one
// write: when Save fails neither changes — no half-applied reset.
type userSaveFailingRepo struct {
	identity.UserRepository
	err error
}

func (r *userSaveFailingRepo) Save(context.Context, *identity.User) error {
	return r.err
}

func TestResetPasswordWritesPasswordAndWatermarkTogether(t *testing.T) {
	// Password and watermark must live and die together. "Password changed, old
	// tokens all still valid" is worse than not resetting — the owner believes
	// the leaked credentials are dead when they are not. It is the single worst
	// failure a reset can have, so it gets its own test.
	svc, clock, u := newRenewalService(t)
	ctx := context.Background()

	old1, _, err := svc.IssueToken(ctx, "u", originalPW)
	if err != nil {
		t.Fatal(err)
	}
	// Baseline is read from the database (the in-memory zero time differs from
	// the column default of 1970 and cannot be compared).
	before, err := svc.users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Hour)

	boom := errors.New("save failed")
	svc.users = &userSaveFailingRepo{UserRepository: svc.users, err: boom}

	got, err := svc.ResetPassword(ctx, "u", newPW)
	if !errors.Is(err, boom) {
		t.Fatalf("ResetPassword must surface the Save error to the caller, got err=%v", err)
	}
	if got != nil {
		t.Errorf("on failure no user must be returned, got %+v", got)
	}
	// Password unchanged: the old password still signs in, the new one does not.
	if _, _, err := svc.IssueToken(ctx, "u", originalPW); err != nil {
		t.Errorf("after a failed write the old password must still sign in, got err=%v", err)
	}
	if _, _, err := svc.IssueToken(ctx, "u", newPW); !errors.Is(err, domain.ErrUnauthorized) {
		t.Errorf("after a failed write the new password must not sign in, got err=%v", err)
	}
	// Watermark untouched: tokens issued before the reset still verify.
	if _, _, err := svc.VerifyToken(ctx, old1); err != nil {
		t.Errorf("after a failed write old tokens must still verify (watermark not raised), got err=%v", err)
	}
	// The row matches the pre-reset state field by field.
	after, err := svc.users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.PasswordHash != before.PasswordHash || !after.TokensRevokedBefore.Equal(before.TokensRevokedBefore) {
		t.Errorf("after a failed write the stored user must match the pre-reset one: hash equal=%v watermark before=%v after=%v",
			after.PasswordHash == before.PasswordHash, before.TokensRevokedBefore, after.TokensRevokedBefore)
	}
}

func TestResetPasswordReturnsUserMatchingDB(t *testing.T) {
	// The user returned to the caller must match the database: mutate the
	// aggregate first, then a single Save, so there is no gap where the row
	// changed but the object did not follow.
	svc, clock, u := newRenewalService(t)
	ctx := context.Background()

	clock.advance(time.Hour)
	got, err := svc.ResetPassword(ctx, "u", newPW)
	if err != nil {
		t.Fatal(err)
	}
	// The earlier object must be untouched — ResetPassword re-reads from the
	// database every time.
	if u.PasswordHash == got.PasswordHash {
		t.Errorf("the user object held before the reset must not be mutated")
	}
	inDB, err := svc.users.GetByID(ctx, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PasswordHash != inDB.PasswordHash {
		t.Errorf("returned password hash must match the database")
	}
	if !got.TokensRevokedBefore.Equal(inDB.TokensRevokedBefore) {
		t.Errorf("returned watermark must match the database: got=%v db=%v", got.TokensRevokedBefore, inDB.TokensRevokedBefore)
	}
	if !got.UpdatedAt.Equal(inDB.UpdatedAt) {
		t.Errorf("returned updated_at must match the database: got=%v db=%v", got.UpdatedAt, inDB.UpdatedAt)
	}
	// The returned user carries the same id and creation time.
	if got.ID != u.ID || !got.CreatedAt.Equal(u.CreatedAt) {
		t.Errorf("id and created_at must not change: id got=%d want=%d created got=%v want=%v",
			got.ID, u.ID, got.CreatedAt, u.CreatedAt)
	}
}
