// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/identity"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// fakeClock is a manually advanceable clock (time-dependent logic never
// sleeps). Only the token renewal / reset password tests in this package use
// it: JWT expiry is judged inside the signing library against real time, which
// this fake cannot fool.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Rule tests for token renewal: how long after issue a token should renew, what
// the renewed token looks like, and when renewal is forbidden.
//
// These tests never call VerifyToken: JWT expiry is judged inside the signing
// library against real time, which an advanceable fake clock cannot fool. "An
// expired token must not work" is covered by the interfaces layer with real
// time and short TTLs (httpx.TestExpiredTokenIsRejectedNotRenewed).
//
// Production values are used as-is: TTL 14 days, RenewAfter 24 hours. With a
// fake clock, advancing 13 days costs no waiting.

const (
	prodTTL        = 14 * 24 * time.Hour
	prodRenewAfter = 24 * time.Hour
)

// newRenewalService builds an IdentityService with only the users side (temp
// database); the clock starts at the current real time.
func newRenewalService(t *testing.T) (*IdentityService, *fakeClock, *identity.User) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/renewal.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Now().UTC().Truncate(time.Second)}
	issuer := infauth.NewJWTIssuer([]byte("renewal-test-secret-key-32-bytes!!"))
	svc := NewIdentityService(infsq.NewUserRepository(db), infauth.NewArgon2Hasher(), issuer, clock,
		identity.TokenPolicy{TTL: prodTTL, RenewAfter: prodRenewAfter})
	u, err := svc.Bootstrap(context.Background(), "u", "password123")
	if err != nil {
		t.Fatal(err)
	}
	return svc, clock, u
}

func TestBootstrapPersistsEpochWatermark(t *testing.T) {
	// After bootstrap the stored watermark must equal the users table's
	// tokens_revoked_before column default (1970-01-01T00:00:00Z). Save writes
	// every aggregate field; without NewUser setting the initial value, a zero
	// time.Time would put year 0001 into the database.
	svc, _, u := newRenewalService(t)
	ctx := context.Background()

	inDB, err := svc.users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Unix(0, 0).UTC()
	if !inDB.TokensRevokedBefore.Equal(want) {
		t.Errorf("stored watermark of a new user must be %v, got %v", want, inDB.TokensRevokedBefore)
	}
	if !u.TokensRevokedBefore.Equal(inDB.TokensRevokedBefore) {
		t.Errorf("returned and stored watermarks must match: got=%v db=%v", u.TokensRevokedBefore, inDB.TokensRevokedBefore)
	}
}

// issuedAtOf extracts a token's issue time: it is the only input to the renewal
// decision.
func issuedAtOf(t *testing.T, svc *IdentityService, token string) time.Time {
	t.Helper()
	_, iat, err := svc.issuer.Verify(token, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return iat
}

// renewOrFatal calls RenewToken and requires that it did renew, returning the
// new token. Every renewal signs a new iat; callers then read it back with
// issuedAtOf.
func renewOrFatal(t *testing.T, svc *IdentityService, u *identity.User, token string, why string) string {
	t.Helper()
	tok, _, err := svc.RenewToken(context.Background(), u.ID, issuedAtOf(t, svc, token))
	if err != nil || tok == "" {
		t.Fatalf("%s: must renew: tok=%q err=%v", why, tok, err)
	}
	return tok
}

func TestRenewTokenFollowsRenewAfterBoundary(t *testing.T) {
	svc, clock, u := newRenewalService(t)
	cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now())
	iat := issuedAtOf(t, svc, cur)

	// Not renewing even one nanosecond early.
	clock.advance(prodRenewAfter - time.Nanosecond)
	if tok, _, _ := svc.RenewToken(context.Background(), u.ID, iat); tok != "" {
		t.Fatal("must not renew before RenewAfter")
	}
	// Renewing exactly at the boundary.
	clock.advance(time.Nanosecond)
	tok, exp, err := svc.RenewToken(context.Background(), u.ID, iat)
	if err != nil || tok == "" {
		t.Fatalf("must renew at RenewAfter: tok=%q err=%v", tok, err)
	}
	// New token: issued "now", expiring a full TTL from the renewal moment.
	if got := issuedAtOf(t, svc, tok); !got.Equal(clock.Now()) {
		t.Fatalf("renewed iat = %v, want %v", got, clock.Now())
	}
	if want := clock.Now().Add(prodTTL); !exp.Equal(want) {
		t.Fatalf("renewed exp = %v, want %v", exp, want)
	}
	// The old token is not invalidated by renewal (stateless: the server keeps
	// no per-token record); it stays valid until its own expiry, unless the
	// revocation watermark rises past it.
	if _, _, err := svc.issuer.Verify(cur, time.Time{}); err != nil {
		t.Fatalf("old token stays valid until its own expiry: %v", err)
	}
}

