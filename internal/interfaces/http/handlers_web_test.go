// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The inline script of the test page: the hash the CSP must carry is computed
// from exactly these bytes (including the surrounding whitespace).
const testInlineScript = "document.documentElement.dataset.theme='dark'"

// testIndexHTML is a minimal stand-in for the client's index.html: one inline
// script (what the CSP hash is computed from) and one external module script
// (which must NOT get a hash; it is covered by 'self').
const testIndexHTML = `<!doctype html>
<html><head><script>` + testInlineScript + `</script>
<script type="module" crossorigin src="/assets/index-abc123.js"></script>
</head><body><div id="root"></div></body></html>`

// testFaviconPNG is a minimal valid 1x1 RGBA PNG: ServeContent infers the MIME
// type from the file name, but the bytes are real so a reader that inspects
// them is not misled.
var testFaviconPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, // signature
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52, // IHDR
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41, 0x54, // IDAT
	0x78, 0x9c, 0x63, 0xf8, 0xcf, 0xc0, 0xf0, 0x1f, 0x00, 0x05, 0x00, 0x01, 0xff, 0x89, 0x99, 0x3d, 0x1d,
	0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82, // IEND
}

// testExtensionZip is a minimal zip local file header: ServeContent infers the
// MIME type from the file name, but the PK signature is real so a reader that
// inspects the bytes is not misled.
var testExtensionZip = []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00, 0x00, 0x00}

// writeWebDist builds a mini web client directory: index.html, one hashed
// chunk, the favicon, the injected extension package, and a nested directory
// under assets (to prove a directory is never served). Returns the directory.
func writeWebDist(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "downloads"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"index.html":                        []byte(testIndexHTML),
		"assets/index-abc123.js":            []byte("console.log('chunk')"),
		"favicon.png":                       testFaviconPNG,
		"downloads/subrewind-extension.zip": testExtensionZip,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// newWebServer is a test server with static hosting pointed at a mini dist.
func newWebServer(t *testing.T) *Server {
	t.Helper()
	s, _ := newTestServer(t)
	if err := s.SetWebDir(writeWebDist(t)); err != nil {
		t.Fatalf("SetWebDir: %v", err)
	}
	return s
}

// request is GET or HEAD on s.router with no credentials (the web routes are
// anonymous).
func request(t *testing.T, s *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// Hosting off (the dev default): every web route answers the contract's JSON
// 404 rather than chi's plain text, exactly like an unknown API path.
func TestWebRoutesAnswer404WhenHostingOff(t *testing.T) {
	s, _ := newTestServer(t)
	for _, p := range []string{"/", "/grammar", "/settings", "/online-videos", "/player/42", "/favicon.png", "/assets/index-abc123.js", "/downloads/subrewind-extension.zip"} {
		rec := request(t, s, http.MethodGet, p)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s with hosting off = %d, want 404", p, rec.Code)
		}
		if code := decodeErrCode(t, rec); code != "not_found" {
			t.Errorf("GET %s with hosting off: code = %q, want not_found", p, code)
		}
	}
}

// Every client route answers the page document so a deep link survives a
// reload, with the headers a document gets: no-cache, the security headers
// and a CSP naming the inline script's hash. HEAD answers the same without a
// body.
func TestWebPageRoutesServeIndex(t *testing.T) {
	s := newWebServer(t)
	for _, p := range []string{"/", "/grammar", "/online-videos", "/settings", "/player/42"} {
		rec := request(t, s, http.MethodGet, p)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; body: %s", p, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
			t.Errorf("GET %s: Content-Type = %q, want text/html", p, got)
		}
		if rec.Body.String() != testIndexHTML {
			t.Errorf("GET %s: body is not index.html", p)
		}
		if got := rec.Header().Get("Cache-Control"); got != webPageCacheControl {
			t.Errorf("GET %s: Cache-Control = %q, want %q", p, got, webPageCacheControl)
		}
		assertWebSecurityHeaders(t, p, rec)
		assertCSPIsIndexHash(t, p, rec.Header().Get("Content-Security-Policy"))
	}
	head := request(t, s, http.MethodHead, "/")
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD / = %d with %d body bytes, want 200 with none", head.Code, head.Body.Len())
	}
}

