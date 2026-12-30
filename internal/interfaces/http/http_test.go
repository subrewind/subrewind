// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	"github.com/subrewind/subrewind/internal/domain/language"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
	"github.com/subrewind/subrewind/internal/infrastructure/platform"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
	infsub "github.com/subrewind/subrewind/internal/infrastructure/subtitle"
)

// extensionPathOverride lets a single test point the extension download at a
// zip (see extension_test.go). Empty = the endpoint answers 404, which is also
// the default: the other tests do not care about the package and must not
// change with whatever zip happens to be on the machine. Tests never run in
// parallel, so a package-level override is safe.
var extensionPathOverride string

// newTestServer builds a fully wired test server (temporary database, real clock).
func newTestServer(t *testing.T) (*Server, *application.App) {
	t.Helper()
	return newTestServerWithClock(t, domain.RealClock())
}

// tokenPolicyForTests is the default token lifetime used by tests: 1h TTL with
// renewal after 30m. Much shorter than production, but it exercises the same
// issue / verify / renew logic.
var tokenPolicyForTests = identity.TokenPolicy{TTL: time.Hour, RenewAfter: 30 * time.Minute}

// tokenPolicyOverride lets an individual test use a shorter policy (for testing
// real expiry). Each test builds its own httptest server and tests do not run in
// parallel, so a package-level override is safe.
var tokenPolicyOverride *identity.TokenPolicy

// authDisabledOverride lets a test build the server the way SUBREWIND_AUTH=off
// does in production: the built-in admin is seeded and every request runs as
// that user (see auth_disabled_test.go). False, the default, keeps the token
// flow on so the existing auth tests are unaffected. Same package-level override
// pattern and same "tests never run in parallel" condition as above.
var authDisabledOverride bool

// newTestServerWithClock is newTestServer with an injected clock, for time-dependent
// logic.
func newTestServerWithClock(t *testing.T, clock domain.Clock) (*Server, *application.App) {
	t.Helper()
	s, app, _ := newTestServerWithDB(t, clock)
	return s, app
}

// newTestServerWithDB is newTestServerWithClock but also hands out the underlying
// *sql.DB, for tests that need to seed data with no HTTP entry point yet. CORS is
// disabled (corsOrigins nil), matching the default deployment; cross-origin tests
// use newTestServerWithCORS.
func newTestServerWithDB(t *testing.T, clock domain.Clock) (*Server, *application.App, *sql.DB) {
	t.Helper()
	return newTestServerWithDBAndCORS(t, clock, nil)
}

// newTestServerWithCORS is newTestServer with the CORS middleware enabled and a
// given whitelist (used by cors_middleware_test.go).
func newTestServerWithCORS(t *testing.T, corsOrigins []string) (*Server, *application.App) {
	t.Helper()
	s, app, _ := newTestServerWithDBAndCORS(t, domain.RealClock(), corsOrigins)
	return s, app
}

