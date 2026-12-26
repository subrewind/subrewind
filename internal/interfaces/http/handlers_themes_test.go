// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"maps"
	"strconv"
	"testing"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain/theme"
)

// itoa stringifies a path parameter for building test URLs.
func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// themeTokensOf extracts tokens from a decoded response map.
func themeTokensOf(t *testing.T, body map[string]any) map[string]string {
	t.Helper()
	raw, ok := body["tokens"].(map[string]any)
	if !ok {
		t.Fatalf("response has no tokens object: %v", body)
	}
	out := map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("token %q is not a string: %v", k, v)
		}
		out[k] = s
	}
	return out
}

// bootstrapAndLogin creates the account and returns a Bearer token.
func bootstrapAndLogin(t *testing.T, s *Server) string {
	t.Helper()
	rec, body := doJSON(t, s.router, "POST", "/api/v1/users", "", map[string]string{"username": "alice", "password": "password123"}, nil, nil)
	if rec.Code != 201 {
		t.Fatalf("create user: %d %v", rec.Code, body)
	}
	rec, body = doJSON(t, s.router, "POST", "/api/v1/tokens", "", map[string]string{"username": "alice", "password": "password123"}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("token: %d %v", rec.Code, body)
	}
	token, _ := body["accessToken"].(string)
	if token == "" {
		t.Fatal("token empty")
	}
	return token
}

func themeItems(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	items, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("response has no items array: %v", body)
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			t.Fatalf("item is not an object: %v", it)
		}
		out = append(out, m)
	}
	return out
}

// validThemeTokens returns a valid full token set, cloned from a builtin theme
// with one value changed so it is distinguishable from the builtin.
func validThemeTokens() map[string]string {
	tk := maps.Clone(application.BuiltinThemes[0].Tokens)
	tk["--primary"] = "#123456"
	return tk
}

// Account creation seeds the three builtin themes: the first GET /themes must
// already show them with names, modes, tokens and the builtin flag.
func TestThemesSeededOnBootstrap(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	rec, body := doJSON(t, s.router, "GET", "/api/v1/themes", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("list: %d %v", rec.Code, body)
	}
	items := themeItems(t, body)
	if len(items) != len(application.BuiltinThemes) {
		t.Fatalf("seeded %d themes, want %d: %v", len(items), len(application.BuiltinThemes), items)
	}
	for i, want := range application.BuiltinThemes {
		got := items[i]
		if got["name"] != want.Name || got["mode"] != string(want.Mode) {
			t.Errorf("theme[%d] = name %v mode %v, want %q %q", i, got["name"], got["mode"], want.Name, want.Mode)
		}
		if got["builtin"] != true {
			t.Errorf("theme[%d] builtin = %v, want true", i, got["builtin"])
		}
		if id, ok := got["id"].(float64); !ok || id <= 0 {
			t.Errorf("theme[%d] id = %v, want a positive integer", i, got["id"])
		}
		tokens := themeTokensOf(t, got)
		if len(tokens) != len(theme.TokenNames) {
			t.Errorf("theme[%d] has %d tokens, want %d", i, len(tokens), len(theme.TokenNames))
		}
		for k, v := range want.Tokens {
			if tokens[k] != v {
				t.Errorf("theme[%d] tokens[%q] = %q, want %q", i, k, tokens[k], v)
			}
		}
		for _, k := range []string{"createdAt", "updatedAt"} {
			if s, ok := got[k].(string); !ok || s == "" {
				t.Errorf("theme[%d].%s = %v, want an ISO string", i, k, got[k])
			}
		}
	}

	// A second list must not seed again (Seed is idempotent).
	rec, body = doJSON(t, s.router, "GET", "/api/v1/themes", token, nil, nil, nil)
	if rec.Code != 200 || len(themeItems(t, body)) != len(application.BuiltinThemes) {
		t.Errorf("second list changed the count: %v", body)
	}
}

// Builtin themes are code constants: every one must pass domain validation, or
// seeding at account creation would silently drop it.
func TestBuiltinThemesAreValid(t *testing.T) {
	for _, p := range application.BuiltinThemes {
		if _, err := theme.NewTheme(1, p.Name, p.Mode, p.Tokens); err != nil {
			t.Errorf("builtin theme %q is invalid: %v", p.Name, err)
		}
	}
}

