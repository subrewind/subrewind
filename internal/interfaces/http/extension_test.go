// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeExtensionZip builds a real extension package under dir with the members
// and contents given by files (same shape as npm run package produces:
// manifest.json at the zip root). Returns the zip path and its bytes, so a
// test can compare the download against the source.
func writeExtensionZip(t *testing.T, dir string, files map[string]string) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "subrewind-extension.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p, buf.Bytes()
}

const testManifest = `{"manifest_version": 3, "name": "SubRewind", "version": "0.1.0"}`

// extensionFiles is the member table of a complete package; the manifest may be
// replaced per test case.
func extensionFiles(manifest string) map[string]string {
	return map[string]string{"manifest.json": manifest, "src/popup/popup.html": "<html></html>"}
}

// get is a GET without any credentials: for a public endpoint the criterion is
// precisely "reachable without a token".
func get(t *testing.T, s *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// decodeErrCode decodes the uniform error body and returns its code.
func decodeErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body, err)
	}
	return body.Code
}

// File present: 200, application/zip, the attachment name with the version,
// the bytes identical to the source file; and reachable without a token
// (public).
func TestExtensionDownloadServesZipWithoutAuth(t *testing.T) {
	p, _ := writeExtensionZip(t, t.TempDir(), extensionFiles(testManifest))
	extensionPathOverride = p
	t.Cleanup(func() { extensionPathOverride = "" })
	s, _ := newTestServer(t)

	rec := get(t, s, "/api/v1/extension/download", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("Content-Type = %q, want application/zip", ct)
	}
	wantCD := `attachment; filename="subrewind-extension-0.1.0.zip"`
	if cd := rec.Header().Get("Content-Disposition"); cd != wantCD {
		t.Errorf("Content-Disposition = %q, want %q", cd, wantCD)
	}
	src, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rec.Body.Bytes(), src) {
		t.Errorf("body differs from source zip: got %d bytes, want %d bytes", rec.Body.Len(), len(src))
	}
}

// An unreadable manifest (absent / bad JSON / version not dot-separated
// digits) → the file name falls back to no version, the download is still 200.
func TestExtensionDownloadFallsBackWhenManifestUnreadable(t *testing.T) {
	cases := map[string]map[string]string{
		"no manifest":     {"src/popup/popup.html": "<html></html>"},
		"invalid json":    extensionFiles(`{"manifest_version": 3, "version": `),
		"missing version": extensionFiles(`{"manifest_version": 3}`),
		"evil version":    extensionFiles(`{"version": "0.1.0\"; foo=\"bar"}`),
	}
	for name, files := range cases {
		p, src := writeExtensionZip(t, t.TempDir(), files)
		extensionPathOverride = p
		s, _ := newTestServer(t)
		rec := get(t, s, "/api/v1/extension/download", nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d", name, rec.Code)
			continue
		}
		wantCD := `attachment; filename="subrewind-extension.zip"`
		if cd := rec.Header().Get("Content-Disposition"); cd != wantCD {
			t.Errorf("%s: Content-Disposition = %q, want %q", name, cd, wantCD)
		}
		if !bytes.Equal(rec.Body.Bytes(), src) {
			t.Errorf("%s: body differs from source zip", name)
		}
	}
	t.Cleanup(func() { extensionPathOverride = "" })
}

// A file that is not a zip (say a text file dropped there): still served as
// 200 with its raw bytes (the name falls back); the content is not judged on
// the user's behalf.
func TestExtensionDownloadNonZipFileStillServes(t *testing.T) {
	dir := t.TempDir()
	extensionPathOverride = filepath.Join(dir, "subrewind-extension.zip")
	t.Cleanup(func() { extensionPathOverride = "" })
	body := []byte("this is not a zip")
	if err := os.WriteFile(extensionPathOverride, body, 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := newTestServer(t)
	rec := get(t, s, "/api/v1/extension/download", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), body) {
		t.Errorf("body differs")
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `filename="subrewind-extension.zip"`) {
		t.Errorf("Content-Disposition = %q", cd)
	}
}

