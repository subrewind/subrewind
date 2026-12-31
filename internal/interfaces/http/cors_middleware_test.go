// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/identity"
)

// The two origins used by the CORS tests: webOrigin is the whitelisted one
// (matching the "web and API on the same host, different ports" deployment
// shape); otherOrigin verifies the whitelist matches entries exactly.
const (
	webOrigin   = "http://localhost:35307"
	otherOrigin = "http://evil.example:35307"
)

// corsHeaders collects every Access-Control-* response header so tests can
// assert "none at all".
func corsHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		if strings.HasPrefix(k, "Access-Control-") {
			out[k] = strings.Join(v, ",")
		}
	}
	return out
}

// A whitelisted origin on a plain GET with Origin gets the origin echoed,
// credentials allowed, the renewed-token header exposed, and Vary: Origin.
func TestCORSAllowedOriginGetsHeaders(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	req := httptest.NewRequest("GET", "/api/v1/system-info", nil)
	req.Header.Set("Origin", webOrigin)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != webOrigin {
		t.Errorf("Allow-Origin = %q, want the request origin echoed", got)
	}
	if got := h.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("Allow-Credentials = %q, want true (cookie channel needs it)", got)
	}
	if got := h.Get("Access-Control-Expose-Headers"); got != TokenRenewedHeader+", "+requestIDHeader {
		t.Errorf("Expose-Headers = %q, want %s and %s so the page script can read them", got, TokenRenewedHeader, requestIDHeader)
	}
	if got := h.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, must contain Origin (response differs per origin)", got)
	}
	// Never *: in credentials mode the browser rejects the entire response.
	if got := h.Get("Access-Control-Allow-Origin"); got == "*" {
		t.Fatal("Allow-Origin must never be * with credentials")
	}
}

// An origin outside the whitelist gets no CORS headers at all and no 403 — the
// request is processed normally and rejection is left to the browser.
func TestCORSDisallowedOriginGetsNoHeaders(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	for _, origin := range []string{otherOrigin, "http://localhost", "https://localhost:35307"} {
		req := httptest.NewRequest("GET", "/api/v1/system-info", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)

		if rec.Code != 200 {
			t.Errorf("Origin %s: status = %d, want 200 (rejection is the browser's job, not a 403)", origin, rec.Code)
		}
		if hs := corsHeaders(rec.Header()); len(hs) != 0 {
			t.Errorf("Origin %s: must get no CORS headers, got %v", origin, hs)
		}
		if got := rec.Header().Get("Vary"); strings.Contains(got, "Origin") {
			t.Errorf("Origin %s: Vary must not mention Origin when nothing varies, got %q", origin, got)
		}
	}
}

// A preflight (OPTIONS + Access-Control-Request-Method) is answered with 204
// carrying methods, headers, max age, credentials and the origin.
func TestCORSPreflightIsAnswered(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	req := httptest.NewRequest("OPTIONS", "/api/v1/settings", nil)
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Access-Control-Request-Method", "PATCH")
	req.Header.Set("Access-Control-Request-Headers", "content-type,x-custom")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != webOrigin {
		t.Errorf("Allow-Origin = %q", got)
	}
	if got := h.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("Allow-Credentials = %q", got)
	}
	if got := h.Get("Access-Control-Allow-Methods"); got != "GET, POST, PATCH, PUT, DELETE, OPTIONS" {
		t.Errorf("Allow-Methods = %q", got)
	}
	// The requester's declared headers are echoed with their casing preserved;
	// the browser compares them case-insensitively.
	if got := h.Get("Access-Control-Allow-Headers"); got != "content-type,x-custom" {
		t.Errorf("Allow-Headers = %q, want the request headers echoed", got)
	}
	if got := h.Get("Access-Control-Max-Age"); got != corsMaxAge {
		t.Errorf("Max-Age = %q, want %s", got, corsMaxAge)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("preflight must have an empty body, got %q", rec.Body.String())
	}
}

// A preflight that declares no headers gets the default set (Content-Type +
// Authorization); without it the browser would not even allow a JSON body.
func TestCORSPreflightDefaultHeaders(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	req := httptest.NewRequest("OPTIONS", "/api/v1/tokens", nil)
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	got := rec.Header().Get("Access-Control-Allow-Headers")
	for _, want := range []string{"Content-Type", "Authorization"} {
		if !strings.Contains(got, want) {
			t.Errorf("Allow-Headers = %q, must contain %s", got, want)
		}
	}
}

