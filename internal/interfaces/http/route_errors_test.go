// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Route-level failures (no handler matched / method not registered) must use the
// same {"code","message"} body as every other error, so the web client's error
// parser never sees chi's plain-text defaults. Both must stay inside the
// middleware chain: CORS headers still apply, and the browser's preflight
// handling is untouched.
func TestRouteLevelErrorsUseContractBody(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{"http://example.com"})

	cases := []struct {
		name, method, path string
		wantStatus         int
		wantCode           string
	}{
		{"unknown path under the API prefix", http.MethodGet, "/api/v1/nonexistent", http.StatusNotFound, "not_found"},
		{"unknown path outside the API prefix", http.MethodGet, "/nonexistent", http.StatusNotFound, "not_found"},
		{"unregistered method on a contract path", http.MethodPut, "/api/v1/settings", http.StatusMethodNotAllowed, "method_not_allowed"},
		{"unregistered method on an anonymous path", http.MethodPost, "/api/v1/system-info", http.StatusMethodNotAllowed, "method_not_allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Origin", "http://example.com")
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://example.com" {
				t.Errorf("CORS header missing on route-level error: Access-Control-Allow-Origin = %q", got)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not JSON: %v; body: %s", err, rec.Body.String())
			}
			if body["code"] != tc.wantCode {
				t.Errorf("code = %q, want %q", body["code"], tc.wantCode)
			}
			if body["message"] == "" {
				t.Errorf("message must not be empty")
			}
		})
	}
}

// The preflight reply for a cross-origin caller must not change: chi answers
// OPTIONS itself so that the browser never sees the 405 the method would
// otherwise produce.
func TestPreflightUnchangedByRouteLevelHandlers(t *testing.T) {
	s, _ := newTestServerWithCORS(t, []string{"http://example.com"})

	req := httptest.NewRequest(http.MethodOptions, "/api/v1/settings", nil)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Access-Control-Request-Method", "PATCH")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want %d; body: %s", rec.Code, http.StatusNoContent, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://example.com" {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, "http://example.com")
	}
}