// The user's scenario: sign in, use the app for three days, stop for four, come
// back and it still works. The point is that whether or not the last use
// triggered a renewal, the user must not be logged out.
func TestRenewTokenSevenDaysIdleStillWorks(t *testing.T) {
	const day = 24 * time.Hour

	t.Run("the last use triggered a renewal", func(t *testing.T) {
		svc, clock, u := newRenewalService(t)
		cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now()) // sign in on day 0

		// Days 1–4, used every day: more than 24h past issue → renewed.
		for d := 1; d <= 4; d++ {
			clock.advance(day)
			cur = renewOrFatal(t, svc, u, cur, "day "+strconv.Itoa(d))
		}
		// The held token was signed on day 4 and expires on day 18, so a 7-day
		// stop is comfortable.
		clock.advance(7 * day) // day 11
		renewOrFatal(t, svc, u, cur, "first use on day 11 after 7 idle days")
	})

	t.Run("the last use just missed the renewal (worst case)", func(t *testing.T) {
		svc, clock, u := newRenewalService(t)
		cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now()) // sign in on day 0, 09:00
		clock.advance(day)
		cur = renewOrFatal(t, svc, u, cur, "day 1") // day 1, 09:00
		clock.advance(day)
		cur = renewOrFatal(t, svc, u, cur, "day 2") // day 2, 09:00
		clock.advance(day)
		cur = renewOrFatal(t, svc, u, cur, "day 3") // day 3, 09:00

		// Day 4, 00:30 (15.5h past issue, under 24h): last use, no renewal.
		clock.advance(15*time.Hour + 30*time.Minute)
		if tok, _, _ := svc.RenewToken(context.Background(), u.ID, issuedAtOf(t, svc, cur)); tok != "" {
			t.Fatal("last use is within RenewAfter: must not renew")
		}
		// The held token was signed on day 3 at 09:00 and expires on day 17 at
		// 09:00. Stopping 7 days → back on day 11 at 00:30: 7d 15.5h past
		// issue, still far under the 14-day TTL.
		clock.advance(7 * day)
		// Assert the token is unexpired by time arithmetic: that is a
		// precondition of RenewToken (expired tokens never reach it).
		if remaining := issuedAtOf(t, svc, cur).Add(prodTTL).Sub(clock.Now()); remaining <= 0 {
			t.Fatalf("token already expired after 7 idle days (remaining %v): 7 idle days must still work", remaining)
		}
		// The first request after returning renews (a successful renewal is the
		// whole assertion; the new token need not be used again).
		renewOrFatal(t, svc, u, cur, "first use after 7 idle days")
	})
}

// Logout line: only (TTL - RenewAfter) = 13 days of inactivity forces a new
// sign-in.
func TestRenewTokenIdleLineIsTTLMinusRenewAfter(t *testing.T) {
	svc, clock, u := newRenewalService(t)
	cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now())
	// Worst case: the last use stops just short of the renewal point, so the
	// held token's remaining life is exactly TTL - RenewAfter.
	clock.advance(prodRenewAfter - time.Second)
	if tok, _, _ := svc.RenewToken(context.Background(), u.ID, issuedAtOf(t, svc, cur)); tok != "" {
		t.Fatal("must not renew just before the boundary")
	}
	expiresAt := issuedAtOf(t, svc, cur).Add(prodTTL)

	// 13 days minus 2 seconds: unexpired, works and renews immediately.
	clock.advance(prodTTL - prodRenewAfter - 2*time.Second)
	if !clock.Now().Before(expiresAt) {
		t.Fatal("precondition: token should still be unexpired")
	}
	renewOrFatal(t, svc, u, cur, "last moment before the idle line")

	// Past the expiry moment the token is dead (VerifyToken would reject it; see
	// the interfaces layer tests) and sign-in is required. Only the time
	// arithmetic is asserted here: past expiry it is genuinely expired and
	// nothing can renew it back to life.
	clock.advance(3 * time.Second)
	if clock.Now().Before(expiresAt) {
		t.Fatal("token must be expired past the idle line")
	}
}

