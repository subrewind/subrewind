// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
)

// The tests exercise UserRepository.Save semantics: full-row writes, the version
// optimistic lock, and repository-side timestamp stamping. Conflicts are not
// inferred from return values; two concurrent snapshots actually collide.

func userFixture(t *testing.T) (*UserRepository, context.Context) {
	t.Helper()
	db, err := Open(t.TempDir() + "/user.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	return NewUserRepository(db), context.Background()
}

func mustSave(t *testing.T, r *UserRepository, ctx context.Context, u *identity.User) {
	t.Helper()
	if err := r.Save(ctx, u); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

func TestUserSaveInsertFillsIDAndTimestamp(t *testing.T) {
	r, ctx := userFixture(t)

	u := identity.NewUser("u", "hash")
	mustSave(t, r, ctx, u)

	if u.ID == 0 {
		t.Fatal("insert must assign an ID")
	}
	// Save stamps created_at / updated_at and writes them back to the in-memory
	// object, so neither may be zero.
	if u.CreatedAt.IsZero() || u.UpdatedAt.IsZero() {
		t.Errorf("timestamps must be filled in after insert, got created=%v updated=%v", u.CreatedAt, u.UpdatedAt)
	}
	inDB, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Insert also counts as a write, so both stamps come from the same constant
	// 'now' evaluated inside the statement.
	if !inDB.CreatedAt.Equal(inDB.UpdatedAt) {
		t.Errorf("created_at and updated_at must match on insert: created=%v updated=%v", inDB.CreatedAt, inDB.UpdatedAt)
	}
	if !inDB.CreatedAt.Equal(u.CreatedAt) {
		t.Errorf("in-memory created_at must match the stored one: got=%v db=%v", u.CreatedAt, inDB.CreatedAt)
	}
	if inDB.Version != 0 {
		t.Errorf("a freshly inserted row must have version 0, got %d", inDB.Version)
	}
}

func TestUserSaveUpdateAdvancesVersionAndTimestamp(t *testing.T) {
	r, ctx := userFixture(t)
	u := identity.NewUser("u", "hash")
	mustSave(t, r, ctx, u)

	loaded, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := loaded.UpdatedAt
	loaded.ChangePassword("newhash")
	mustSave(t, r, ctx, loaded)

	inDB, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inDB.PasswordHash != "newhash" {
		t.Errorf("hash must be persisted, got %q", inDB.PasswordHash)
	}
	if inDB.Version != 1 {
		t.Errorf("version must be 1 after one successful update, got %d", inDB.Version)
	}
	// The repository stamps updated_at on every Save; it only has to be monotonic.
	if inDB.UpdatedAt.Before(before) {
		t.Errorf("updated_at must not go backwards: before=%v after=%v", before, inDB.UpdatedAt)
	}
	// RETURNING flushes the row back into the in-memory object (the interfaces
	// layer serializes it directly as a DTO).
	if loaded.Version != inDB.Version || !loaded.UpdatedAt.Equal(inDB.UpdatedAt) {
		t.Errorf("in-memory state must match the database after Save: version %d/%d updated %v/%v",
			loaded.Version, inDB.Version, loaded.UpdatedAt, inDB.UpdatedAt)
	}
}

func TestUserSaveRejectsStaleVersion(t *testing.T) {
	// Two read snapshots write in turn: the first succeeds, the second (with a
	// stale version) must be rejected instead of overwriting the first writer's
	// change — the shape of "device A changes the password while device B logs
	// every device out".
	r, ctx := userFixture(t)
	u := identity.NewUser("u", "hash")
	mustSave(t, r, ctx, u)

	first, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}

	first.ChangePassword("first-writer")
	mustSave(t, r, ctx, first)

	second.RevokeTokensBefore(time.Now().UTC())
	if err := r.Save(ctx, second); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("saving a stale snapshot must return ErrConflict, got %v", err)
	}

	inDB, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inDB.PasswordHash != "first-writer" {
		t.Errorf("the first writer's change must survive, got hash=%q", inDB.PasswordHash)
	}
	if !inDB.TokensRevokedBefore.Equal(time.Unix(0, 0).UTC()) {
		t.Errorf("a rejected write must not persist, got watermark=%v", inDB.TokensRevokedBefore)
	}
}

func TestUserSaveAfterConflictReloadSucceeds(t *testing.T) {
	// The right handling of a conflict is reload-and-replay, not giving up: once
	// the fresh version has been reloaded, Save must succeed.
	r, ctx := userFixture(t)
	u := identity.NewUser("u", "hash")
	mustSave(t, r, ctx, u)

	stale, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh.ChangePassword("fresh-writer")
	mustSave(t, r, ctx, fresh)

	stale.RevokeTokensBefore(time.Now().UTC())
	if err := r.Save(ctx, stale); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("the stale snapshot must be rejected, got %v", err)
	}
	reloaded, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.RevokeTokensBefore(time.Now().UTC())
	mustSave(t, r, ctx, reloaded)

	inDB, err := r.GetByID(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inDB.PasswordHash != "fresh-writer" || inDB.Version != 2 {
		t.Errorf("both changes must survive reload-and-replay: hash=%q version=%d", inDB.PasswordHash, inDB.Version)
	}
}
