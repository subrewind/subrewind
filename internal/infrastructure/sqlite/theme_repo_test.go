// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/theme"
)

// themeFixture creates and migrates the database, seeding two users (owners 1
// and 2) to satisfy the foreign keys.
func themeFixture(t *testing.T) (*ThemeRepository, TxManager, *sql.DB) {
	t.Helper()
	db, err := Open(t.TempDir() + "/theme.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u1','h','2026','2026')`,
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(2,'u2','h','2026','2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return NewThemeRepository(db), NewTxManager(db), db
}

func sampleTokens(seed byte) theme.Tokens {
	t := theme.Tokens{}
	for i, name := range theme.TokenNames {
		v := byte(int(seed) + i)
		t[name] = strings.ToLower("#" + hex2(v) + hex2(v^0x5a) + hex2(v^0xa5))
	}
	return t
}

func hex2(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&0x0f]})
}

func newTheme(t *testing.T, owner domain.OwnerID, name string, mode theme.Mode, seed byte) *theme.Theme {
	t.Helper()
	th, err := theme.NewTheme(owner, name, mode, sampleTokens(seed))
	if err != nil {
		t.Fatalf("NewTheme: %v", err)
	}
	return th
}

func TestThemeRepoSaveInsertAndList(t *testing.T) {
	r, _, db := themeFixture(t)
	ctx := context.Background()

	a := newTheme(t, 1, "落日", theme.ModeLight, 0x10)
	a.Builtin = true // the builtin flag must round-trip with the row
	b := newTheme(t, 1, "暮色", theme.ModeDark, 0x40)
	others := newTheme(t, 2, "落日", theme.ModeLight, 0x70)
	for _, th := range []*theme.Theme{b, a, others} {
		if err := r.Save(ctx, th); err != nil {
			t.Fatalf("Save %q: %v", th.Name, err)
		}
		if th.ID == 0 || th.CreatedAt == "" || th.UpdatedAt == "" {
			t.Errorf("Save must backfill ID and timestamps; got id=%d created=%q updated=%q", th.ID, th.CreatedAt, th.UpdatedAt)
		}
	}
	if a.ID == b.ID {
		t.Errorf("two themes got the same ID %d", a.ID)
	}

	// Inspect the table directly: all columns present, tokens stored as a JSON
	// object whose keys/values match the aggregate. Key order is not asserted
	// because encoding/json emits map keys sorted.
	var name, mode, raw string
	var builtin int
	if err := db.QueryRow(`SELECT name, mode, tokens, builtin FROM themes WHERE id=?`, a.ID).Scan(&name, &mode, &raw, &builtin); err != nil {
		t.Fatal(err)
	}
	if name != "落日" || mode != "light" || builtin != 1 {
		t.Errorf("row = name %q mode %q builtin %d", name, mode, builtin)
	}
	var stored theme.Tokens
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("tokens column is not JSON: %v (%s)", err, raw)
	}
	if len(stored) != len(theme.TokenNames) {
		t.Errorf("stored %d tokens, want %d", len(stored), len(theme.TokenNames))
	}
	for k, v := range a.Tokens {
		if stored[k] != v {
			t.Errorf("stored[%q] = %q, want %q", k, stored[k], v)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM themes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("row count = %d, want 3", n)
	}

	// List isolates by owner, sorts by id, and round-trips every value including
	// the builtin flag.
	got, err := r.List(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != b.ID || got[1].ID != a.ID {
		t.Fatalf("List(1) = %v, want [b a] in insertion order", idsOf(got))
	}
	if got[1].Name != "落日" || got[1].Mode != theme.ModeLight || len(got[1].Tokens) != len(theme.TokenNames) {
		t.Errorf("round-trip mismatch: %+v", got[1])
	}
	if !got[1].Builtin || got[0].Builtin {
		t.Errorf("builtin flag round-trip mismatch: %v.Builtin=%v %v.Builtin=%v", got[0].Name, got[0].Builtin, got[1].Name, got[1].Builtin)
	}
	if got[1].Tokens["--primary"] != sampleTokens(0x10)["--primary"] {
		t.Errorf("token value changed across round-trip: %q", got[1].Tokens["--primary"])
	}
	if got2, _ := r.List(ctx, 2); len(got2) != 1 || got2[0].OwnerID != 2 {
		t.Errorf("List(2) = %v, want one theme owned by 2", idsOf(got2))
	}
	if none, _ := r.List(ctx, 99); len(none) != 0 {
		t.Errorf("List(unknown owner) = %v, want empty", idsOf(none))
	}
}

func TestThemeRepoSaveUpdate(t *testing.T) {
	r, _, db := themeFixture(t)
	ctx := context.Background()
	th := newTheme(t, 1, "old", theme.ModeLight, 0x20)
	if err := r.Save(ctx, th); err != nil {
		t.Fatal(err)
	}
	created := th.CreatedAt
	// Make updated_at differ from created_at (isoNowT is nanosecond-precise, so
	// two writes within the same nanosecond would be equal).
	time.Sleep(2 * time.Millisecond)

	if err := th.Rename("new"); err != nil {
		t.Fatal(err)
	}
	if err := th.SetMode(theme.ModeDark); err != nil {
		t.Fatal(err)
	}
	if err := th.SetTokens(sampleTokens(0x60)); err != nil {
		t.Fatal(err)
	}
	if err := r.Save(ctx, th); err != nil {
		t.Fatalf("update: %v", err)
	}
	if th.CreatedAt != created {
		t.Errorf("update must not touch CreatedAt: was %q, now %q", created, th.CreatedAt)
	}

	var name, mode, raw string
	if err := db.QueryRow(`SELECT name, mode, tokens FROM themes WHERE id=?`, th.ID).Scan(&name, &mode, &raw); err != nil {
		t.Fatal(err)
	}
	if name != "new" || mode != "dark" || !strings.Contains(raw, sampleTokens(0x60)["--primary"]) {
		t.Errorf("row after update = name %q mode %q tokens %s", name, mode, raw)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM themes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("update inserted a new row: count = %d", n)
	}
}

// Updating someone else's theme cannot be located by (id, owner_id), so it must
// return ErrNotFound and leave that row untouched.
func TestThemeRepoUpdateForeignIsNotFound(t *testing.T) {
	r, _, db := themeFixture(t)
	ctx := context.Background()
	th := newTheme(t, 2, "theirs", theme.ModeDark, 0x30)
	if err := r.Save(ctx, th); err != nil {
		t.Fatal(err)
	}
	thief := newTheme(t, 1, "stolen", theme.ModeLight, 0x90)
	thief.ID = th.ID
	err := r.Save(ctx, thief)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM themes WHERE id=?`, th.ID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "theirs" {
		t.Errorf("foreign row was modified: name = %q", name)
	}
}

func TestThemeRepoDuplicateName(t *testing.T) {
	r, _, _ := themeFixture(t)
	ctx := context.Background()
	if err := r.Save(ctx, newTheme(t, 1, "Sunset", theme.ModeLight, 0x10)); err != nil {
		t.Fatal(err)
	}
	// Insert colliding on the name.
	err := r.Save(ctx, newTheme(t, 1, "sunset", theme.ModeDark, 0x20))
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("insert duplicate: err = %v, want domain.ErrConflict", err)
	}
	// Update colliding on the name.
	other := newTheme(t, 1, "Sea", theme.ModeLight, 0x30)
	if err := r.Save(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := other.Rename("SUNSET"); err != nil {
		t.Fatal(err)
	}
	err = r.Save(ctx, other)
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("update to duplicate: err = %v, want domain.ErrConflict", err)
	}
	// The same name under another owner is allowed.
	if err := r.Save(ctx, newTheme(t, 2, "sunset", theme.ModeLight, 0x40)); err != nil {
		t.Errorf("same name for another owner rejected: %v", err)
	}
}

func TestThemeRepoDeleteIsIdempotent(t *testing.T) {
	r, _, db := themeFixture(t)
	ctx := context.Background()
	th := newTheme(t, 1, "gone", theme.ModeLight, 0x10)
	if err := r.Save(ctx, th); err != nil {
		t.Fatal(err)
	}
	// Deleting someone else's ID must neither error nor remove the row.
	if err := r.DeleteByID(ctx, 2, th.ID); err != nil {
		t.Fatalf("foreign delete: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM themes WHERE id=?`, th.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("foreign delete removed the row")
	}
	for range 2 {
		if err := r.DeleteByID(ctx, 1, th.ID); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if err := r.DeleteByID(ctx, 1, 9999); err != nil {
		t.Errorf("deleting an unknown id must be nil, got %v", err)
	}
}

// List / Save called inside a transaction must use the transaction from ctx
// rather than asking the pool for another connection: the pool has 1 connection
// and going straight to db would wait forever. The pass/fail signal is whether a
// timeout-bounded ctx returns in time; taking the wrong path hits the timeout,
// so no sleep-based timing is involved.
func TestThemeRepoInsideTransactionDoesNotDeadlock(t *testing.T) {
	r, tx, _ := themeFixture(t)
	th := newTheme(t, 1, "in-tx", theme.ModeLight, 0x10)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- tx.WithTx(ctx, func(tctx domain.Context) error {
			if _, err := r.List(tctx, 1); err != nil {
				return err
			}
			return r.Save(tctx, th)
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("inside tx: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("repository call inside a transaction did not return: it bypassed the tx connection")
	}
	// The transaction committed, so another connection sees the theme.
	got, err := r.List(context.Background(), 1)
	if err != nil || len(got) != 1 {
		t.Errorf("after commit List = %v, %v", idsOf(got), err)
	}
}

func idsOf(ts []theme.Theme) []int64 {
	out := make([]int64, len(ts))
	for i, t := range ts {
		out[i] = t.ID
	}
	return out
}