// A configured path whose file is missing → 404 with the uniform error body.
func TestExtensionDownloadMissingFileIs404(t *testing.T) {
	extensionPathOverride = filepath.Join(t.TempDir(), "nope.zip")
	t.Cleanup(func() { extensionPathOverride = "" })
	s, _ := newTestServer(t)
	rec := get(t, s, "/api/v1/extension/download", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if code := decodeErrCode(t, rec); code != "not_found" {
		t.Errorf("code = %q, want not_found", code)
	}
}

// Empty configuration: the server still starts (NewServer does not fail, the
// routes register as usual) and the endpoint answers 404. That is the boundary
// of the "optional capability": a missing zip must not take the server down.
func TestExtensionDownloadEmptyPathStillStartsAnd404s(t *testing.T) {
	extensionPathOverride = ""
	s, _ := newTestServer(t) // "starts as usual" = no panic, no error
	rec := get(t, s, "/api/v1/extension/download", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	// The other endpoints are unaffected.
	if rec := get(t, s, "/api/v1/system-info", nil); rec.Code != http.StatusOK {
		t.Errorf("system-info status = %d", rec.Code)
	}
}

// A Range request is handled by ServeContent: 206 + Content-Range, the bytes
// being the requested slice of the source file.
func TestExtensionDownloadRange(t *testing.T) {
	p, src := writeExtensionZip(t, t.TempDir(), extensionFiles(testManifest))
	extensionPathOverride = p
	t.Cleanup(func() { extensionPathOverride = "" })
	s, _ := newTestServer(t)
	rec := get(t, s, "/api/v1/extension/download", map[string]string{"Range": "bytes=10-19"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 10-19/"+itoa(int64(len(src))) {
		t.Errorf("Content-Range = %q", cr)
	}
	if !bytes.Equal(rec.Body.Bytes(), src[10:20]) {
		t.Errorf("range body differs")
	}
	// Without Range the support is declared.
	rec = get(t, s, "/api/v1/extension/download", nil)
	if ar := rec.Header().Get("Accept-Ranges"); ar != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", ar)
	}
}

// The ETag follows the content: a matching If-None-Match → 304 with an empty
// body; a replaced package (mtime deliberately kept) must change the ETag.
// With Last-Modified alone, a volume sync / docker cp that keeps the old mtime
// would leave a browser holding If-Modified-Since with the old package forever.
func TestExtensionDownloadETagFollowsContent(t *testing.T) {
	dir := t.TempDir()
	p, _ := writeExtensionZip(t, dir, extensionFiles(testManifest))
	extensionPathOverride = p
	t.Cleanup(func() { extensionPathOverride = "" })
	s, _ := newTestServer(t)

	rec := get(t, s, "/api/v1/extension/download", nil)
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) {
		t.Fatalf("ETag = %q, want a quoted strong ETag", etag)
	}
	rec = get(t, s, "/api/v1/extension/download", map[string]string{"If-None-Match": etag})
	if rec.Code != http.StatusNotModified {
		t.Errorf("If-None-Match: status = %d, want 304", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("304 must have empty body, got %d bytes", rec.Body.Len())
	}

	// Replace the package: write new content, then turn mtime back — "content
	// changed, mtime did not".
	st, _ := os.Stat(p)
	_, newZip := writeExtensionZip(t, t.TempDir(), extensionFiles(`{"version": "0.2.0"}`))
	if err := os.WriteFile(p, newZip, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	rec = get(t, s, "/api/v1/extension/download", nil)
	if rec.Header().Get("ETag") == etag {
		t.Errorf("ETag must change when content changes (mtime unchanged)")
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "subrewind-extension-0.2.0.zip") {
		t.Errorf("Content-Disposition = %q, want 0.2.0", cd)
	}
	if !bytes.Equal(rec.Body.Bytes(), newZip) {
		t.Errorf("body must be the new zip")
	}
	// A conditional request with the stale ETag must now get the full new
	// package (200), not 304.
	rec = get(t, s, "/api/v1/extension/download", map[string]string{"If-None-Match": etag})
	if rec.Code != http.StatusOK {
		t.Errorf("stale If-None-Match: status = %d, want 200", rec.Code)
	}
}
