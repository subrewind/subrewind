// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
)

// parseReq is the POST /grammar/parse body (contract GrammarParseRequest).
type parseReq struct {
	Sentence string `json:"sentence"`
}

// mountGrammar wires the grammar parsing route (mandatory-auth surface).
func (s *Server) mountGrammar(authed chi.Router) {
	authed.Post("/grammar/parse", s.handleParse)
}

// handleParse parses one English sentence. The domain type grammar.ParseResult
// already carries the contract's JSON tags, so it is emitted directly.
//
// An unavailable language service is a 503 (recoverable: a server restart
// relaunches it), not a 500 — the user should see "parsing temporarily
// unavailable" rather than "server error". A nil app.Grammar (a slim wiring
// without the language service) is treated the same way.
func (s *Server) handleParse(w http.ResponseWriter, r *http.Request) {
	var req parseReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, domain.ErrInvalid)
		return
	}
	if s.app.Grammar == nil || !s.app.Grammar.Available() {
		writeError(w, application.ErrLanguageServiceUnavailable)
		return
	}
	res, err := s.app.Grammar.Parse(r.Context(), req.Sentence)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