// Hashed chunks cache forever; the favicon is not hashed and revalidates like
// the page. MIME types come from the standard library's inference.
func TestWebStaticFiles(t *testing.T) {
	s := newWebServer(t)
	rec := request(t, s, http.MethodGet, "/assets/index-abc123.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET chunk = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/javascript") {
		t.Errorf("chunk Content-Type = %q, want text/javascript", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != webAssetCacheControl {
		t.Errorf("chunk Cache-Control = %q, want %q", got, webAssetCacheControl)
	}
	// Security headers apply to every web response; the CSP is for documents.
	for k, want := range map[string]string{"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer"} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("chunk %s = %q, want %q", k, got, want)
		}
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "" {
		t.Errorf("chunk carries a CSP: %q", got)
	}

	rec = request(t, s, http.MethodGet, "/favicon.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET favicon = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "image/png") {
		t.Errorf("favicon Content-Type = %q, want image/png", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), testFaviconPNG) {
		t.Errorf("favicon body = %d bytes, want the %d fixture bytes verbatim", rec.Body.Len(), len(testFaviconPNG))
	}
	if got := rec.Header().Get("Cache-Control"); got != webPageCacheControl {
		t.Errorf("favicon Cache-Control = %q, want %q", got, webPageCacheControl)
	}

	// The injected extension package: a nested path outside /assets, served like
	// any other static file. HEAD is what the page's availability probe uses.
	rec = request(t, s, http.MethodGet, "/downloads/subrewind-extension.zip")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET extension package = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/zip") {
		t.Errorf("extension package Content-Type = %q, want application/zip", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), testExtensionZip) {
		t.Errorf("extension package body = %d bytes, want the %d fixture bytes verbatim", rec.Body.Len(), len(testExtensionZip))
	}
	if got := rec.Header().Get("Cache-Control"); got != webPageCacheControl {
		t.Errorf("extension package Cache-Control = %q, want %q", got, webPageCacheControl)
	}
	// No attachment header: the page's <a download> is what names the saved
	// file, and a header here would be a second, conflicting source of truth.
	if got := rec.Header().Get("Content-Disposition"); got != "" {
		t.Errorf("extension package carries a Content-Disposition: %q", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "" {
		t.Errorf("extension package carries a CSP: %q", got)
	}
	head := request(t, s, http.MethodHead, "/downloads/subrewind-extension.zip")
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD extension package = %d with %d body bytes, want 200 with none", head.Code, head.Body.Len())
	}
	if got := head.Header().Get("Content-Length"); got != strconv.Itoa(len(testExtensionZip)) {
		t.Errorf("HEAD extension package Content-Length = %q, want %d", got, len(testExtensionZip))
	}
}

// The guard that keeps the route tree honest with hosting ON: unknown paths,
// /player without an id, API paths and missing / escaping / directory asset
// paths all stay the contract's JSON 404 — never a page, never a listing.
func TestWebUnknownPathsStayJSON404(t *testing.T) {
	s := newWebServer(t)
	for _, p := range []string{
		"/nonexistent",
		"/player",
		"/api/v1/nothing",
		"/assets/nope.js",
		"/assets/",
		"/assets/nested",
		"/downloads",
		"/downloads/",
		"/downloads/nope.zip",
		"/assets/..%2f..%2findex.html",
		"/assets/%2e%2e/index.html",
	} {
		rec := request(t, s, http.MethodGet, p)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404; body: %s", p, rec.Code, rec.Body.String())
			continue
		}
		if code := decodeErrCode(t, rec); code != "not_found" {
			t.Errorf("GET %s: code = %q, want not_found", p, code)
		}
	}
}

// Methods other than GET/HEAD on a web route are 405 in the contract body
// (the routes are registered for GET and HEAD only).
func TestWebRoutesRejectOtherMethods(t *testing.T) {
	s := newWebServer(t)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(m, "/", nil)
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s / = %d, want 405", m, rec.Code)
		}
	}
}