func newTestServerWithDBAndCORS(t *testing.T, clock domain.Clock, corsOrigins []string) (*Server, *application.App, *sql.DB) {
	t.Helper()
	// The English processor is registered for the whole test binary: system-info
	// lists its tag and lemma search needs its Identity to compare against the
	// stored one. Without it the search would always be degraded and the
	// handshake would report no languages.
	reg := language.NewRegistry()
	reg.Register(inflang.New())
	language.SetDefaultRegistry(reg)

	db, err := infsq.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	repos := &application.Repos{
		Users:      infsq.NewUserRepository(db),
		Dirs:       infsq.NewMediaDirectoryRepository(db),
		Videos:     infsq.NewVideoRepository(db),
		Candidates: infsq.NewSubtitleCandidateRepository(db),
		Sets:       infsq.NewSubtitleSetRepository(db),
		Cues:       infsq.NewCueRepository(db),
		Jobs:       infsq.NewJobRepository(db),
		Settings:   infsq.NewSettingsRepository(db),
		Searcher:   infsq.NewSearcher(db),
		Themes:     infsq.NewThemeRepository(db),
		// The online-video repository and the platform adapters are wired like
		// production (cmd/subrewind), so App.Capture / App.Online are built and
		// the capture / list / delete endpoints run for real; the adapters also
		// let search build the external link of an online hit.
		Online:   infsq.NewOnlineRepository(db),
		Adapters: platform.Adapters,
		Tx:       infsq.NewTxManager(db),
	}
	hasher := infauth.NewArgon2Hasher()
	issuer := infauth.NewJWTIssuer([]byte("test-secret-key-32-bytes-padding!"))
	policy := tokenPolicyForTests
	if tokenPolicyOverride != nil {
		policy = *tokenPolicyOverride
	}
	app := application.NewApp(repos, nil, nil, infsub.NewParser(), infsub.NewDetector(), hasher, issuer, clock, policy, 4)
	// The directory picker with no well-known locations: the picker endpoints
	// work (empty roots, nothing browsable) without touching the machine's real
	// ~/Movies or /Volumes. Tests that need a root call SetFsBrowse again with
	// a temporary directory.
	app.SetFsBrowse(nil, nil)
	var ownerID int64
	if authDisabledOverride {
		admin, err := app.Users.EnsureAdmin(context.Background())
		if err != nil {
			t.Fatalf("seed built-in admin: %v", err)
		}
		ownerID = admin.ID
	}
	authn := NewAuthenticator(app, "false", nil, ownerID)
	server := NewServer(app, authn, corsOrigins)
	server.SetExtensionPath(extensionPathOverride)
	mux := chi.NewRouter()
	server.Register(mux)
	server.router = mux
	return server, app, db
}

func doJSON(t *testing.T, mux chi.Router, method, path, token string, body any, cookie *http.Cookie, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	if strings.Contains(rec.Header().Get("Content-Type"), "json") {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

func TestFullAuthFlow(t *testing.T) {
	s, _ := newTestServer(t)

	// system-info needs no auth.
	rec, body := doJSON(t, s.router, "GET", "/api/v1/system-info", "", nil, nil, nil)
	if rec.Code != 200 || body["contractVersion"] != application.ContractVersion {
		t.Fatalf("system-info: %d %v", rec.Code, body)
	}
	// Handshake fields: server version, bootstrap state, supported languages (only English).
	if body["serverVersion"] != application.ServerVersion || body["userBootstrapped"] != false {
		t.Errorf("system-info fields: %v", body)
	}
	if langs, ok := body["languages"].([]any); !ok || len(langs) != 1 || langs[0] != "en" {
		t.Errorf("languages = %v, want [en]", body["languages"])
	}

	// Account creation.
	rec, body = doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "alice", "password": "password123"}, nil, nil)
	if rec.Code != 201 || body["username"] != "alice" {
		t.Fatalf("create user: %d %v", rec.Code, body)
	}
	// A second account must be a 409.
	rec, _ = doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "bob", "password": "password123"}, nil, nil)
	if rec.Code != 409 {
		t.Fatalf("duplicate user must 409, got %d", rec.Code)
	}

	// Token issuance.
	rec, body = doJSON(t, s.router, "POST", "/api/v1/tokens", "", map[string]string{"username": "alice", "password": "password123"}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("token: %d %v", rec.Code, body)
	}
	token, _ := body["accessToken"].(string)
	if token == "" {
		t.Fatal("token empty")
	}
	// Set-Cookie check.
	setCookie := rec.Header().Get("Set-Cookie")
	if !strings.Contains(setCookie, "sr_token=") || !strings.Contains(setCookie, "HttpOnly") || !strings.Contains(setCookie, "SameSite=Strict") || !strings.Contains(setCookie, "Path=/api") {
		t.Fatalf("Set-Cookie = %q", setCookie)
	}

	// Bearer channel.
	rec, body = doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 200 || body["username"] != "alice" {
		t.Fatalf("bearer me: %d %v", rec.Code, body)
	}

	// Cookie channel (read).
	srCookie := &http.Cookie{Name: "sr_token", Value: token}
	rec, body = doJSON(t, s.router, "GET", "/api/v1/users/me", "", nil, srCookie, nil)
	if rec.Code != 200 || body["username"] != "alice" {
		t.Fatalf("cookie me: %d %v", rec.Code, body)
	}

	// Cookie-channel write without Sec-Fetch-Site → 403 (CSRF).
	rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", "", map[string]any{"targetLanguage": "en"}, srCookie, nil)
	if rec.Code != 403 {
		t.Fatalf("CSRF must 403, got %d", rec.Code)
	}
	// With Sec-Fetch-Site: same-origin → allowed.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/settings", "", map[string]any{"targetLanguage": "en"}, srCookie, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if rec.Code != 200 {
		t.Fatalf("CSRF ok must 200, got %d %v", rec.Code, body)
	}
	// A matching Origin is allowed too.
	req := httptest.NewRequest("PATCH", "/api/v1/settings", bytes.NewReader([]byte(`{}`)))
	req.Host = "example.com"
	req.AddCookie(srCookie)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	rec2 := httptest.NewRecorder()
	s.router.ServeHTTP(rec2, req)
	if rec2.Code == 403 {
		// 403 is only expected when the host does not match; here origin == host.
		t.Fatalf("matching Origin should pass, got %d", rec2.Code)
	}

	// Wrong password → 401.
	rec, _ = doJSON(t, s.router, "POST", "/api/v1/tokens", "", map[string]string{"username": "alice", "password": "wrongpass12"}, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("wrong password must 401, got %d", rec.Code)
	}

	// Logout everywhere: watermark revocation.
	rec, _ = doJSON(t, s.router, "DELETE", "/api/v1/tokens", token, nil, nil, nil)
	if rec.Code != 204 {
		t.Fatalf("logout: %d", rec.Code)
	}
	rec, _ = doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("revoked token must 401, got %d", rec.Code)
	}
}

