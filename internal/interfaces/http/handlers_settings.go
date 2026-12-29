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
	authed.Get("/settings", s.wrap(s.handleGetSettings))
	authed.Patch("/settings", s.wrap(s.handlePatchSettings))
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) error {
	m, err := s.app.Settings.LoadMap(r.Context(), ownerOf(r))
	if err != nil {
		return err
	}
	return writeSettings(w, m)
}

// nestedSettingKeys are the top-level names the contract declares as nested
// objects (Settings: scan / search / tts / language). Every other top-level
// name is a scalar. Nesting is decided by this membership rather than per-name
// branches, so a new nested section in the contract only needs one entry here.
var nestedSettingKeys = map[string]bool{"scan": true, "search": true, "tts": true, "language": true}

// handlePatchSettings flattens the request body into storage names → values
// before the use case validates them against the whitelist. Nested objects are
// flattened one level (scan + autoNext → the scan.autoNext setting), so
// submitting scan with only autoNext leaves the other scan settings untouched:
// the use case writes exactly what it receives. Whether a name is registered
// (422 for unknown ones, lemmaProcessor read-only) is the use case's decision,
// not made here.
func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) error {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return domain.ErrInvalid
	}
	flat := map[string]string{}
	for top, raw := range body {
		if nestedSettingKeys[top] {
			var sub map[string]json.RawMessage
			if err := json.Unmarshal(raw, &sub); err != nil {
				return domain.ErrInvalid
			}
			for k, v := range sub {
				val, err := rawToString(v)
				if err != nil {
					return domain.ErrInvalid
				}
				flat[top+"."+k] = val
			}
			continue
		}
		v, err := rawToString(raw)
		if err != nil {
			return domain.ErrInvalid
		}
		flat[top] = v
	}
	m, err := s.app.Settings.Patch(r.Context(), ownerOf(r), flat)
	if err != nil {
		return err
	}
	return writeSettings(w, m)
}

// writeSettings renders the contract's Settings shape with every key. Boolean
// settings are emitted as real JSON booleans and integer settings as integers,
// even though the storage layer keeps everything as strings. lemmaProcessor is
// read-only but still part of the shape: clients read it from GET /settings.
func writeSettings(w http.ResponseWriter, m map[string]string) error {
	get := func(k string) string { return m[k] }
	getBool := func(k string) bool { return m[k] == "true" }
	cacheMaxMB, _ := strconv.Atoi(get("tts.cacheMaxMB"))
	return writeJSON(w, http.StatusOK, map[string]any{
		"targetLanguage": get("targetLanguage"),
		"scan": map[string]any{
			"autoNext":         getBool("scan.autoNext"),
			"quickFingerprint": getBool("scan.quickFingerprint"),
			"indexEmbedded":    getBool("scan.indexEmbedded"),
			"rescanInterval":   get("scan.rescanInterval"),
			"importLanguages":  get("scan.importLanguages"),
		},
		"search":         map[string]any{"defaultMode": get("search.defaultMode")},
		"tts":            map[string]any{"url": get("tts.url"), "cacheMaxMB": cacheMaxMB},
		"language":       map[string]any{"url": get("language.url")},
		"lemmaProcessor": get("lemmaProcessor"),
	})
}

// rawToString converts a setting value's raw JSON form into the storage string:
// booleans become "true"/"false" (the contract's scan booleans), integers
// become decimal text (tts.cacheMaxMB is an integer), strings pass through
// unchanged, any other shape is 422. Fractions are not accepted: no setting
// needs one, and letting `1.5` into storage would fail Atoi during validation
// anyway, so reject it here.
func rawToString(raw json.RawMessage) (string, error) {
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		if b {
			return "true", nil
		}
		return "false", nil
	}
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
