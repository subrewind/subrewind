// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/settings"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

func settingsService(t *testing.T) (*SettingsService, *infsq.SettingsRepository) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	repo := infsq.NewSettingsRepository(db)
	return NewSettingsService(repo, domain.RealClock(), infsq.NewTxManager(db)), repo
}

// The post-write hook fires exactly once after a successful Patch — the
// scheduler relies on it to replan from the moment the setting changed.
func TestSettingsOnChangeFiresAfterPatch(t *testing.T) {
	svc, _ := settingsService(t)
	calls := 0
	svc.SetOnChange(func() { calls++ })

	m, err := svc.Patch(context.Background(), 1, map[string]string{
		string(settings.KeyScanRescan): "custom:10",
		string(settings.KeySearchMode): "exact",
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("hook calls = %d, want 1 after a successful two-key PATCH", calls)
	}
	if m[string(settings.KeyScanRescan)] != "custom:10" || m[string(settings.KeySearchMode)] != "exact" {
		t.Errorf("returned map must be the post-write snapshot, got %v", m)
	}
}

// A rejected PATCH (unknown key, bad value, read-only key) writes nothing and
// never fires the hook: the scheduler must not replan for a change that did
// not happen.
func TestSettingsOnChangeSilentOnRejectedPatch(t *testing.T) {
	svc, repo := settingsService(t)
	calls := 0
	svc.SetOnChange(func() { calls++ })

	for name, m := range map[string]map[string]string{
		"unknown key":     {"nope": "x"},
		"invalid value":   {string(settings.KeyScanRescan): "sometime"},
		"read-only key":   {string(settings.KeyLemmaProcessor): "en/x"},
		"mixed with good": {string(settings.KeySearchMode): "exact", "nope": "x"},
	} {
		if _, err := svc.Patch(context.Background(), 1, m); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if calls != 0 {
		t.Errorf("hook calls = %d, want 0 for rejected PATCHes", calls)
	}
	// The "mixed" case must not have written its valid key either.
	got, err := repo.LoadMap(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got[string(settings.KeySearchMode)] != "lemma" {
		t.Errorf("a rejected PATCH must leave the default in place, got search.defaultMode=%q", got[string(settings.KeySearchMode)])
	}
}

// No hook injected is the normal state of a bare construction: Patch still
// works and nothing panics.
func TestSettingsNoHookIsFine(t *testing.T) {
	svc, _ := settingsService(t)
	if _, err := svc.Patch(context.Background(), 1, map[string]string{string(settings.KeySearchMode): "exact"}); err != nil {
		t.Fatalf("Patch without a hook: %v", err)
	}
	// Setting the hook to nil afterwards must also be harmless.
	svc.SetOnChange(nil)
	if _, err := svc.Patch(context.Background(), 1, map[string]string{string(settings.KeySearchMode): "lemma"}); err != nil {
		t.Fatalf("Patch with a nil hook: %v", err)
	}
}

// Put bypasses the PATCH whitelist (the lemma rebuild job writes the read-only
// lemmaProcessor key through it) and, unlike Patch, fires no hook.
func TestSettingsPutBypassesWhitelistWithoutHook(t *testing.T) {
	svc, _ := settingsService(t)
	calls := 0
	svc.SetOnChange(func() { calls++ })

	if _, err := svc.Patch(context.Background(), 1, map[string]string{string(settings.KeyLemmaProcessor): "en/spacy-1"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("lemmaProcessor must be read-only through PATCH, got %v", err)
	}
	if err := svc.Put(context.Background(), 1, settings.KeyLemmaProcessor, "en/spacy-1", "2026"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	m, err := svc.LoadMap(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if m[string(settings.KeyLemmaProcessor)] != "en/spacy-1" {
		t.Errorf("lemmaProcessor = %q, want the Put value", m[string(settings.KeyLemmaProcessor)])
	}
	if calls != 0 {
		t.Errorf("Put is a job-internal write, hook calls = %d, want 0", calls)
	}
}
