// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	domaintts "github.com/subrewind/subrewind/internal/domain/tts"
)

// speakReq is the POST /tts/speech body (contract TTSSpeechRequest).
// Speed is a pointer to tell "absent" from "explicitly 0": absent uses the
// default speed, an explicit 0 must be rejected by validation. Voice works the
// same way: absent omits the field so the upstream TTS default voice applies;
// an explicit empty string is invalid (contract minLength 1) and must not slip
// through as "absent". Voice is not persisted in settings (the contract no longer
// has a tts.voice key).
type speakReq struct {
	Text  string   `json:"text"`
	Speed *float64 `json:"speed"`
	Voice *string  `json:"voice"`
}

// mountTTS wires the speech synthesis routes (mandatory-auth surface).
func (s *Server) mountTTS(authed chi.Router) {
	authed.Post("/tts/speech", s.handleSpeak)
}

// handleSpeak synthesizes speech and returns it as an audio/wav binary body;
// X-TTS-Cached marks whether the server-side cache was hit. A binary body instead
// of base64 JSON lets the browser play a Blob directly and saves 33% of the size.
//
// A nil app.TTS (a slim wiring without TTS) is treated as not configured — the
// user is directed to the settings page. Error code mapping lives in writeError
// (tts_not_configured / tts_upstream_error / tts_upstream_timeout).
func (s *Server) handleSpeak(w http.ResponseWriter, r *http.Request) {
	var req speakReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, domain.ErrInvalid)
		return
	}
	if s.app.TTS == nil {
		writeError(w, domaintts.ErrNotConfigured)
		return
	}
	in := application.SpeakInput{Text: req.Text, Speed: req.Speed, Voice: req.Voice}
	res, err := s.app.TTS.Speak(r.Context(), ownerOf(r), in)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", strconv.Itoa(len(res.Audio)))
	w.Header().Set("Cache-Control", "no-store") // the server manages caching itself; no second copy in the browser
	w.Header().Set("X-TTS-Cached", strconv.FormatBool(res.Cached))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Audio)
}
