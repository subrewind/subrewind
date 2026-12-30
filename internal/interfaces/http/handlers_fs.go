// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// fsBrowseDeadline bounds one listing at the HTTP surface: a hung network
// volume under /Volumes must not hold the request open (the use case gives up
// and answers 504 browse_timeout).
const fsBrowseDeadline = 5 * time.Second

type fsRootDTO struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	Registered bool   `json:"registered"`
}

type fsRootListDTO struct {
	Items []fsRootDTO `json:"items"`
}

type fsBrowseEntryDTO struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Registered bool   `json:"registered"`
}

// fsBrowseResultDTO mirrors the contract's FsBrowseResult: ParentPath is
// null when the listed path is itself a root (nothing to go up to).
type fsBrowseResultDTO struct {
	Path       string             `json:"path"`
	ParentPath *string            `json:"parentPath"`
	Entries    []fsBrowseEntryDTO `json:"entries"`
}

// mountFs wires the directory picker (mandatory-auth surface): the browsable
// starting points and one listing below them.
func (s *Server) mountFs(authed chi.Router) {
	authed.Get("/fs/roots", s.wrap(s.handleFsRoots))
	authed.Get("/fs/browse", s.wrap(s.handleFsBrowse))
}

func (s *Server) handleFsRoots(w http.ResponseWriter, r *http.Request) error {
	if s.app.Fs == nil {
		return domain.ErrUnsupported
	}
	roots, err := s.app.Fs.Roots(r.Context(), ownerOf(r))
	if err != nil {
		return err
	}
	items := make([]fsRootDTO, 0, len(roots))
	for i := range roots {
		items = append(items, toFsRootDTO(&roots[i]))
	}
	return writeJSON(w, http.StatusOK, fsRootListDTO{Items: items})
}

// handleFsBrowse lists one directory. The use case decides whether the path
// may be shown at all (inside the browsable roots) and why not otherwise; this
// only rejects a missing query parameter, which is a malformed request rather
// than a path problem.
func (s *Server) handleFsBrowse(w http.ResponseWriter, r *http.Request) error {
	if s.app.Fs == nil {
		return domain.ErrUnsupported
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		return domain.InvalidBecause("path is required")
	}
	ctx, cancel := context.WithTimeout(r.Context(), fsBrowseDeadline)
	defer cancel()
	res, err := s.app.Fs.Browse(ctx, ownerOf(r), path)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toFsBrowseResultDTO(res))
}

func toFsRootDTO(r *library.BrowseRoot) fsRootDTO {
	return fsRootDTO{
		Path:       r.Path,
		Kind:       string(r.Kind),
		Label:      r.Label,
		Registered: r.Registered,
	}
}

func toFsBrowseResultDTO(res *library.BrowseResult) fsBrowseResultDTO {
	dto := fsBrowseResultDTO{
		Path:    res.Path,
		Entries: make([]fsBrowseEntryDTO, 0, len(res.Entries)),
	}
	if res.ParentPath != "" {
		dto.ParentPath = &res.ParentPath
	}
	for i := range res.Entries {
		e := &res.Entries[i]
		dto.Entries = append(dto.Entries, fsBrowseEntryDTO{
			Name:       e.Name,
			Path:       e.Path,
			Registered: e.Registered,
		})
	}
	return dto
}
