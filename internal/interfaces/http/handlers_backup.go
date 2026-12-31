// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"errors"
	"net/http"
	"os"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/backup"
)

// mountBackup wires GET /backup (export) and PUT /backup (restore). Both sit
// in the authed group: the archive carries every account's password hash and
// the restore replaces everything, so neither is anonymous.
func (s *Server) mountBackup(authed chi.Router) {
	authed.Get("/backup", s.wrap(s.handleExportBackup))
	authed.Put("/backup", s.wrap(s.handleRestoreBackup))
}

// handleExportBackup produces the archive and streams it through
// http.ServeContent, which handles Range and conditional requests. The
// archive is a temporary file the handler removes on the way out; it lives
// under the data directory so a large database never round-trips through
// memory.
//
// The response carries the archived database's digest as ETag and is marked
// no-store: the archive is sensitive and must not sit in an intermediary's
// cache.
func (s *Server) handleExportBackup(w http.ResponseWriter, r *http.Request) error {
	if s.app.Backup == nil {
		return domain.ErrUnsupported
	}
	res, err := s.app.Backup.Export(r.Context())
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(res.Path) }()
	f, err := os.Open(res.Path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+res.Name+`"`)
	w.Header().Set("ETag", `"`+res.SHA256+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The name is only used for MIME inference, which is overridden above.
	http.ServeContent(w, r, res.Name, st.ModTime(), f)
	return nil
}

// backupRestoreResultDTO is the 202 body: what was staged, so the client can
// show it while the server restarts.
type backupRestoreResultDTO struct {
	Accepted        bool            `json:"accepted"`
	SHA256          string          `json:"sha256"`
	Bytes           int64           `json:"bytes"`
	SchemaVersion   int             `json:"schemaVersion"`
	ContractVersion string          `json:"contractVersion"`
	Counts          map[string]int64 `json:"counts"`
	StagedAt        string          `json:"stagedAt"`
}

// handleRestoreBackup receives the archive as a raw application/zip body and
// hands it to the use case, which validates and stages it. The 202 is written
// before the restart is requested: the shutdown that follows drains in-flight
// requests, so the client always gets the answer.
func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) error {
	if s.app.Backup == nil {
		return domain.ErrUnsupported
	}
	maxBytes := s.backupMaxBytes
	if maxBytes <= 0 {
		maxBytes = backup.DefaultMaxUploadBytes
	}
	// MaxBytesReader makes the use case's io.Copy fail with a sentinel this
	// maps to 413, and closes the body at the limit so the rest of a huge
	// upload is not read.
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	res, err := s.app.Backup.Restore(r.Context(), r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, backup.ErrArchiveTooLarge) {
			return errPayloadTooLarge
		}
		return err
	}
	if err := writeJSON(w, http.StatusAccepted, backupRestoreResultDTO{
		Accepted:        res.Accepted,
		SHA256:          res.SHA256,
		Bytes:           res.Bytes,
		SchemaVersion:   res.SchemaVersion,
		ContractVersion: res.ContractVersion,
		Counts:          res.Counts,
		StagedAt:        res.StagedAt,
	}); err != nil {
		return err
	}
	s.requestRestart(r, res)
	return nil
}

// requestRestart fires the injected restart signal, at most once per process:
// a second staged restore is impossible (the use case refuses it), and a
// second signal would race the shutdown already in flight.
func (s *Server) requestRestart(r *http.Request, res *application.RestoreResult) {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	if s.restart == nil || s.restartRequested {
		return
	}
	s.restartRequested = true
	s.errorLogger().InfoContext(r.Context(), "restore staged; restarting to apply it",
		"sha256", res.SHA256, "stagedAt", res.StagedAt)
	s.restart()
}