// A preflight from a non-whitelisted origin is not answered, gets no headers, and
// is not a 403 — it falls through. No route is reached here (the contract has no
// OPTIONS), so chi's NotFound giving 405/404 is fine; what matters is the absence
// of every CORS header.
func TestCORSPreflightDisallowedOrigin(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	req := httptest.NewRequest("OPTIONS", "/api/v1/settings", nil)
	req.Header.Set("Origin", otherOrigin)
	req.Header.Set("Access-Control-Request-Method", "PATCH")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code == http.StatusNoContent {
		t.Fatal("preflight from a disallowed origin must not be answered with 204")
	}
	if hs := corsHeaders(rec.Header()); len(hs) != 0 {
		t.Fatalf("must get no CORS headers, got %v", hs)
	}
}

// Preflights must bypass auth: /api/v1/settings sits in the mandatory-auth group
// and OPTIONS carries no token. If the middleware were mounted after auth, these
// would come back 401.
func TestCORSPreflightBypassesAuth(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	for _, path := range []string{"/api/v1/settings", "/api/v1/themes", "/api/v1/tokens", "/api/v1/users/me"} {
		req := httptest.NewRequest("OPTIONS", path, nil)
		req.Header.Set("Origin", webOrigin)
		req.Header.Set("Access-Control-Request-Method", "PATCH")
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Errorf("OPTIONS %s: status = %d, want 204 (preflight must run before auth)", path, rec.Code)
		}
	}
}

// A cross-origin read over the cookie channel: the browser sends the cookie (same
// host different ports is same-site) and the server must accept it and pass auth —
// CORS headers and authentication working simultaneously.
func TestCORSCookieAuthWorksAcrossOrigins(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	_, login := bootstrapAndGetToken(t, s.router)
	cookie := cookieFrom(t, login)

	req := httptest.NewRequest("GET", "/api/v1/users/me", nil)
	req.Header.Set("Origin", webOrigin)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("cookie GET across origins: %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != webOrigin {
		t.Errorf("Allow-Origin = %q, want %s", got, webOrigin)
	}
	if !strings.Contains(rec.Body.String(), `"username"`) {
		t.Errorf("expected the user payload, got %q", rec.Body.String())
	}
}

// Cross-origin cookie-channel writes still go through the CSRF check:
//   - Sec-Fetch-Site: same-site (the real value for same host, different ports) passes;
//   - no origin marker yields 403 with no renewed token in the response (the check
//     runs before renewal).
//
// The CORS whitelist is no substitute for CSRF: the whitelist decides whether the
// browser may read the response, CSRF decides whether the server acts.
func TestCORSCrossOriginWriteStillChecksCSRF(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	_, login := bootstrapAndGetToken(t, s.router)
	cookie := cookieFrom(t, login)

	// No Sec-Fetch-Site and an Origin differing from Host (cross-port): CSRF rejects.
	req := httptest.NewRequest("PATCH", "/api/v1/settings", strings.NewReader(`{"targetLanguage":"en"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", webOrigin)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("cross-origin write without same-site marker: %d, want 403", rec.Code)
	}
	if rec.Header().Get(TokenRenewedHeader) != "" {
		t.Error("a CSRF-rejected request must not receive a renewed token")
	}
	// Even a 403 must carry the CORS headers, otherwise the browser shows the page
	// only an uninformative "CORS error" and debugging is impossible.
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != webOrigin {
		t.Errorf("error responses must still carry Allow-Origin, got %q", got)
	}

	// Real browsers on same host, different ports send Sec-Fetch-Site: same-site → allowed.
	req = httptest.NewRequest("PATCH", "/api/v1/settings", strings.NewReader(`{"targetLanguage":"en"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("cross-origin write with Sec-Fetch-Site: same-site: %d, want 200", rec.Code)
	}
}

// Renewal across origins: the new token is both in the response header (exposed)
// and swapped into the cookie — both channels working.
func TestCORSTokenRenewalAcrossOrigins(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 4 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	_, login := bootstrapAndGetToken(t, s.router)
	cookie := cookieFrom(t, login)

	time.Sleep(1100 * time.Millisecond) // past the renewal interval
	req := httptest.NewRequest("GET", "/api/v1/users/me", nil)
	req.Header.Set("Origin", webOrigin)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	renewed := rec.Header().Get(TokenRenewedHeader)
	if renewed == "" || renewed == cookie.Value {
		t.Fatalf("expected a renewed token in %s", TokenRenewedHeader)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, TokenRenewedHeader) {
		t.Fatalf("renewed header must be exposed to the page script, Expose-Headers = %q", got)
	}
	var fresh *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sr_token" {
			fresh = c
		}
	}
	if fresh == nil {
		t.Fatal("cookie channel must be re-issued a new sr_token cookie")
	}
}

