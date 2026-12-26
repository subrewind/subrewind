// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain"
)

// ownerOf reads the owner from the request context (written by the auth
// middleware; 0 when unauthenticated).
func ownerOf(r *http.Request) domain.OwnerID { return domain.OwnerID(currentOwner(r)) }

// mountSettings wires the settings routes (all on the mandatory-auth surface).
func (s *Server) mountSettings(authed chi.Router) {
	authed.Get("/settings", s.handleGetSettings)
	authed.Patch("/settings", s.handlePatchSettings)
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	m, err := s.app.Settings.LoadMap(r.Context(), ownerOf(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeSettings(w, m)
}

// handlePatchSettings flattens the nested request body into key→value pairs
// before the use case validates it. Only tts is a nested object (the contract's
// Settings shape); targetLanguage is a top-level string.
func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, domain.ErrInvalid)
		return
	}
	flat := map[string]string{}
	for top, raw := range body {
		if top == "tts" {
			var sub map[string]json.RawMessage
			if err := json.Unmarshal(raw, &sub); err != nil {
				writeError(w, domain.ErrInvalid)
				return
			}
			for k, v := range sub {
				s, err := rawToString(v)
				if err != nil {
					writeError(w, domain.ErrInvalid)
					return
				}
				flat[top+"."+k] = s
			}
		} else {
			v, err := rawToString(raw)
			if err != nil {
				writeError(w, domain.ErrInvalid)
				return
			}
			flat[top] = v
		}
	}
	m, err := s.app.Settings.Patch(r.Context(), ownerOf(r), flat)
	if err != nil {
		writeError(w, err)
		return
	}
	writeSettings(w, m)
}

// writeSettings renders the contract's Settings shape, emitting integer keys as
// integers even though the storage layer keeps everything as strings.
func writeSettings(w http.ResponseWriter, m map[string]string) {
	get := func(k string) string { return m[k] }
	cacheMaxMB, _ := strconv.Atoi(get("tts.cacheMaxMB"))
	writeJSON(w, http.StatusOK, map[string]any{
		"targetLanguage": get("targetLanguage"),
		"tts": map[string]any{
			"url":        get("tts.url"),
			"cacheMaxMB": cacheMaxMB,
		},
	})
}

// rawToString converts a setting value's raw JSON form into the storage string:
// integers become decimal text (tts.cacheMaxMB is an integer in the contract),
// strings pass through unchanged, any other shape is 422. Fractions are not
// accepted: no setting needs one, and letting `1.5` into storage would fail
// Atoi during validation anyway, so reject it here.
func rawToString(raw json.RawMessage) (string, error) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return strconv.FormatInt(n, 10), nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	return "", domain.ErrInvalid
}
