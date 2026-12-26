// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	domainsettings "github.com/subrewind/subrewind/internal/domain/settings"
	"github.com/subrewind/subrewind/internal/domain/theme"
)

// The tests cover TxManager semantics: commit, rollback, nested reuse,
// cross-repository rollback and ctx cancellation. Real SQLite is used — a
// transaction is proven by the values in the database, not by whether methods
// were called.

// txFixture creates and migrates the database, seeding owner 1 to satisfy the
// foreign keys of settings and themes.
func txFixture(t *testing.T) (TxManager, *SettingsRepository, *ThemeRepository, context.Context) {
	t.Helper()
	db, err := Open(t.TempDir() + "/tx.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	return NewTxManager(db), NewSettingsRepository(db), NewThemeRepository(db), context.Background()
}

func TestWithTxCommitsAllWrites(t *testing.T) {
	tx, settings, _, ctx := txFixture(t)

	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		if err := settings.Put(tctx, 1, "tts.url", "http://kokoro:1", "2026"); err != nil {
			return err
		}
		return settings.Put(tctx, 1, "tts.cacheMaxMB", "7", "2026")
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	// Both writes must be committed (read back through the pool). Neither value
	// equals its default, otherwise the test could not distinguish "committed".
	m, err := settings.LoadMap(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m["tts.url"] != "http://kokoro:1" || m["tts.cacheMaxMB"] != "7" {
		t.Errorf("both writes must be committed, got %v", m)
	}
}

func TestWithTxRollsBackEverythingOnFailure(t *testing.T) {
	// The second step fails, so the write already executed in step 1 must roll
	// back with it. LoadMap merges in Defaults (tts.cacheMaxMB defaults to
	// "1024"), so a non-default value is written and the assertion is "still the
	// default after rollback" — writing "1024" would make rollback and no-rollback
	// indistinguishable.
	tx, settings, _, ctx := txFixture(t)

	boom := errors.New("boom")
	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		if err := settings.Put(tctx, 1, "tts.cacheMaxMB", "7", "2026"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx must return fn's error, got %v", err)
	}
	m, err := settings.LoadMap(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m["tts.cacheMaxMB"] != domainsettings.Defaults[domainsettings.KeyTTSCacheMaxMB] {
		t.Errorf("first write must be rolled back, got tts.cacheMaxMB=%q want default %q",
			m["tts.cacheMaxMB"], domainsettings.Defaults[domainsettings.KeyTTSCacheMaxMB])
	}
}

func TestWithTxRollsBackAcrossRepositories(t *testing.T) {
	// Cross-repository: the settings write succeeds, the theme repository then
	// fails, and the settings write must roll back too. This is the shape of
	// "multi-step writes must live or die together", achievable only because the
	// context carries the transaction.
	tx, settings, themes, ctx := txFixture(t)

	boom := errors.New("save failed")
	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		if err := settings.Put(tctx, 1, "tts.url", "http://kokoro:1", "2026"); err != nil {
			return err
		}
		// Updating someone else's theme cannot be located by (id, owner_id) and
		// returns ErrNotFound, which is passed through unchanged.
		th, err := theme.NewTheme(2, "theirs", theme.ModeDark, txTokens())
		if err != nil {
			return err
		}
		th.ID = 9999
		if err := themes.Save(tctx, th); err == nil {
			return boom // if the row were located after all, still fail to force a rollback
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx must return fn's error, got %v", err)
	}
	m, _ := settings.LoadMap(ctx, 1)
	if m["tts.url"] != "" {
		t.Errorf("settings write must be rolled back with the failed theme write, got tts.url=%q", m["tts.url"])
	}
}

func TestWithTxNestedReusesOuterTransaction(t *testing.T) {
	// Nesting: the inner WithTx must not open a new transaction. The pool has a
	// single connection, so a real nested transaction would deadlock; and an
	// inner failure must roll back the whole outer transaction (the inner one
	// must not commit by itself).
	tx, settings, _, ctx := txFixture(t)

	err := tx.WithTx(ctx, func(outer domain.Context) error {
		if err := settings.Put(outer, 1, "tts.cacheMaxMB", "7", "2026"); err != nil {
			return err
		}
		err := tx.WithTx(outer, func(inner domain.Context) error {
			return settings.Put(inner, 1, "tts.url", "http://kokoro:1", "2026")
		})
		if err != nil {
			return err
		}
		return errors.New("outer fails after inner succeeded")
	})
	if err == nil {
		t.Fatal("outer WithTx must fail")
	}
	// The outer failure must roll back what the inner step wrote too.
	m, _ := settings.LoadMap(ctx, 1)
	if m["tts.url"] != "" || m["tts.cacheMaxMB"] != "1024" {
		t.Errorf("inner write must be rolled back with outer, got url=%q cacheMaxMB=%q", m["tts.url"], m["tts.cacheMaxMB"])
	}
}

func TestWithTxRollsBackWhenContextCancelled(t *testing.T) {
	// Cancelling ctx mid-transaction: database/sql rolls back automatically and
	// fn returns ctx.Err().
	tx, settings, _, _ := txFixture(t)
	ctx, cancel := context.WithCancel(context.Background())

	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		if err := settings.Put(tctx, 1, "tts.cacheMaxMB", "7", "2026"); err != nil {
			return err
		}
		cancel()
		return tctx.Err()
	})
	if err == nil {
		t.Fatal("WithTx must fail when ctx is cancelled")
	}
	m, _ := settings.LoadMap(context.Background(), 1)
	if m["tts.cacheMaxMB"] != domainsettings.Defaults[domainsettings.KeyTTSCacheMaxMB] {
		t.Errorf("write must be rolled back on cancel, got tts.cacheMaxMB=%q", m["tts.cacheMaxMB"])
	}
}

func TestReposOutsideTxAreUnaffected(t *testing.T) {
	// Transaction-aware repository methods behave the same outside a
	// transaction: they go through the pool and autocommit.
	_, settings, _, ctx := txFixture(t)
	if err := settings.Put(ctx, 1, "tts.cacheMaxMB", "7", "2026"); err != nil {
		t.Fatal(err)
	}
	m, _ := settings.LoadMap(ctx, 1)
	if m["tts.cacheMaxMB"] != "7" {
		t.Errorf("plain write must be visible, got tts.cacheMaxMB=%q", m["tts.cacheMaxMB"])
	}
}

// txTokens builds a valid full set of theme tokens; the values only need to
// differ from each other.
func txTokens() theme.Tokens {
	t := theme.Tokens{}
	for i, name := range theme.TokenNames {
		t[name] = "#" + hex2(byte(i)) + hex2(byte(i+1)) + hex2(byte(i+2))
	}
	return t
}
