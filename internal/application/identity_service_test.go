// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// Tests for EnsureAdmin, the seed behind the auth-off mode. The fixture uses a
// real SQLite repository so "the row exists exactly once" and "the returned ID
// is the stored one" are measured, not inferred from call counts.

// newEmptyIdentityService builds an IdentityService over an empty users table,
// so each test starts from the state a fresh install is in.
func newEmptyIdentityService(t *testing.T) *IdentityService {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/ensure-admin.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	issuer := infauth.NewJWTIssuer([]byte("ensure-admin-test-secret-key-32b!"))
	return NewIdentityService(infsq.NewUserRepository(db), infauth.NewArgon2Hasher(), issuer, domain.RealClock(),
		identity.TokenPolicy{TTL: prodTTL, RenewAfter: prodRenewAfter})
}

func TestEnsureAdminCreatesAndSeeds(t *testing.T) {
	svc := newEmptyIdentityService(t)
	ctx := context.Background()

	// The hook counts its calls and records the owner it was given; the service
	// must pass the ID of the user it just created, not a zero or a placeholder.
	var calls int
	var seededWith int64
	svc.SetAfterBootstrap(func(_ context.Context, owner domain.OwnerID) error {
		calls++
		seededWith = int64(owner)
		return nil
	})

	u, err := svc.EnsureAdmin(ctx)
	if err != nil {
		t.Fatalf("EnsureAdmin: %v", err)
	}
	if u.ID == 0 {
		t.Fatal("EnsureAdmin must return a persisted user with an ID")
	}
	if u.Username != "admin" {
		t.Errorf("a fresh install gets the admin account, got username %q", u.Username)
	}
	if calls != 1 {
		t.Errorf("the after-bootstrap hook must run exactly once, got %d", calls)
	}
	if seededWith != u.ID {
		t.Errorf("the hook must seed for the returned user: seeded owner=%d, user id=%d", seededWith, u.ID)
	}
	// The returned user must be the stored one, not an in-memory orphan.
	inDB, err := svc.users.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("the admin row must be persisted: %v", err)
	}
	if inDB.Username != "admin" || inDB.PasswordHash != u.PasswordHash {
		t.Errorf("stored row differs from the returned user: db=%+v got=%+v", inDB, u)
	}
}

func TestEnsureAdminIdempotent(t *testing.T) {
	svc := newEmptyIdentityService(t)
	ctx := context.Background()

	first, err := svc.EnsureAdmin(ctx)
	if err != nil {
		t.Fatalf("first EnsureAdmin: %v", err)
	}
	second, err := svc.EnsureAdmin(ctx)
	if err != nil {
		t.Fatalf("second EnsureAdmin: %v", err)
	}
	if first.ID != second.ID {
		t.Errorf("every startup must resolve to the same user: first id=%d second id=%d", first.ID, second.ID)
	}
	if n, err := svc.users.Count(ctx); err != nil || n != 1 {
		t.Errorf("users table must hold exactly one row after two calls, got %d (err=%v)", n, err)
	}
	// The reuse path must not rehash the password: a changed hash would mean
	// the stored row was rewritten, and with it updated_at moved.
	if first.PasswordHash != second.PasswordHash {
		t.Errorf("reuse must return the stored row unchanged, hash differs")
	}
}

func TestEnsureAdminReusesExistingUser(t *testing.T) {
	svc := newEmptyIdentityService(t)
	ctx := context.Background()

	// An existing deployment created its account through the auth-on flow; its
	// owner_id values across the business tables point at that row.
	existing, err := svc.Bootstrap(ctx, "alice", "password123")
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	u, err := svc.EnsureAdmin(ctx)
	if err != nil {
		t.Fatalf("EnsureAdmin: %v", err)
	}
	if u.ID != existing.ID {
		t.Errorf("EnsureAdmin must resolve to the existing user: got id=%d want %d", u.ID, existing.ID)
	}
	if u.Username != "alice" {
		t.Errorf("the existing username is kept, got %q", u.Username)
	}
	if n, err := svc.users.Count(ctx); err != nil || n != 1 {
		t.Errorf("no second row may be created, got %d users (err=%v)", n, err)
	}
}

