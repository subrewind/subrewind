// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/api"
	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
)

type userDTO struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type createUserReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type updatePasswordReq struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

type createTokenReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type tokenResp struct {
	AccessToken string `json:"accessToken"`
	TokenType   string `json:"tokenType"`
	ExpiresAt   string `json:"expiresAt"`
}

type systemInfoDTO struct {
	ContractVersion  string   `json:"contractVersion"`
	ServerVersion    string   `json:"serverVersion"`
	UserBootstrapped bool     `json:"userBootstrapped"`
	Languages        []string `json:"languages"`
	// LemmaProcessor / LemmaProcessorMismatch are per-user: the lemmaProcessor
	// setting lives in user_settings, so an anonymous request (owner 0) gets
	// empty values rather than another user's identity.
	LemmaProcessor         string `json:"lemmaProcessor,omitempty"`
	LemmaProcessorMismatch bool   `json:"lemmaProcessorMismatch,omitempty"`
	// LemmaIndex is omitted while progress is unknown (no registered language).
	LemmaIndex *lemmaIndexDTO `json:"lemmaIndex,omitempty"`
}

// lemmaIndexDTO is the lemma index progress: how many cues need lemmatization
// and how many are done. The web client turns it into a percentage while the
// index is being built.
type lemmaIndexDTO struct {
	Total int64 `json:"total"`
	Done  int64 `json:"done"`
}

// mountIdentity wires the identity routes. Account creation and login must stay
// anonymous; everything else is mounted under authed.
func (s *Server) mountIdentity(anon, authed chi.Router) {
	anon.Post("/users", s.wrap(s.handleCreateUser))
	anon.Post("/tokens", s.wrap(s.handleCreateToken))

	authed.Get("/users/me", s.wrap(s.handleGetMe))
	authed.Patch("/users/me", s.wrap(s.handleUpdatePassword))
	authed.Delete("/tokens", s.wrap(s.handleDeleteTokens))
}

// handleSystemInfo answers the anonymous system-info surface (optional auth via
// the Public middleware): owner-independent fields always, the per-user lemma
// fields only when a valid token is present.
func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) error {
	// InfoFor is Info plus the per-user lemma fields. On the public surface a
	// missing or broken token arrives as owner 0, which simply has no settings,
	// so the anonymous response carries the owner-independent part only.
	info, err := s.app.System.InfoFor(r.Context(), ownerOf(r))
	if err != nil {
		return err
	}
	dto := systemInfoDTO{
		ContractVersion:        info.ContractVersion,
		ServerVersion:          info.ServerVersion,
		UserBootstrapped:       info.UserBootstrapped,
		Languages:              info.Languages,
		LemmaProcessor:         info.LemmaProcessor,
		LemmaProcessorMismatch: info.LemmaProcessorMismatch,
	}
	if info.LemmaIndexKnown {
		dto.LemmaIndex = &lemmaIndexDTO{Total: info.LemmaIndexTotal, Done: info.LemmaIndexDone}
	}
	return writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(api.OpenAPI)
}

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(docsHTML(s)))
}

func docsHTML(s *Server) string {
	if s.docsHTML != "" {
		return s.docsHTML
	}
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>SubRewind API Docs</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>body{margin:0;padding:24px;font:14px/1.6 system-ui,sans-serif;color:#1a1a1a;background:#fafafa}
h1{margin:0 0 8px;font-size:20px}p{color:#555;margin:0 0 24px}
redoc{display:block}</style>
</head>
<body>
<h1>SubRewind API</h1>
<p>OpenAPI contract rendered by Redoc. Offline fallback: <a href="/api/v1/openapi.yaml">raw contract</a>.</p>
<redoc spec-url="/api/v1/openapi.yaml"></redoc>
<script src="https://cdn.redoc.ly/redoc/latest/bundles/redoc.standalone.js"></script>
</body>
</html>`
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) error {
	var req createUserReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	u, err := s.app.Users.Bootstrap(r.Context(), req.Username, req.Password)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, toUserDTO(u))
}

func (s *Server) handleGetMe(w http.ResponseWriter, r *http.Request) error {
	u, err := s.app.Users.GetUser(r.Context(), currentOwner(r))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toUserDTO(u))
}

func (s *Server) handleUpdatePassword(w http.ResponseWriter, r *http.Request) error {
	var req updatePasswordReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	u, err := s.app.Users.ChangePassword(r.Context(), currentOwner(r), req.CurrentPassword, req.NewPassword)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toUserDTO(u))
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) error {
	var req createTokenReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	token, exp, err := s.app.Users.IssueToken(r.Context(), req.Username, req.Password)
	if err != nil {
		return err
	}
	s.auth.SetTokenCookie(w, r, token)
	return writeJSON(w, http.StatusOK, tokenResp{
		AccessToken: token,
		TokenType:   "Bearer",
		ExpiresAt:   exp.UTC().Format("2006-01-02T15:04:05.000Z"),
	})
}

func (s *Server) handleDeleteTokens(w http.ResponseWriter, r *http.Request) error {
	if err := s.app.Users.RevokeAllTokens(r.Context(), currentOwner(r)); err != nil {
		return err
	}
	s.auth.ClearTokenCookie(w, r)
	return writeNoContent(w)
}

func toUserDTO(u *application.UserView) userDTO {
	return userDTO{ID: u.ID, Username: u.Username, CreatedAt: isoTime(u.CreatedAt), UpdatedAt: isoTime(u.UpdatedAt)}
}

func isoTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