func TestProtectedEndpointsRequireAuth(t *testing.T) {
	s, _ := newTestServer(t)
	endpoints := []struct{ method, path string }{
		{"GET", "/api/v1/users/me"},
		{"GET", "/api/v1/settings"},
		{"GET", "/api/v1/themes"},
		{"POST", "/api/v1/grammar/parse"},
		{"POST", "/api/v1/tts/speech"},
		{"DELETE", "/api/v1/tokens"},
		{"GET", "/api/v1/search"},
		{"GET", "/api/v1/media-directories"},
		{"GET", "/api/v1/fs/roots"},
		{"GET", "/api/v1/fs/browse?path=/"},
		{"GET", "/api/v1/jobs"},
		{"GET", "/api/v1/videos"},
		{"GET", "/api/v1/videos/1/stream"},
		{"GET", "/api/v1/videos/1/play/abc/index.m3u8"},
		{"GET", "/api/v1/subtitle-sets/1/cues"},
	}
	for _, e := range endpoints {
		rec, _ := doJSON(t, s.router, e.method, e.path, "", nil, nil, nil)
		if rec.Code != 401 {
			t.Errorf("%s %s without token must 401, got %d", e.method, e.path, rec.Code)
		}
	}
}

func TestErrorBodyFormat(t *testing.T) {
	s, _ := newTestServer(t)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/users/me", "invalid-token", nil, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("invalid token: %d", rec.Code)
	}
	if body["code"] == nil || body["message"] == nil {
		t.Fatalf("error body format wrong: %v", body)
	}
	if len(body) != 2 {
		t.Errorf("error body must be exactly {code,message}, got %v", body)
	}
}

