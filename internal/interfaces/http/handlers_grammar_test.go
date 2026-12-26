// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"context"
	"net/http"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/grammar"
)

// stubParser is a test double for the GrammarParser port.
type stubParser struct {
	available bool
	result    *grammar.ParseResult
}

func (p *stubParser) Available() bool { return p.available }

func (p *stubParser) Parse(_ context.Context, _ string) (*grammar.ParseResult, error) {
	return p.result, nil
}

func TestGrammarParseEndpoint(t *testing.T) {
	s, app := newTestServer(t)
	token := bootstrapAndLogin(t, s)

	t.Run("503 when language service is not wired", func(t *testing.T) {
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hello."}, nil, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %v", rec.Code, body)
		}
		if body["code"] != "language_service_unavailable" {
			t.Errorf("code = %v", body["code"])
		}
	})

	t.Run("503 when language service is down", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: false})
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hello."}, nil, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %v", rec.Code, body)
		}
	})

	t.Run("422 for blank sentence even when available", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: true, result: &grammar.ParseResult{}})
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "   "}, nil, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %v", rec.Code, body)
		}
	})

	t.Run("200 returns camelCase contract shape", func(t *testing.T) {
		app.SetGrammar(&stubParser{available: true, result: &grammar.ParseResult{
			Tokens: []grammar.Token{
				{I: 0, Text: "Hi", Lemma: "hi", Pos: "INTJ", Tag: "UH", Dep: "ROOT", Head: 0, IsRoot: true},
			},
			Dependencies: []grammar.Dependency{},
		}})
		rec, body := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", token, map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %v", rec.Code, body)
		}
		toks, _ := body["tokens"].([]any)
		if len(toks) != 1 {
			t.Fatalf("tokens = %v", body["tokens"])
		}
		tok, _ := toks[0].(map[string]any)
		// Keys must be camelCase: the frontend's openapi-typescript-generated types
		// read isRoot.
		if v, ok := tok["isRoot"]; !ok || v != true {
			t.Errorf("token.isRoot missing or false: %v", tok)
		}
		if _, ok := tok["is_root"]; ok {
			t.Errorf("token/dependency keys must be camelCase: %v", tok)
		}
	})

	t.Run("401 without token", func(t *testing.T) {
		rec, _ := doJSON(t, s.router, "POST", "/api/v1/grammar/parse", "", map[string]string{"sentence": "Hi"}, nil, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})
}