// After logout-everywhere an old token cannot be renewed even at its renewal
// point.
func TestRenewTokenRejectedAfterLogout(t *testing.T) {
	svc, clock, u := newRenewalService(t)
	cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now())
	iat := issuedAtOf(t, svc, cur)
	clock.advance(prodRenewAfter)
	if err := svc.RevokeAllTokens(context.Background(), u.ID); err != nil {
		t.Fatal(err)
	}
	fresh, err := svc.GetUser(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Past the renewal point but the watermark has risen: no issuance.
	if tok, _, _ := svc.RenewToken(context.Background(), fresh.ID, iat); tok != "" {
		t.Fatal("must not renew after logout")
	}
	// The old token itself is dead too.
	if _, _, err := svc.VerifyToken(context.Background(), cur); err == nil {
		t.Fatal("token before watermark must be rejected")
	}
}

// A renewed token stays bound by later revocations: logout-everywhere after a
// renewal kills the new token too, and it cannot renew again. This is exactly
// what "compare the watermark against issuedAt" guarantees — otherwise
// pre-logout tokens could be kept alive forever.
func TestRenewedTokenIsRevokedByLaterLogout(t *testing.T) {
	svc, clock, u := newRenewalService(t)
	cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now())
	clock.advance(prodRenewAfter)
	renewed := renewOrFatal(t, svc, u, cur, "renew")
	iat := issuedAtOf(t, svc, renewed)
	if _, _, err := svc.VerifyToken(context.Background(), renewed); err != nil {
		t.Fatalf("renewed token must verify: %v", err)
	}
	// The logout happens after the renewal: the watermark is later than the new
	// token's issue time.
	clock.advance(time.Second)
	if err := svc.RevokeAllTokens(context.Background(), u.ID); err != nil {
		t.Fatal(err)
	}
	// It verified just before the logout (above) with unchanged signature and
	// expiry, so only the watermark can explain the rejection now.
	if _, _, err := svc.VerifyToken(context.Background(), renewed); err == nil {
		t.Fatal("renewed token must be rejected once the watermark passes its iat")
	}
	// Advance past the renewal interval so this tests "no renewal after
	// revocation", not "interval not yet elapsed".
	clock.advance(prodRenewAfter)
	if tok, _, _ := svc.RenewToken(context.Background(), u.ID, iat); tok != "" {
		t.Fatal("must not renew a token issued before the watermark")
	}
}

// Boundary: renewal and logout at the same instant (watermark == the new
// token's iat). The watermark semantics are "tokens issued before are dead";
// equal is not before, so this token stays valid. In a real system that is two
// operations colliding within the same nanosecond with the request finishing
// its renewal before the logout; pin the semantics so it cannot drift.
func TestRenewalAtExactWatermarkInstantStaysValid(t *testing.T) {
	svc, clock, u := newRenewalService(t)
	cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now())
	clock.advance(prodRenewAfter)
	renewed := renewOrFatal(t, svc, u, cur, "renew")
	if err := svc.RevokeAllTokens(context.Background(), u.ID); err != nil { // logout at the same instant
		t.Fatal(err)
	}
	// JWT expiry runs on real time: this iat equals "fake now" = real + 24h,
	// still inside the validity window and verifiable.
	if _, _, err := svc.VerifyToken(context.Background(), renewed); err != nil {
		t.Fatalf("token issued exactly at the watermark stays valid (documented boundary): %v", err)
	}
}

// No issuance when the clock sits behind the watermark (same guard as
// IssueToken; not expected to happen in practice). Note: this test does not
// guard "the watermark is compared against issuedAt" — the buggy variant
// (comparing now) would be rejected here too. That rule is guarded by
// TestRenewTokenRejectedAfterLogout and TestRenewedTokenIsRevokedByLaterLogout.
func TestRenewTokenRefusesWhenClockIsBeforeWatermark(t *testing.T) {
	svc, clock, u := newRenewalService(t)
	cur, _, _ := svc.issuer.Issue(u, prodTTL, clock.Now())
	iat := issuedAtOf(t, svc, cur)
	// Two more days of use, then logout: watermark = issue + 3 days.
	clock.advance(3 * prodRenewAfter)
	if err := svc.RevokeAllTokens(context.Background(), u.ID); err != nil {
		t.Fatal(err)
	}
	// Rewind to 1 second before the logout (= issue + 3 days - 1s): far past the
	// renewal interval yet before the watermark.
	clock.advance(-time.Second)
	fresh, _ := svc.GetUser(context.Background(), u.ID)
	if !clock.Now().Before(fresh.TokensRevokedBefore) {
		t.Fatal("precondition: clock must be before the watermark")
	}
	if !identity.ShouldRenewToken(iat, clock.Now(), svc.tokens.RenewAfter) {
		t.Fatal("precondition: the renew interval must have elapsed, otherwise this test proves nothing")
	}
	if tok, _, _ := svc.RenewToken(context.Background(), u.ID, iat); tok != "" {
		t.Fatal("must not renew before the watermark")
	}
}