// Builtin themes are read-only: PATCH and DELETE are both 403 and the rows stay
// untouched.
func TestBuiltinThemesAreReadOnly(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	rec, body := doJSON(t, s.router, "GET", "/api/v1/themes", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("list: %d %v", rec.Code, body)
	}
	items := themeItems(t, body)
	if len(items) == 0 {
		t.Fatal("no themes seeded")
	}

	for i, item := range items {
		id := itoa(int64(item["id"].(float64)))
		rec, body := doJSON(t, s.router, "PATCH", "/api/v1/themes/"+id, token, map[string]any{"name": "hacked"}, nil, nil)
		if rec.Code != 403 || body["code"] != "forbidden" {
			t.Errorf("patch builtin[%d]: %d %v, want 403 forbidden", i, rec.Code, body)
		}
		rec, _ = doJSON(t, s.router, "DELETE", "/api/v1/themes/"+id, token, nil, nil, nil)
		if rec.Code != 403 {
			t.Errorf("delete builtin[%d]: %d, want 403", i, rec.Code)
		}
	}
	// The builtin rows must be unchanged.
	rec, body = doJSON(t, s.router, "GET", "/api/v1/themes", token, nil, nil, nil)
	if rec.Code != 200 || len(themeItems(t, body)) != len(items) {
		t.Fatalf("list after forbidden attempts: %d %v", rec.Code, body)
	}
	for i, item := range themeItems(t, body) {
		if item["name"] != application.BuiltinThemes[i].Name {
			t.Errorf("builtin[%d] name changed to %v", i, item["name"])
		}
	}
}

func TestCreateTheme(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	rec, body := doJSON(t, s.router, "POST", "/api/v1/themes", token,
		map[string]any{"name": "  My Theme ", "mode": "dark", "tokens": validThemeTokens()}, nil, nil)
	if rec.Code != 201 {
		t.Fatalf("create: %d %v", rec.Code, body)
	}
	if body["name"] != "My Theme" || body["mode"] != "dark" {
		t.Errorf("created = name %v mode %v", body["name"], body["mode"])
	}
	if themeTokensOf(t, body)["--primary"] != "#123456" {
		t.Errorf("created tokens = %v", body["tokens"])
	}

	// Same name ignoring case → 409.
	rec, body = doJSON(t, s.router, "POST", "/api/v1/themes", token,
		map[string]any{"name": "my theme", "mode": "light", "tokens": validThemeTokens()}, nil, nil)
	if rec.Code != 409 || body["code"] != "conflict" {
		t.Fatalf("duplicate name: %d %v", rec.Code, body)
	}

	// Unauthenticated → 401.
	rec, _ = doJSON(t, s.router, "POST", "/api/v1/themes", "",
		map[string]any{"name": "x", "mode": "dark", "tokens": validThemeTokens()}, nil, nil)
	if rec.Code != 401 {
		t.Fatalf("unauthenticated create must 401, got %d", rec.Code)
	}
}

func TestCreateThemeRejectsInvalid(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	cases := []struct {
		name string
		body map[string]any
	}{
		{"empty name", map[string]any{"name": "   ", "mode": "dark", "tokens": validThemeTokens()}},
		{"name too long", map[string]any{"name": string(make([]byte, 0)) + repeat("a", 31), "mode": "dark", "tokens": validThemeTokens()}},
		{"bad mode", map[string]any{"name": "x", "mode": "blue", "tokens": validThemeTokens()}},
		{"missing tokens", map[string]any{"name": "x", "mode": "dark", "tokens": map[string]string{}}},
		{"rgb value", func() map[string]any {
			tk := validThemeTokens()
			tk["--primary"] = "rgb(1, 2, 3)"
			return map[string]any{"name": "x", "mode": "dark", "tokens": tk}
		}()},
		{"injection", func() map[string]any {
			tk := validThemeTokens()
			tk["--primary"] = "#000000} body{display:none"
			return map[string]any{"name": "x", "mode": "dark", "tokens": tk}
		}()},
		{"unknown token", func() map[string]any {
			tk := validThemeTokens()
			tk["--radius"] = "#000000"
			return map[string]any{"name": "x", "mode": "dark", "tokens": tk}
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, body := doJSON(t, s.router, "POST", "/api/v1/themes", token, tc.body, nil, nil)
			if rec.Code != 422 || body["code"] != "validation_failed" {
				t.Fatalf("code = %d %v, want 422 validation_failed", rec.Code, body)
			}
		})
	}
	// Malformed JSON.
	req := json.RawMessage(`{not json`)
	rec, _ := doJSON(t, s.router, "POST", "/api/v1/themes", token, req, nil, nil)
	if rec.Code != 422 {
		t.Fatalf("malformed JSON: %d, want 422", rec.Code)
	}
	// None of the rejected creates may have left a row behind.
	rec, body := doJSON(t, s.router, "GET", "/api/v1/themes", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("list after rejects: %d %v", rec.Code, body)
	}
	if n := len(themeItems(t, body)); n != len(application.BuiltinThemes) {
		t.Errorf("rejected creates left rows behind: %d themes", n)
	}
}

