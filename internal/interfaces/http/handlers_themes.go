// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/theme"
)

// themeDTO is the interfaces-layer shape of a theme (contract Theme). tokens keys
// are CSS variable names and explicit properties in the contract, but this DTO
// emits a map — the domain layer guarantees the key set is exactly TokenNames.
type themeDTO struct {
	ID        int64             `json:"id"`
	Name      string            `json:"name"`
	Mode      theme.Mode        `json:"mode"`
	Tokens    map[string]string `json:"tokens"`
	Builtin   bool              `json:"builtin"`
	CreatedAt string            `json:"createdAt"`
	UpdatedAt string            `json:"updatedAt"`
}

type themeListDTO struct {
	Items []themeDTO `json:"items"`
}

// createThemeReq carries the POST body. tokens must be a JSON object without
// unknown keys (contract additionalProperties: false); decoding into a map and
// letting the domain layer validate it yields 422 with the internal "unknown
// token" wording, so no second copy of the key set is kept here.
type createThemeReq struct {
	Name   string            `json:"name"`
	Mode   theme.Mode        `json:"mode"`
	Tokens map[string]string `json:"tokens"`
}

// patchThemeReq distinguishes "absent" from "present but empty": a PATCH that
// only carries tokens must keep name / mode unchanged. A nil pointer field means
// the request did not include it.
type patchThemeReq struct {
	Name   *string           `json:"name"`
	Mode   *theme.Mode       `json:"mode"`
	Tokens map[string]string `json:"tokens"`
}

// mountThemes wires the theme routes (all on the mandatory-auth surface).
func (s *Server) mountThemes(authed chi.Router) {
	authed.Get("/themes", s.handleListThemes)
	authed.Post("/themes", s.handleCreateTheme)
	authed.Patch("/themes/{themeId}", s.handlePatchTheme)
	authed.Delete("/themes/{themeId}", s.handleDeleteTheme)
}

func toThemeDTO(t *theme.Theme) themeDTO {
	// Timestamps are RFC3339Nano strings stamped by the repository at Save time
	// (see theme.NewTheme); they are emitted as-is.
	return themeDTO{
		ID: t.ID, Name: t.Name, Mode: t.Mode, Tokens: t.Tokens, Builtin: t.Builtin,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
}

func (s *Server) handleListThemes(w http.ResponseWriter, r *http.Request) {
	ts, err := s.app.Themes.List(r.Context(), ownerOf(r))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]themeDTO, 0, len(ts))
	for i := range ts {
		items = append(items, toThemeDTO(&ts[i]))
	}
	writeJSON(w, http.StatusOK, themeListDTO{Items: items})
}

func (s *Server) handleCreateTheme(w http.ResponseWriter, r *http.Request) {
	var req createThemeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, domain.ErrInvalid)
		return
	}
	t, err := s.app.Themes.Create(r.Context(), ownerOf(r), req.Name, req.Mode, req.Tokens)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toThemeDTO(t))
}

func (s *Server) handlePatchTheme(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "themeId")
	if id <= 0 {
		writeError(w, domain.ErrNotFound)
		return
	}
	var req patchThemeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, domain.ErrInvalid)
		return
	}
	var tokens theme.Tokens
	if req.Tokens != nil {
		tokens = theme.Tokens(req.Tokens)
	}
	t, err := s.app.Themes.Update(r.Context(), ownerOf(r), id, req.Name, req.Mode, tokens)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toThemeDTO(t))
}

func (s *Server) handleDeleteTheme(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "themeId")
	if id <= 0 {
		writeError(w, domain.ErrNotFound)
		return
	}
	if err := s.app.Themes.Delete(r.Context(), ownerOf(r), id); err != nil {
		writeError(w, err)
		return
	}
	writeNoContent(w)
}