func TestSettingsValidation(t *testing.T) {
	s, _ := newTestServer(t)
	// Create the account and take a token.
	_, _ = doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "a", "password": "password123"}, nil, nil)
	rec, body := doJSON(t, s.router, "POST", "/api/v1/tokens", "", map[string]string{"username": "a", "password": "password123"}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d %v", rec.Code, body)
	}
	token := body["accessToken"].(string)

	// Default shape: every contract key, booleans as real booleans.
	rec, body = doJSON(t, s.router, "GET", "/api/v1/settings", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("get settings: %d %v", rec.Code, body)
	}
	if body["targetLanguage"] != "en" {
		t.Errorf("targetLanguage default = %v, want en", body["targetLanguage"])
	}
	scan, _ := body["scan"].(map[string]any)
	for _, key := range []string{"autoNext", "quickFingerprint", "indexEmbedded"} {
		v, isBool := scan[key].(bool)
		if !isBool {
			t.Errorf("scan.%s must be JSON boolean, got %T (%v)", key, scan[key], scan[key])
			continue
		}
		// Defaults: only autoNext is on.
		if want := key == "autoNext"; v != want {
			t.Errorf("scan.%s default = %v, want %v", key, v, want)
		}
	}
	if scan["rescanInterval"] != "off" || scan["importLanguages"] != "target" {
		t.Errorf("scan string defaults = %v", scan)
	}
	if search, _ := body["search"].(map[string]any); search["defaultMode"] != "lemma" {
		t.Errorf("search.defaultMode default = %v, want lemma", search)
	}
	if _, ok := body["lemmaProcessor"]; !ok {
		t.Errorf("lemmaProcessor (read-only) must still be present in the shape: %v", body)
	}

	// A valid PATCH: a nested object is flattened key by key and an integer JSON
	// number round-trips as an integer.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{
		"targetLanguage": "en",
		"search":         map[string]string{"defaultMode": "exact"},
		"tts":            map[string]any{"cacheMaxMB": 512},
	}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("patch settings: %d %v", rec.Code, body)
	}
	if search, _ := body["search"].(map[string]any); search["defaultMode"] != "exact" {
		t.Errorf("settings not applied: %v", body)
	}
	tts, _ := body["tts"].(map[string]any)
	if tts["cacheMaxMB"] != float64(512) {
		t.Errorf("cacheMaxMB must round-trip as integer, got %v (%T)", tts["cacheMaxMB"], tts["cacheMaxMB"])
	}
	// A partial nested PATCH leaves the sibling keys untouched and booleans
	// stay booleans after being flipped.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{
		"scan": map[string]any{"quickFingerprint": true, "indexEmbedded": true},
	}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("patch bools: %d %v", rec.Code, body)
	}
	scan, _ = body["scan"].(map[string]any)
	for _, key := range []string{"quickFingerprint", "indexEmbedded"} {
		if v, ok := scan[key].(bool); !ok || !v {
			t.Errorf("scan.%s must be true (bool), got %v (%T)", key, scan[key], scan[key])
		}
	}
	if v, ok := scan["autoNext"].(bool); !ok || !v {
		t.Errorf("autoNext untouched by a partial scan patch, got %v", scan["autoNext"])
	}

	// Unregistered keys → 422; lemmaProcessor is read-only → 422.
	for _, bad := range []map[string]any{
		{"hackkey": "x"},
		{"scan": map[string]any{"hackkey": true}},
		{"lemmaProcessor": "en/x"},
	} {
		rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", token, bad, nil, nil)
		if rec.Code != 422 {
			t.Errorf("unknown key %v must 422, got %d", bad, rec.Code)
		}
	}

	// Invalid value → 422.
	rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", token, map[string]any{"targetLanguage": "fr"}, nil, nil)
	if rec.Code != 422 {
		t.Fatalf("invalid value must 422, got %d", rec.Code)
	}
	// rescanInterval: legal values pass (the scheduler parses them), illegal ones 422.
	for _, v := range []string{"off", "hourly", "daily", "weekly", "custom:3600"} {
		rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", token,
			map[string]any{"scan": map[string]any{"rescanInterval": v}}, nil, nil)
		if rec.Code != 200 {
			t.Errorf("rescanInterval %q must be accepted, got %d", v, rec.Code)
		}
	}
	for _, v := range []string{"never", "custom:", "custom:0", "custom:-5", "custom:abc", "Custom:60"} {
		rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", token,
			map[string]any{"scan": map[string]any{"rescanInterval": v}}, nil, nil)
		if rec.Code != 422 {
			t.Errorf("rescanInterval %q must 422, got %d", v, rec.Code)
		}
	}
	rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", token,
		map[string]any{"search": map[string]any{"defaultMode": "regex"}}, nil, nil)
	if rec.Code != 422 {
		t.Errorf("defaultMode=regex must 422, got %d", rec.Code)
	}
	// Bodies that are not an object, an array or a string value → 422 (not 500).
	for _, raw := range []json.RawMessage{json.RawMessage(`{not json`), json.RawMessage(`[]`), json.RawMessage(`"str"`)} {
		rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/settings", token, raw, nil, nil)
		if rec.Code != 422 {
			t.Errorf("malformed body %s must 422, got %d", raw, rec.Code)
		}
	}
}

