// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestCreateDirectoryRejectsUnusablePaths pins the create-time validation at
// the HTTP surface: an unusable path is 422 validation_failed with the reason
// in the message — not 201 followed by a scan job that fails later.
func TestCreateDirectoryRejectsUnusablePaths(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	cases := []struct {
		name string
		path string
		want string // expected error body code
	}{
		{"missing path", filepath.Join(t.TempDir(), "gone"), "validation_failed"},
		{"relative path", "videos/tv", "validation_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, body := doJSON(t, s.router, "POST", "/api/v1/media-directories", token,
				map[string]any{"path": tc.path}, nil, nil)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("POST path=%q: status = %d, want 422 (body %v)", tc.path, rec.Code, body)
			}
			if code, _ := body["code"].(string); code != tc.want {
				t.Errorf("error code = %q, want %q (message %v)", code, tc.want, body["message"])
			}
			if msg, _ := body["message"].(string); msg == "" {
				t.Error("error message must name the reason, got empty")
			}
		})
	}
}

// TestCreateDirectoryRejectsShellEscapedPath: the server never rewrites a
// client's path — cleaning shell-quoted input is the web client's job. An
// escaped path sent straight to the API is just a path that does not exist
// and is rejected as such.
func TestCreateDirectoryRejectsShellEscapedPath(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	real := filepath.Join(t.TempDir(), "DC's Show (2016)")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	escaped := filepath.Join(filepath.Dir(real), `DC\'s\ Show\ \(2016\)`)

	rec, body := doJSON(t, s.router, "POST", "/api/v1/media-directories", token,
		map[string]any{"path": escaped}, nil, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST escaped path: status = %d, want 422 (body %v)", rec.Code, body)
	}
	if code, _ := body["code"].(string); code != "validation_failed" {
		t.Errorf("error code = %q, want validation_failed", code)
	}
}

// TestCreateDirectoryAcceptsPathWithSpecialCharacters: a real path with
// spaces, quotes and parentheses (already cleaned by the client) is stored
// verbatim.
func TestCreateDirectoryAcceptsPathWithSpecialCharacters(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	real := filepath.Join(t.TempDir(), "DC's Show (2016)")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}

	rec, body := doJSON(t, s.router, "POST", "/api/v1/media-directories", token,
		map[string]any{"path": real}, nil, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST path with special chars: status = %d, body %v", rec.Code, body)
	}
	if got, _ := body["path"].(string); got != real {
		t.Errorf("response path = %q, want verbatim %q", got, real)
	}
}
