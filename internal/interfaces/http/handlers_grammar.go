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
	authed.Post("/grammar/parse", s.wrap(s.handleParse))
}

// handleParse parses one English sentence. The domain type grammar.ParseResult
// already carries the contract's JSON tags, so it is emitted directly.
//
// An unavailable built-in language service is a 503 (recoverable: a server
// restart relaunches it), not a 500 — the user should see "parsing temporarily
// unavailable" rather than "server error". A nil app.Grammar (a slim wiring
// without the language service) is treated the same way. Nothing else is
// checked up front: an external service configured through language.url is
// chosen per user inside Parse, so a handler-level availability check would
// wrongly pre-empt it for users whose external service is up.
func (s *Server) handleParse(w http.ResponseWriter, r *http.Request) error {
	var req parseReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	if s.app.Grammar == nil {
		return application.ErrLanguageServiceUnavailable
	}
	res, err := s.app.Grammar.Parse(r.Context(), ownerOf(r), req.Sentence)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, res)
}