// GET /search: an empty q or a bare wildcard is 422.
func TestSearchEndpointValidation(t *testing.T) {
	s, _ := newTestServer(t)
	doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "a", "password": "password123"}, nil, nil)
	_, body := doJSON(t, s.router, "POST", "/api/v1/tokens", "", map[string]string{"username": "a", "password": "password123"}, nil, nil)
	token := body["accessToken"].(string)

	rec, _ := doJSON(t, s.router, "GET", "/api/v1/search", token, nil, nil, nil)
	if rec.Code != 422 {
		t.Errorf("empty q must 422, got %d", rec.Code)
	}
	rec, _ = doJSON(t, s.router, "GET", "/api/v1/search?q=...", token, nil, nil, nil)
	if rec.Code != 422 {
		t.Errorf("pure wildcard must 422, got %d", rec.Code)
	}
}

// GET /system-info carries the lemma index progress; an empty database reports
// 0/0 as known.
func TestSystemInfoLemmaIndex(t *testing.T) {
	s, _ := newTestServer(t)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/system-info", "", nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("system-info: %d", rec.Code)
	}
	li, ok := body["lemmaIndex"].(map[string]any)
	if !ok {
		t.Fatalf("lemmaIndex missing: %v", body)
	}
	total, _ := li["total"].(float64)
	done, _ := li["done"].(float64)
	if int(total) != 0 || int(done) != 0 {
		t.Errorf("empty db lemmaIndex = %v, want 0/0", li)
	}
}

// A public endpoint with an invalid token must still serve: browsers keep sending
// the old cookie to system-info (the login page uses its userBootstrapped flag to
// choose signup vs login), and blocking it with 401 once the token is revoked or
// expired would lock the login page shut — a lockout outside what the user can fix,
// resolvable only by changing the server.
func TestSystemInfoWithInvalidTokenStillServes(t *testing.T) {
	s, _ := newTestServer(t)
	stale := &http.Cookie{Name: "sr_token", Value: "revoked-or-garbage"}
	rec, _ := doJSON(t, s.router, "GET", "/api/v1/system-info", "", nil, stale, nil)
	if rec.Code != 200 {
		t.Fatalf("system-info with invalid token: %d, want 200 (invalid token must behave like no token on public endpoints)", rec.Code)
	}
	// Counterpart: the same invalid token on a mandatory-auth endpoint must be 401,
	// confirming the pass-through happens only on the public channel.
	rec, _ = doJSON(t, s.router, "GET", "/api/v1/users/me", "", nil, stale, nil)
	if rec.Code != 401 {
		t.Errorf("users/me with invalid token: %d, want 401", rec.Code)
	}
}

// system-info's userBootstrapped flips once the account is created.
func TestSystemInfoBootstrappedFlips(t *testing.T) {
	s, _ := newTestServer(t)
	_, body := doJSON(t, s.router, "GET", "/api/v1/system-info", "", nil, nil, nil)
	if body["userBootstrapped"] != false {
		t.Fatalf("before bootstrap: %v", body["userBootstrapped"])
	}
	doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "u", "password": "password123"}, nil, nil)
	_, body = doJSON(t, s.router, "GET", "/api/v1/system-info", "", nil, nil, nil)
	if body["userBootstrapped"] != true {
		t.Fatalf("after bootstrap: %v", body["userBootstrapped"])
	}
}

func TestVerifyTokenWatermarkAfterLogout(t *testing.T) {
	s, _ := newTestServer(t)
	doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "u", "password": "password123"}, nil, nil)
	_, body := doJSON(t, s.router, "POST", "/api/v1/tokens", "", map[string]string{"username": "u", "password": "password123"}, nil, nil)
	token := body["accessToken"].(string)
	// Logout (raise the watermark).
	doJSON(t, s.router, "DELETE", "/api/v1/tokens", token, nil, nil, nil)
	// The VerifyToken single-parse path: the old token is 401.
	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("token before watermark must 401, got %d", rec.Code)
	}
}

// bootstrapAndGetToken creates the account and issues a token, returning the
// bearer token and the login response.
func bootstrapAndGetToken(t *testing.T, mux chi.Router) (string, *httptest.ResponseRecorder) {
	t.Helper()
	rec, _ := doJSON(t, mux, "POST", "/api/v1/users", "", map[string]string{"username": "u", "password": "password123"}, nil, nil)
	if rec.Code != 201 {
		t.Fatalf("create user: %d", rec.Code)
	}
	rec, body := doJSON(t, mux, "POST", "/api/v1/tokens", "", map[string]string{"username": "u", "password": "password123"}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("token: %d", rec.Code)
	}
	return body["accessToken"].(string), rec
}