// Requests without an Origin header (same-origin, curl, server to server) get no
// CORS headers even when CORS is enabled — behavior must be identical to the
// disabled case.
func TestCORSNoOriginBehavesAsBefore(t *testing.T) {
	enabled, _ := newTestServerWithCORS(t, []string{webOrigin})
	off, _ := newTestServer(t)

	for _, s := range []*Server{enabled, off} {
		for _, tc := range []struct{ method, path string }{
			{"GET", "/api/v1/system-info"},
			{"GET", "/api/v1/users/me"}, // mandatory-auth endpoint: no token → 401, unrelated to CORS
			{"POST", "/api/v1/tokens"},
		} {
			rec, _ := doJSON(t, s.router, tc.method, tc.path, "", nil, nil, nil)
			want := 200
			if tc.path == "/api/v1/users/me" {
				want = 401
			}
			if tc.path == "/api/v1/tokens" {
				want = 422 // empty body
			}
			if rec.Code != want {
				t.Errorf("%s %s without Origin: %d, want %d", tc.method, tc.path, rec.Code, want)
			}
			if hs := corsHeaders(rec.Header()); len(hs) != 0 {
				t.Errorf("%s %s without Origin: must get no CORS headers, got %v", tc.method, tc.path, hs)
			}
		}
	}
}

// OPTIONS without Access-Control-Request-Method is not a preflight and falls
// through untouched.
func TestCORSPlainOptionsIsNotPreflight(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin})
	req := httptest.NewRequest("OPTIONS", "/api/v1/settings", nil)
	req.Header.Set("Origin", webOrigin)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code == http.StatusNoContent {
		t.Fatal("OPTIONS without Access-Control-Request-Method must not be answered as a preflight")
	}
	// CORS headers for a plain cross-origin request are still added (this is still
	// a request from a whitelisted origin).
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != webOrigin {
		t.Errorf("Allow-Origin = %q, want %s", got, webOrigin)
	}
}

// An empty whitelist (the default) skips the middleware entirely. Requests with
// Origin and preflights alike get no CORS headers and preflights are not answered —
// byte-for-byte the pre-change behavior.
func TestCORSDisabledWhenOriginsEmpty(t *testing.T) {
	s, _ := newTestServerWithCORS(t, nil)
	if s.cors != nil {
		t.Fatal("newCORS(nil) must return nil so Register skips the middleware")
	}

	req := httptest.NewRequest("GET", "/api/v1/system-info", nil)
	req.Header.Set("Origin", webOrigin)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != 200 || len(corsHeaders(rec.Header())) != 0 {
		t.Fatalf("CORS disabled: status %d headers %v", rec.Code, corsHeaders(rec.Header()))
	}

	req = httptest.NewRequest("OPTIONS", "/api/v1/settings", nil)
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Access-Control-Request-Method", "PATCH")
	rec = httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code == http.StatusNoContent {
		t.Fatal("preflight must not be answered when CORS is disabled")
	}
	if hs := corsHeaders(rec.Header()); len(hs) != 0 {
		t.Fatalf("preflight with CORS disabled must get no headers, got %v", hs)
	}
}

// The whitelist matches exactly: scheme, port and casing must all agree (Origin is
// canonically serialized by the browser).
func TestCORSWhitelistIsExactMatch(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{webOrigin, "https://subrewind.example.com"})
	allowed := []string{webOrigin, "https://subrewind.example.com"}
	for _, origin := range allowed {
		req := httptest.NewRequest("GET", "/api/v1/system-info", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("Origin %s: Allow-Origin = %q, want it echoed", origin, got)
		}
	}
	for _, origin := range []string{
		"https://localhost:35307", // different scheme
		"http://localhost",        // different port
		"http://localhost:35307/", // an Origin header never carries a trailing slash
		"http://subrewind.example.com",
	} {
		req := httptest.NewRequest("GET", "/api/v1/system-info", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		if hs := corsHeaders(rec.Header()); len(hs) != 0 {
			t.Errorf("Origin %s: not in whitelist, must get no CORS headers, got %v", origin, hs)
		}
	}
}

// A zero Server (as used by contract_test): Register must not panic and must not
// mount the middleware.
func TestCORSZeroServerRegisterIsSafe(t *testing.T) {
	s := &Server{}
	if s.cors.enabled() {
		t.Fatal("zero Server must report CORS disabled")
	}
	before := len(s.Routes())
	if before == 0 {
		t.Fatal("Routes() must enumerate routes on a zero Server")
	}
}