func repeat(s string, n int) string {
	out := make([]byte, 0, n*len(s))
	for range n {
		out = append(out, s...)
	}
	return string(out)
}

func TestPatchTheme(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	rec, body := doJSON(t, s.router, "POST", "/api/v1/themes", token,
		map[string]any{"name": "mine", "mode": "light", "tokens": validThemeTokens()}, nil, nil)
	if rec.Code != 201 {
		t.Fatalf("create: %d %v", rec.Code, body)
	}
	id := int64(body["id"].(float64))

	// Rename only: mode and tokens stay as they were.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+itoa(id), token, map[string]any{"name": "renamed"}, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("patch name: %d %v", rec.Code, body)
	}
	if body["name"] != "renamed" || body["mode"] != "light" || themeTokensOf(t, body)["--primary"] != "#123456" {
		t.Errorf("after rename = %v", body)
	}

	// Change the mode only.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+itoa(id), token, map[string]any{"mode": "dark"}, nil, nil)
	if rec.Code != 200 || body["mode"] != "dark" || body["name"] != "renamed" {
		t.Errorf("patch mode: %d %v", rec.Code, body)
	}

	// tokens is replaced as a whole: omitted keys are not carried over, the full
	// set is required and a missing key is 422.
	tk := validThemeTokens()
	delete(tk, "--info")
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+itoa(id), token, map[string]any{"tokens": tk}, nil, nil)
	if rec.Code != 422 {
		t.Fatalf("partial tokens must 422: %d %v", rec.Code, body)
	}
	// A complete set replaces the old one.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+itoa(id), token, map[string]any{"tokens": validThemeTokens()}, nil, nil)
	if rec.Code != 200 || themeTokensOf(t, body)["--primary"] != "#123456" {
		t.Errorf("patch tokens: %d %v", rec.Code, body)
	}

	// Renaming to an existing name (a builtin theme's) → 409.
	rec, body = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+itoa(id), token, map[string]any{"name": application.BuiltinThemes[0].Name}, nil, nil)
	if rec.Code != 409 {
		t.Fatalf("rename to existing: %d %v", rec.Code, body)
	}

	// Unknown ID → 404; malformed ID → 404.
	for _, path := range []string{"9999", "abc", "0"} {
		rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+path, token, map[string]any{"name": "x"}, nil, nil)
		if rec.Code != 404 {
			t.Errorf("PATCH /themes/%s = %d, want 404", path, rec.Code)
		}
	}
	// Malformed body → 422.
	rec, _ = doJSON(t, s.router, "PATCH", "/api/v1/themes/"+itoa(id), token, json.RawMessage(`{`), nil, nil)
	if rec.Code != 422 {
		t.Errorf("malformed patch = %d, want 422", rec.Code)
	}
}

func TestDeleteTheme(t *testing.T) {
	s, _ := newTestServer(t)
	token := bootstrapAndLogin(t, s)
	rec, body := doJSON(t, s.router, "POST", "/api/v1/themes", token,
		map[string]any{"name": "doomed", "mode": "dark", "tokens": validThemeTokens()}, nil, nil)
	if rec.Code != 201 {
		t.Fatalf("create: %d %v", rec.Code, body)
	}
	id := itoa(int64(body["id"].(float64)))
	before := len(themeItems(t, mustList(t, s, token)))

	rec, _ = doJSON(t, s.router, "DELETE", "/api/v1/themes/"+id, token, nil, nil, nil)
	if rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("delete: %d %q", rec.Code, rec.Body.String())
	}
	if after := len(themeItems(t, mustList(t, s, token))); after != before-1 {
		t.Errorf("count after delete = %d, want %d", after, before-1)
	}
	// Idempotent.
	rec, _ = doJSON(t, s.router, "DELETE", "/api/v1/themes/"+id, token, nil, nil, nil)
	if rec.Code != 204 {
		t.Errorf("second delete = %d, want 204", rec.Code)
	}
	rec, _ = doJSON(t, s.router, "DELETE", "/api/v1/themes/9999", token, nil, nil, nil)
	if rec.Code != 204 {
		t.Errorf("unknown id delete = %d, want 204", rec.Code)
	}
	// Unauthenticated → 401.
	rec, _ = doJSON(t, s.router, "DELETE", "/api/v1/themes/1", "", nil, nil, nil)
	if rec.Code != 401 {
		t.Errorf("unauthenticated delete = %d, want 401", rec.Code)
	}
}

func mustList(t *testing.T, s *Server, token string) map[string]any {
	t.Helper()
	rec, body := doJSON(t, s.router, "GET", "/api/v1/themes", token, nil, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("list: %d %v", rec.Code, body)
	}
	return body
}