// cookieFrom extracts the sr_token cookie from a login response.
func cookieFrom(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sr_token" {
			return c
		}
	}
	t.Fatal("sr_token cookie missing")
	return nil
}

// Within the renewal interval: no renewed token in the response, cookie untouched.
func TestTokenRenewalNotBeforeInterval(t *testing.T) {
	s, _ := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)

	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if h := rec.Header().Get(TokenRenewedHeader); h != "" {
		t.Fatalf("must not renew before the interval, got header")
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("bearer request must not set cookie: %q", rec.Header().Get("Set-Cookie"))
	}
}

// Past the renewal interval: the response header carries a new token that works
// with a reset lifetime, while the old token stays valid until its own expiry.
func TestTokenRenewalAfterInterval(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 4 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, _ := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)

	time.Sleep(1100 * time.Millisecond) // past the renewal interval
	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	renewed := rec.Header().Get(TokenRenewedHeader)
	if renewed == "" || renewed == token {
		t.Fatalf("expected a new token in %s", TokenRenewedHeader)
	}
	// The renewed token must work.
	if rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", renewed, nil, nil, nil); rec.Code != 200 {
		t.Fatalf("renewed token rejected: %d", rec.Code)
	}
	// The old token stays valid until its own expiry (no sessions: the server does
	// not track individual tokens).
	if rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil); rec.Code != 200 {
		t.Fatalf("old token should stay valid until its own expiry: %d", rec.Code)
	}
	// The renewed token is freshly issued and not yet at the renewal interval, so
	// it must not renew again immediately.
	rec, _ = doJSON(t, s.router, "GET", "/api/v1/users/me", renewed, nil, nil, nil)
	if h := rec.Header().Get(TokenRenewedHeader); h != "" {
		t.Fatal("freshly renewed token must not be renewed again immediately")
	}
}

// Cookie channel: renewal swaps the cookie server-side, with no involvement from
// page scripts.
func TestTokenRenewalRefreshesCookie(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 4 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, _ := newTestServer(t)
	_, login := bootstrapAndGetToken(t, s.router)
	cookie := cookieFrom(t, login)

	time.Sleep(1100 * time.Millisecond)
	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", "", nil, cookie, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get(TokenRenewedHeader) == "" {
		t.Fatalf("cookie channel must also carry the renewed token in %s", TokenRenewedHeader)
	}
	var fresh *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sr_token" {
			fresh = c
		}
	}
	if fresh == nil || fresh.Value == cookie.Value {
		t.Fatal("cookie channel must be re-issued a new sr_token cookie")
	}
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "Path=/api"} {
		if !strings.Contains(rec.Header().Get("Set-Cookie"), want) {
			t.Fatalf("renewed cookie must keep %s: %q", want, rec.Header().Get("Set-Cookie"))
		}
	}
	// The fresh cookie alone (no old token) must pass.
	if rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", "", nil, fresh, nil); rec.Code != 200 {
		t.Fatalf("renewed cookie rejected: %d", rec.Code)
	}
}

// The CSRF check runs before renewal: a write rejected by it must not receive a
// renewed token.
func TestTokenRenewalHappensOnlyAfterCSRFCheck(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 4 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, _ := newTestServer(t)
	_, login := bootstrapAndGetToken(t, s.router)
	cookie := cookieFrom(t, login)

	time.Sleep(1100 * time.Millisecond)
	// A cookie-channel write with no Sec-Fetch-Site / Origin fails CSRF.
	rec, _ := doJSON(t, s.router, "DELETE", "/api/v1/tokens", "", nil, cookie, nil)
	if rec.Code != 403 {
		t.Fatalf("cross-site write must 403, got %d", rec.Code)
	}
	if rec.Header().Get(TokenRenewedHeader) != "" || rec.Header().Get("Set-Cookie") != "" {
		t.Fatal("a request rejected by CSRF must not receive a renewed token")
	}
	// Counterpart: the same request with a same-origin marker passes and renews.
	rec, _ = doJSON(t, s.router, "GET", "/api/v1/users/me", "", nil, cookie, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if rec.Code != 200 || rec.Header().Get(TokenRenewedHeader) == "" {
		t.Fatalf("same-origin request must pass and renew: %d", rec.Code)
	}
}

// Once a token is truly expired it gets a 401 and is not renewed — re-login is
// required, the essential difference from a permanent token.
func TestExpiredTokenIsRejectedNotRenewed(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 2 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, _ := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)
	time.Sleep(2300 * time.Millisecond) // past the TTL

	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("expired token must 401, got %d", rec.Code)
	}
	if rec.Header().Get(TokenRenewedHeader) != "" || rec.Header().Get("Set-Cookie") != "" {
		t.Fatal("an expired token must not be renewed")
	}
}

