// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/settings"
)

// The deployment's fallback URLs surface on the settings page (GET /settings)
// so the web client shows what the server is pointed at, and the user can
// override or clear them: PATCH "" stores "" and GET then shows "" — the
// service is off, the deployment value does not come back. The global is
// restored so other tests see the untouched state.
func TestSettingsExposeDeployDefaultsAndUserClearWins(t *testing.T) {
	t.Cleanup(func() { settings.SetDeployDefaults("", "") })
	settings.SetDeployDefaults("http://kokoro:7100", "http://language:7119")
	s, _ := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)

	get := func() map[string]any {
		t.Helper()
		rec, body := doJSON(t, s.router, http.MethodGet, "/api/v1/settings", token, nil, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get settings: %d %v", rec.Code, body)
		}
		return body
	}
	body := get()
	if tts, _ := body["tts"].(map[string]any); tts["url"] != "http://kokoro:7100" {
		t.Errorf("tts.url with deploy default = %v, want http://kokoro:7100", tts["url"])
	}
	if lang, _ := body["language"].(map[string]any); lang["url"] != "http://language:7119" {
		t.Errorf("language.url with deploy default = %v, want http://language:7119", lang["url"])
	}

	// The user overrides one and clears the other.
	rec, body := doJSON(t, s.router, http.MethodPatch, "/api/v1/settings", token,
		map[string]any{"tts": map[string]any{"url": "http://mine:9999"}, "language": map[string]any{"url": ""}}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch settings: %d %v", rec.Code, body)
	}
	body = get()
	if tts, _ := body["tts"].(map[string]any); tts["url"] != "http://mine:9999" {
		t.Errorf("tts.url after user override = %v, want http://mine:9999", tts["url"])
	}
	if lang, _ := body["language"].(map[string]any); lang["url"] != "" {
		t.Errorf("language.url after user clear = %v, want empty (user's explicit off beats the deploy default)", lang["url"])
	}
}
