// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"testing"

	domainsettings "github.com/subrewind/subrewind/internal/domain/settings"
)

// LoadMap's three states for a service URL when the deployment pre-sets one:
// no row → the deployment value (the container stack's default takes effect
// with no visit to the settings page); a row the user saved → the user's
// value; a row holding "" (the user cleared the field) → "" — the user turns
// the service off and the deployment value must not sneak back in. The global
// is restored so other tests see the untouched state.
func TestLoadMapDeployDefaultsThreeStates(t *testing.T) {
	t.Cleanup(func() { domainsettings.SetDeployDefaults("", "") })
	domainsettings.SetDeployDefaults("http://kokoro:7100", "http://language:7119")
	_, repo, _, ctx := txFixture(t)

	m, err := repo.LoadMap(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m["tts.url"] != "http://kokoro:7100" || m["language.url"] != "http://language:7119" {
		t.Fatalf("no row: tts/language = %q/%q, want the deployment values", m["tts.url"], m["language.url"])
	}
	// Other keys keep their factory default regardless of the injection.
	if m["tts.cacheMaxMB"] != domainsettings.Defaults[domainsettings.KeyTTSCacheMaxMB] {
		t.Errorf("tts.cacheMaxMB = %q, want factory %q", m["tts.cacheMaxMB"], domainsettings.Defaults[domainsettings.KeyTTSCacheMaxMB])
	}

	// A user-saved value wins over the deployment value.
	if err := repo.Put(ctx, 1, domainsettings.KeyTTSURL, "http://mine:9999", "2026"); err != nil {
		t.Fatal(err)
	}
	m, err = repo.LoadMap(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m["tts.url"] != "http://mine:9999" {
		t.Errorf("user row: tts.url = %q, want the user's value", m["tts.url"])
	}
	if m["language.url"] != "http://language:7119" {
		t.Errorf("user row on tts must not affect language.url = %q", m["language.url"])
	}

	// The user clearing the field (what PATCH stores for "") turns the service
	// off even though the deployment pre-configured it.
	if err := repo.Put(ctx, 1, domainsettings.KeyLanguageURL, "", "2026"); err != nil {
		t.Fatal(err)
	}
	m, err = repo.LoadMap(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m["language.url"] != "" {
		t.Errorf("cleared row: language.url = %q, want empty (user's explicit off)", m["language.url"])
	}
	// The other key keeps the user's value across the clear.
	if m["tts.url"] != "http://mine:9999" {
		t.Errorf("clearing language.url must not touch tts.url = %q", m["tts.url"])
	}
}

// Without an injected deployment value nothing changes: the factory default
// (not configured) is what an unset row yields.
func TestLoadMapWithoutDeployDefaultsIsUnchanged(t *testing.T) {
	t.Cleanup(func() { domainsettings.SetDeployDefaults("", "") })
	_, repo, _, ctx := txFixture(t)
	m, err := repo.LoadMap(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m["tts.url"] != "" || m["language.url"] != "" {
		t.Errorf("tts/language = %q/%q, want empty without a deployment default", m["tts.url"], m["language.url"])
	}
}