// A configured directory without a readable index.html is a startup error,
// naming the directory; a Server with hosting off has an empty webDir.
func TestSetWebDirRejectsUnusableDirectory(t *testing.T) {
	empty := t.TempDir()
	s := &Server{}
	err := s.SetWebDir(filepath.Join(empty, "missing"))
	if err == nil {
		t.Fatal("SetWebDir on a missing directory must fail")
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Errorf("error should name the directory, got: %v", err)
	}
	if err := s.SetWebDir(empty); err == nil {
		t.Fatal("SetWebDir on a directory without index.html must fail")
	}
	if s.webDir != "" {
		t.Errorf("a failed SetWebDir must not leave webDir set: %q", s.webDir)
	}
}

// Routes() is what the contract test compares against openapi.yaml. The
// invariant that matters is that turning hosting on leaves the API surface
// unchanged: the two Servers must enumerate the same routes. (Comparing the
// contract-relative names against the web paths would be wrong — "/settings"
// is both a web page and GET /api/v1/settings after the prefix is stripped.)
// TestRoutesMatchContract then pins that surface to the contract.
func TestWebHostingDoesNotChangeContractRoutes(t *testing.T) {
	off, _ := newTestServer(t)
	on := newWebServer(t)
	// Compared as sets: chi's Walk order is not stable across router instances.
	key := func(rs []Route) map[string]bool {
		m := make(map[string]bool, len(rs))
		for _, r := range rs {
			m[r.Method+" "+r.Path] = true
		}
		return m
	}
	a, b := key(off.Routes()), key(on.Routes())
	for k := range a {
		if !b[k] {
			t.Errorf("route %s present with hosting off but not on", k)
		}
	}
	for k := range b {
		if !a[k] {
			t.Errorf("route %s present with hosting on but not off (a web route leaked into Routes()?)", k)
		}
	}
	// And the web routes really are on the router (so the test above is not
	// passing because they were never registered).
	if rec := request(t, on, http.MethodGet, "/settings"); rec.Code != http.StatusOK {
		t.Fatalf("GET /settings with hosting on = %d, want 200", rec.Code)
	}
}

// Hashed assets (volume) and the injected extension package (a zip body no log
// line can describe) are not logged; the page document is.
func TestAccessLogSkipsWebAssets(t *testing.T) {
	s := newWebServer(t)
	logger, buf := captureLogger()
	s.SetLogger(logger)
	logged := s.LogRequests(s.router)

	logged.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/assets/index-abc123.js", nil))
	if out := buf.String(); strings.Contains(out, "path=/assets/") {
		t.Errorf("hashed asset must not be logged: %q", out)
	}
	buf.Reset()
	logged.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/downloads/subrewind-extension.zip", nil))
	if out := buf.String(); strings.Contains(out, "path=/downloads/") {
		t.Errorf("extension package must not be logged: %q", out)
	}
	buf.Reset()
	logged.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/settings", nil))
	if out := buf.String(); !strings.Contains(out, "path=/settings") {
		t.Errorf("page document must be logged: %q", out)
	}
}

// assertWebSecurityHeaders checks the headers every web response carries and,
// for the document, the framing policy.
func assertWebSecurityHeaders(t *testing.T, p string, rec *httptest.ResponseRecorder) {
	t.Helper()
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"X-Frame-Options":        "DENY",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("GET %s: %s = %q, want %q", p, k, got, want)
		}
	}
}

// assertCSPIsIndexHash checks that the CSP is the fixed policy with exactly
// the hash of the test page's inline script, and no hash for the external one.
func assertCSPIsIndexHash(t *testing.T, p, csp string) {
	t.Helper()
	if !strings.HasPrefix(csp, webCSPPrefix) {
		t.Errorf("GET %s: CSP does not start with the fixed policy: %q", p, csp)
	}
	sum := sha256.Sum256([]byte(testInlineScript))
	want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if !strings.Contains(csp, want) {
		t.Errorf("GET %s: CSP lacks the inline script hash %s: %q", p, want, csp)
	}
	if n := strings.Count(csp, "'sha256-"); n != 1 {
		t.Errorf("GET %s: CSP carries %d hashes, want exactly 1 (the external script is covered by 'self'): %q", p, n, csp)
	}
}
