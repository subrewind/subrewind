// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
)

// mintExpiredToken signs a token with the fixture's secret and clock, issued
// far enough in the past that the 1h test TTL has run out. It is a well-formed
// JWT the middleware would otherwise verify — exactly what a browser holds
// from an auth-on deployment that has since expired.
func mintExpiredToken(t *testing.T) string {
	t.Helper()
	issuer := infauth.NewJWTIssuer([]byte("test-secret-key-32-bytes-padding!"))
	u := identity.NewUser("admin", "unused")
	u.ID = 1
	tok, _, err := issuer.Issue(u, tokenPolicyForTests.TTL, domain.RealClock().Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("mint expired token: %v", err)
	}
	return tok
}

// Tests for the auth-off mode (SUBREWIND_AUTH=off, the default). The fixture
// seeds the built-in admin and builds the Authenticator with its ID, exactly as
// runServe does; every request then runs as that user with no token at all.
// The contract is untouched: the same routes answer, just without the 401.

// newAuthOffServer is newTestServer with the built-in admin seeded and the
// middleware letting every request through as that user. The override is
// package-level, so it is reset on cleanup to keep the default for later tests.
func newAuthOffServer(t *testing.T) (*Server, *application.App) {
	t.Helper()
	authDisabledOverride = true
	t.Cleanup(func() { authDisabledOverride = false })
	s, app, _ := newTestServerWithDBAndCORS(t, domain.RealClock(), nil)
	return s, app
}

// The same routes TestProtectedEndpointsRequireAuth proves to 401 without a
// token must all let a token-less request through; none may answer 401.
func TestAuthOffProtectedRoutesNeedNoToken(t *testing.T) {
	s, _ := newAuthOffServer(t)
	endpoints := []struct{ method, path string }{
		{"GET", "/api/v1/users/me"},
		{"GET", "/api/v1/settings"},
		{"GET", "/api/v1/themes"},
		{"POST", "/api/v1/grammar/parse"},
		{"POST", "/api/v1/tts/speech"},
		{"DELETE", "/api/v1/tokens"},
		{"GET", "/api/v1/search"},
		{"GET", "/api/v1/media-directories"},
		{"GET", "/api/v1/jobs"},
		{"GET", "/api/v1/videos"},
		{"GET", "/api/v1/videos/1/stream"},
		{"GET", "/api/v1/videos/1/play/abc/index.m3u8"},
		{"GET", "/api/v1/subtitle-sets/1/cues"},
	}
	for _, e := range endpoints {
		rec, _ := doJSON(t, s.router, e.method, e.path, "", nil, nil, nil)
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("%s %s must not require a token when auth is off, got 401", e.method, e.path)
		}
	}
}

// A browser may still hold a stale Bearer header or an expired sr_token cookie
// from an earlier auth-on deployment. The pass-through sits before token
// parsing, so none of them may lock the user out.
func TestAuthOffStaleTokenStillPasses(t *testing.T) {
	s, _ := newAuthOffServer(t)

	// An expired JWT: signed by the same issuer long ago, iat before now-TTL.
	stale := mintExpiredToken(t)
	cases := []struct {
		name   string
		token  string
		cookie *http.Cookie
	}{
		{"garbage bearer", "not-a-jwt", nil},
		{"expired bearer", stale, nil},
		{"garbage cookie", "", &http.Cookie{Name: "sr_token", Value: "garbage"}},
		{"expired cookie", "", &http.Cookie{Name: "sr_token", Value: stale}},
	}
	for _, tc := range cases {
		rec, body := doJSON(t, s.router, "GET", "/api/v1/users/me", tc.token, nil, tc.cookie, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: GET /users/me = %d, want 200", tc.name, rec.Code)
			continue
		}
		if body["username"] != "admin" {
			t.Errorf("%s: username = %v, want admin", tc.name, body["username"])
		}
	}
}

// system-info's owner-scoped fields must reflect the seeded admin, and the
// account is already bootstrapped: there is nothing for the user to create.
func TestAuthOffSystemInfoBootstrapped(t *testing.T) {
	s, _ := newAuthOffServer(t)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/system-info", "", nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("system-info: %d", rec.Code)
	}
	if body["userBootstrapped"] != true {
		t.Errorf("userBootstrapped = %v, want true: the admin row exists", body["userBootstrapped"])
	}
}

// POST /users is contract behavior and stays: with the admin already there a
// second account is a conflict, exactly as it is under auth on.
func TestAuthOffCreateUserConflicts(t *testing.T) {
	s, _ := newAuthOffServer(t)
	rec, _ := doJSON(t, s.router, "POST", "/api/v1/users", "",
		map[string]string{"username": "bob", "password": "password123"}, nil, nil)
	if rec.Code != http.StatusConflict {
		t.Errorf("POST /users = %d, want 409: the admin row already exists", rec.Code)
	}
}

// The preset themes are seeded by the after-bootstrap hook EnsureAdmin runs;
// the very first GET /themes must already list them.
func TestAuthOffThemesSeeded(t *testing.T) {
	s, _ := newAuthOffServer(t)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/themes", "", nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /themes: %d", rec.Code)
	}
	items, _ := body["items"].([]any)
	if len(items) == 0 {
		t.Fatal("the built-in themes must be seeded on startup, got an empty list")
	}
}

// CSRF protects cookie-channel writes under auth on. With auth off there is no
// cookie to speak of, so a write carrying none of the CSRF headers must pass.
func TestAuthOffIgnoresCSRFHeaders(t *testing.T) {
	s, _ := newAuthOffServer(t)
	stale := &http.Cookie{Name: "sr_token", Value: "stale"}
	rec, _ := doJSON(t, s.router, "PATCH", "/api/v1/settings", "",
		map[string]any{"targetLanguage": "en"}, stale, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("PATCH /settings without Sec-Fetch-Site = %d, want 200", rec.Code)
	}
}

// DELETE /tokens is still mounted and still answers 204; it just changes
// nothing about access, so the next request keeps working.
func TestAuthOffLogoutIsHarmless(t *testing.T) {
	s, _ := newAuthOffServer(t)
	rec, _ := doJSON(t, s.router, "DELETE", "/api/v1/tokens", "", nil, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /tokens = %d, want 204", rec.Code)
	}
	rec, body := doJSON(t, s.router, "GET", "/api/v1/users/me", "", nil, nil, nil)
	if rec.Code != http.StatusOK || body["username"] != "admin" {
		t.Errorf("after logout GET /users/me = %d %v, want 200 admin", rec.Code, body)
	}
}