// End-to-end behavior after logout everywhere: the old token is 401 and no new
// token escapes in the response. Note the request is rejected at verification and
// never reaches renewal, so this pins the user-visible outcome only; the watermark
// comparison at renewal time is guarded separately by
// TestLogoutBetweenVerifyAndRenewBlocksRenewal.
func TestLogoutBlocksRenewal(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 4 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, _ := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)
	time.Sleep(1100 * time.Millisecond)
	if rec, _ := doJSON(t, s.router, "DELETE", "/api/v1/tokens", token, nil, nil, nil); rec.Code != 204 {
		t.Fatalf("logout: %d", rec.Code)
	}
	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("token after logout must 401, got %d", rec.Code)
	}
	if rec.Header().Get(TokenRenewedHeader) != "" {
		t.Fatal("a logged-out token must not be renewed")
	}
}

// The configured token policy must actually take effect.
func TestConfiguredTokenTTLIsApplied(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 90 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, app := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)
	if _, _, err := app.Users.VerifyToken(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	// Parse exp, which the issuer writes from the TTL.
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) {
		return []byte("test-secret-key-32-bytes-padding!"), nil
	}); err != nil {
		t.Fatal(err)
	}
	exp, _ := claims["exp"].(float64)
	iat, _ := claims["iat"].(float64)
	if got := time.Duration(exp-iat) * time.Second; got != 90*time.Second {
		t.Fatalf("token lifetime = %v, want 90s (configured TTL must be applied)", got)
	}
}

// The race window: the request passes verification, logout-everywhere runs
// elsewhere, and only then does the request reach renewal. Renewal must consult
// the user's current watermark, not the stale snapshot captured at verification —
// otherwise a just-revoked token could be renewed into a valid one and
// logout-everywhere would stop being deterministic.
func TestLogoutBetweenVerifyAndRenewBlocksRenewal(t *testing.T) {
	old := tokenPolicyOverride
	tokenPolicyOverride = &identity.TokenPolicy{TTL: 4 * time.Second, RenewAfter: time.Second}
	t.Cleanup(func() { tokenPolicyOverride = old })

	s, app := newTestServer(t)
	token, _ := bootstrapAndGetToken(t, s.router)
	time.Sleep(1100 * time.Millisecond) // past the renewal interval

	loggedOut := false
	s.auth.beforeRenewHook = func(userID int64) {
		if err := app.Users.RevokeAllTokens(context.Background(), userID); err != nil {
			t.Errorf("revoke: %v", err)
		}
		loggedOut = true
	}
	rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil)
	if !loggedOut {
		t.Fatal("precondition: the hook must have run between verify and renew")
	}
	// This request already passed verification and is served normally.
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	// Key point: no usable new token may escape after the logout. A correct
	// implementation finds the watermark passed in RenewToken and skips renewal, so
	// no renewal header should appear here.
	if renewed := rec.Header().Get(TokenRenewedHeader); renewed != "" {
		// Safety net: even if it did renew, that token must be unusable.
		if r, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", renewed, nil, nil, nil); r.Code != 401 {
			t.Fatalf("a token renewed across a logout must be rejected, got %d", r.Code)
		}
		t.Fatal("renewal must be refused once the token has been revoked mid-request")
	}
	// The old token is equally invalid.
	if rec, _ := doJSON(t, s.router, "GET", "/api/v1/users/me", token, nil, nil, nil); rec.Code != 401 {
		t.Fatalf("revoked token must 401, got %d", rec.Code)
	}
}