func TestEnsureAdminSeedsExistingUserToo(t *testing.T) {
	// A database whose account exists but whose theme seeding once failed must
	// be repaired by the next startup: the hook runs on the reuse path as well.
	svc := newEmptyIdentityService(t)
	ctx := context.Background()

	if _, err := svc.Bootstrap(ctx, "alice", "password123"); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	var calls int
	svc.SetAfterBootstrap(func(context.Context, domain.OwnerID) error {
		calls++
		return nil
	})
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("EnsureAdmin: %v", err)
	}
	if calls != 1 {
		t.Errorf("the hook must run for an existing user too, got %d calls", calls)
	}
}

func TestEnsureAdminPasswordNotGuessable(t *testing.T) {
	svc := newEmptyIdentityService(t)
	u, err := svc.EnsureAdmin(context.Background())
	if err != nil {
		t.Fatalf("EnsureAdmin: %v", err)
	}
	// Nobody may sign in as the built-in admin by trying the obvious: not with
	// the username, not with the common passwords. This matters once auth is
	// turned back on for a database seeded while it was off.
	for _, pw := range []string{"admin", "password", "12345678", "admin123456", "password123"} {
		if svc.hasher.Verify(pw, u.PasswordHash) {
			t.Errorf("the built-in admin's password must not be the guessable %q", pw)
		}
	}
	// Two seeds must not share a password either: a fixed one would be
	// guessable by anyone who reads the source.
	other := newEmptyIdentityService(t)
	v, err := other.EnsureAdmin(context.Background())
	if err != nil {
		t.Fatalf("second EnsureAdmin: %v", err)
	}
	if u.PasswordHash == v.PasswordHash {
		t.Errorf("two independent seeds must produce different password hashes")
	}
	// The random password still satisfies the password rule the auth-on flow
	// enforces, so reset-password and change-password keep working on this row.
	if !identity.ValidatePassword(mustRandomPassword(t)) {
		t.Errorf("the generated password must satisfy ValidatePassword")
	}
}

func mustRandomPassword(t *testing.T) string {
	t.Helper()
	pw, err := randomPassword()
	if err != nil {
		t.Fatalf("randomPassword: %v", err)
	}
	return pw
}

func TestEnsureAdminRecoversFromSaveConflict(t *testing.T) {
	// Two processes starting at once: the first insert wins, the second gets a
	// unique-index error from Save. The loser must re-read and return the
	// winner's row instead of failing the startup.
	svc := newEmptyIdentityService(t)
	ctx := context.Background()

	winner, err := svc.Bootstrap(ctx, "admin", "password123")
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	// Make ListIDs report an empty table only on the first call, so EnsureAdmin
	// takes the insert path and hits the conflict; later calls see the real
	// table so the re-read can find the winner.
	svc.users = &hideUsersOnceRepo{UserRepository: svc.users}
	u, err := svc.EnsureAdmin(ctx)
	if err != nil {
		t.Fatalf("EnsureAdmin must recover from the conflict, got %v", err)
	}
	if u.ID != winner.ID {
		t.Errorf("the losing process must return the winner's row: got id=%d want %d", u.ID, winner.ID)
	}
	if n, err := svc.users.Count(ctx); err != nil || n != 1 {
		t.Errorf("users table must hold exactly one row, got %d (err=%v)", n, err)
	}
}

// hideUsersOnceRepo reports an empty user list on its first ListIDs call and
// delegates everything else, simulating the race where a competitor's insert
// lands between this process's list and save.
type hideUsersOnceRepo struct {
	identity.UserRepository
	hidden bool
}

func (r *hideUsersOnceRepo) ListIDs(ctx context.Context) ([]int64, error) {
	if !r.hidden {
		r.hidden = true
		return nil, nil
	}
	return r.UserRepository.ListIDs(ctx)
}
