// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useBrowseRoot points the picker at a temporary root and confines it there
// (the container mode, SUBREWIND_BROWSABLE_ROOTS set): the root is the only
// place these tests may browse, so nothing on the machine's real home or
// /Volumes is touched.
func useBrowseRoot(t *testing.T, s *Server) string {
	t.Helper()
	root := t.TempDir()
	s.app.SetFsBrowse(nil, []string{root})
	return root
}

func browseGet(t *testing.T, s *Server, token, path string) (*int, map[string]any) {
	t.Helper()
	rec, body := doJSON(t, s.router, "GET", "/api/v1/fs/browse?path="+url.QueryEscape(path), token, nil, nil, nil)
	return &rec.Code, body
}

// Before any directory is registered (and with no candidate) the roots list is
// an empty array, not null and not an error.
func TestFsRootsEmptyBeforeAnyDirectory(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/fs/roots", token, nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %v)", rec.Code, body)
	}
	items, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("items = %v, want an array", body["items"])
	}
	if len(items) != 0 {
		t.Errorf("items = %v, want empty", items)
	}
	if raw := rec.Body.String(); !strings.Contains(raw, `"items":[]`) {
		t.Errorf("body must serialize items as [], got %s", raw)
	}
}

// A registered directory is the first root, flagged as registered, ahead of
// the configured root; registering it does not make it a boundary (the picker
// stays confined to the configured root).
func TestFsRootsAfterRegister(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	sub := filepath.Join(root, "show")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	rec, _ := doJSON(t, s.router, "POST", "/api/v1/media-directories", token, map[string]any{"path": sub}, nil, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d", rec.Code)
	}
	_, body := doJSON(t, s.router, "GET", "/api/v1/fs/roots", token, nil, nil, nil)
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v, want [registered, configured]", items)
	}
	first, _ := items[0].(map[string]any)
	if first["path"] != sub || first["kind"] != "registered" || first["registered"] != true || first["label"] != "show" {
		t.Errorf("first root = %v", first)
	}
	second, _ := items[1].(map[string]any)
	if second["path"] != root || second["kind"] != "configured" || second["registered"] != false {
		t.Errorf("second root = %v", second)
	}
}

// Unconfined (bare metal): a registered directory outside any starting point
// does not confine anything — its parent is browsable, which is how the user
// reaches its siblings to add another show.
func TestFsBrowseUnconfinedReachesParentOfRegisteredDirectory(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	base := t.TempDir()
	show := filepath.Join(base, "tv", "show")
	if err := os.MkdirAll(show, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "tv", "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.app.SetFsBrowse(nil, nil)
	rec, _ := doJSON(t, s.router, "POST", "/api/v1/media-directories", token, map[string]any{"path": show}, nil, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d", rec.Code)
	}
	code, body := browseGet(t, s, token, filepath.Join(base, "tv"))
	if *code != http.StatusOK {
		t.Fatalf("browse parent: %d (body %v)", *code, body)
	}
	if body["parentPath"] != base {
		t.Errorf("parentPath = %v, want %v (a starting point is not a boundary)", body["parentPath"], base)
	}
	names := entryFieldStrings(body, "name")
	if len(names) != 2 || names[0] != "other" || names[1] != "show" {
		t.Errorf("entries = %v, want [other show]", names)
	}
}

func TestFsBrowseBelowRootOnly(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	code, body := browseGet(t, s, token, sub)
	if *code != http.StatusOK {
		t.Fatalf("browse below root: %d (body %v)", *code, body)
	}
	if body["path"] != sub || body["parentPath"] != root {
		t.Errorf("path/parentPath = %v/%v, want %v/%v", body["path"], body["parentPath"], sub, root)
	}

	code, body = browseGet(t, s, token, filepath.Dir(root))
	if *code != http.StatusForbidden || body["code"] != "forbidden" {
		t.Errorf("browse above root: %d %v, want 403 forbidden", *code, body)
	}
}

func TestFsBrowseDotDotRejected(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	code, body := browseGet(t, s, token, filepath.Join(root, "..", "elsewhere"))
	if *code != http.StatusForbidden || body["code"] != "forbidden" {
		t.Errorf("dot-dot: %d %v, want 403 forbidden", *code, body)
	}
}

func TestFsBrowseHidesHiddenAndSymlink(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	if err := os.MkdirAll(filepath.Join(root, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "visible"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "visible"), filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	code, body := browseGet(t, s, token, root)
	if *code != http.StatusOK {
		t.Fatalf("status = %d", *code)
	}
	names := entryFieldStrings(body, "name")
	if len(names) != 1 || names[0] != "visible" {
		t.Errorf("entries = %v, want [visible]", names)
	}
}

func TestFsBrowseMarksRegistered(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	a := filepath.Join(root, "a")
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec, _ := doJSON(t, s.router, "POST", "/api/v1/media-directories", token, map[string]any{"path": a}, nil, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d", rec.Code)
	}
	_, body := browseGet(t, s, token, root)
	entries, _ := body["entries"].([]any)
	got := map[string]bool{}
	for _, e := range entries {
		m, _ := e.(map[string]any)
		got[m["name"].(string)] = m["registered"].(bool)
	}
	if got["a"] != true || got["b"] != false {
		t.Errorf("registered flags = %v, want a=true b=false", got)
	}
}

// At a root the parent is null (not omitted, not ""); below one it is a string.
func TestFsBrowseParentPathNullAtRoot(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	_, body := browseGet(t, s, token, root)
	v, present := body["parentPath"]
	if !present {
		t.Fatalf("parentPath key missing at root: %v", body)
	}
	if v != nil {
		t.Errorf("parentPath at root = %v, want null", v)
	}
	if _, ok := body["entries"].([]any); !ok {
		t.Errorf("entries must be an array, got %v", body["entries"])
	}
}

func TestFsBrowseValidation(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
	}{
		{"missing path", ""},
		{"relative path", "videos/tv"},
		{"a file", file},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := browseGet(t, s, token, tc.path)
			if *code != http.StatusUnprocessableEntity || body["code"] != "validation_failed" {
				t.Errorf("status/body = %d %v, want 422 validation_failed", *code, body)
			}
			if msg, _ := body["message"].(string); msg == "" {
				t.Error("message must name the reason")
			}
		})
	}
}

func TestFsBrowseNotFoundInsideRoot(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	code, body := browseGet(t, s, token, filepath.Join(root, "gone"))
	if *code != http.StatusNotFound || body["code"] != "not_found" {
		t.Errorf("status/body = %d %v, want 404 not_found", *code, body)
	}
}

// A path with a space and an ampersand survives the query round trip.
func TestFsBrowsePathIsURLEncoded(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	root := useBrowseRoot(t, s)
	odd := filepath.Join(root, "a b&c")
	if err := os.Mkdir(odd, 0o755); err != nil {
		t.Fatal(err)
	}
	code, body := browseGet(t, s, token, odd)
	if *code != http.StatusOK {
		t.Fatalf("status = %d (body %v)", *code, body)
	}
	if body["path"] != odd {
		t.Errorf("path echoed = %v, want %v", body["path"], odd)
	}
	_, parentBody := browseGet(t, s, token, root)
	if names := entryFieldStrings(parentBody, "name"); len(names) != 1 || names[0] != "a b&c" {
		t.Errorf("entries = %v, want [a b&c]", names)
	}
}

// Without wiring (Fs nil) the endpoints say so instead of panicking.
func TestFsEndpointsUnsupportedWhenNotWired(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	s.app.Fs = nil
	rec, body := doJSON(t, s.router, "GET", "/api/v1/fs/roots", token, nil, nil, nil)
	if rec.Code != http.StatusUnprocessableEntity || body["code"] != "unsupported" {
		t.Errorf("roots unwired: %d %v, want 422 unsupported", rec.Code, body)
	}
}

func entryFieldStrings(body map[string]any, field string) []string {
	entries, _ := body["entries"].([]any)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		m, _ := e.(map[string]any)
		if v, ok := m[field].(string); ok {
			out = append(out, v)
		}
	}
	return out
}
