// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// setDTO is a subtitle set: the single subtitle source of one language for one
// video (a container of cues plus its import origin and the user's
// calibration).
type setDTO struct {
	ID                int64   `json:"id"`
	VideoID           int64   `json:"videoId"`
	Lang              string  `json:"lang"`
	SourceCandidateID *int64  `json:"sourceCandidateId"`
	OffsetMs          int     `json:"offsetMs"`
	IsDefault         bool    `json:"isDefault"`
	Excluded          bool    `json:"excluded"`
	ImportState       string  `json:"importState"`
	ImportError       *string `json:"importError"`
	ImportedAt        *string `json:"importedAt"`
	// SourceChanged: the source file's size/mtime differs from registration
	// (taken via the set's source candidate). A hint only; re-importing is an
	// explicit user action. False when the source is gone.
	SourceChanged bool `json:"sourceChanged"`
}

type setListDTO struct {
	Items []setDTO `json:"items"`
}

// candidateDTO is a subtitle candidate: one subtitle source, scanned or
// registered by hand. Imported marks the ones chosen as a set's source.
type candidateDTO struct {
	ID            int64   `json:"id"`
	VideoID       int64   `json:"videoId"`
	Lang          *string `json:"lang"`
	Kind          string  `json:"kind"`
	Path          *string `json:"path"`
	StreamIndex   *int    `json:"streamIndex"`
	Format        string  `json:"format"`
	Title         *string `json:"title"`
	SourceChanged bool    `json:"sourceChanged"`
	Imported      bool    `json:"imported"`
}

type candidateListDTO struct {
	Items []candidateDTO `json:"items"`
}

// createCandidateReq registers an external subtitle file as a candidate. Path
// is required; an empty Format is inferred from the extension; Lang is the raw
// language tag (en / zh-Hans), empty meaning unknown (imported into an "und"
// set).
type createCandidateReq struct {
	Path   string `json:"path"`
	Format string `json:"format"`
	Lang   string `json:"lang"`
}

type updateSetReq struct {
	IsDefault *bool `json:"isDefault"`
	OffsetMs  *int  `json:"offsetMs"`
	Excluded  *bool `json:"excluded"`
}

// mountSubtitles wires the subtitle set / candidate / VTT routes (all on the
// mandatory-auth surface).
func (s *Server) mountSubtitles(authed chi.Router) {
	authed.Get("/videos/{videoId}/subtitle-sets", s.wrap(s.handleListSets))
	authed.Get("/videos/{videoId}/subtitle-candidates", s.wrap(s.handleListCandidates))
	authed.Post("/videos/{videoId}/subtitle-candidates", s.wrap(s.handleCreateCandidate))
	authed.Patch("/subtitle-sets/{setId}", s.wrap(s.handleUpdateSet))
	authed.Delete("/subtitle-sets/{setId}", s.wrap(s.handleDeleteSet))

	// The contract path is {setId}.vtt; chi has no dotted wildcard, so the
	// route matches the tail segment as {setId} and the .vtt suffix lands in
	// the parameter value. handleVTT strips it, so both URL shapes are
	// accepted.
	authed.Get("/videos/{videoId}/subtitles/{setId}", s.wrap(s.handleVTT))
}

func (s *Server) handleListSets(w http.ResponseWriter, r *http.Request) error {
	videoID := pathID(r, "videoId")
	sets, err := s.app.Subtitles.ListByVideo(r.Context(), ownerOf(r), videoID)
	if err != nil {
		return err
	}
	candidates, err := s.app.Subtitles.ListCandidates(r.Context(), ownerOf(r), videoID)
	if err != nil {
		return err
	}
	items := make([]setDTO, 0, len(sets))
	for i := range sets {
		items = append(items, toSetDTO(&sets[i], candidates))
	}
	return writeJSON(w, http.StatusOK, setListDTO{Items: items})
}

func (s *Server) handleListCandidates(w http.ResponseWriter, r *http.Request) error {
	videoID := pathID(r, "videoId")
	candidates, err := s.app.Subtitles.ListCandidates(r.Context(), ownerOf(r), videoID)
	if err != nil {
		return err
	}
	sets, err := s.app.Subtitles.ListByVideo(r.Context(), ownerOf(r), videoID)
	if err != nil {
		return err
	}
	items := make([]candidateDTO, 0, len(candidates))
	for i := range candidates {
		items = append(items, toCandidateDTO(&candidates[i], sets))
	}
	return writeJSON(w, http.StatusOK, candidateListDTO{Items: items})
}

// handleCreateCandidate registers an external subtitle file as a candidate. The
// response is that candidate, already imported (the use case created its set
// too). That language already having a set is 409 from the use case.
func (s *Server) handleCreateCandidate(w http.ResponseWriter, r *http.Request) error {
	var req createCandidateReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	set, err := s.app.Subtitles.ManualPair(r.Context(), ownerOf(r), application.ManualPairInput{
		VideoID: pathID(r, "videoId"),
		Path:    req.Path,
		Format:  req.Format,
		Lang:    req.Lang,
	})
	if err != nil {
		return err
	}
	candidates, err := s.app.Subtitles.ListCandidates(r.Context(), ownerOf(r), set.VideoID)
	if err != nil {
		return err
	}
	sets := []library.SubtitleSet{*set}
	for i := range candidates {
		if candidates[i].ID == *set.SourceCandidateID {
			return writeJSON(w, http.StatusCreated, toCandidateDTO(&candidates[i], sets))
		}
	}
	return domain.ErrNotFound
}

func (s *Server) handleUpdateSet(w http.ResponseWriter, r *http.Request) error {
	var req updateSetReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	set, err := s.app.Subtitles.Update(r.Context(), ownerOf(r), pathID(r, "setId"), application.SetUpdateInput{
		IsDefault: req.IsDefault,
		OffsetMs:  req.OffsetMs,
		Excluded:  req.Excluded,
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toSetDTO(set, nil))
}

func (s *Server) handleDeleteSet(w http.ResponseWriter, r *http.Request) error {
	id := pathID(r, "setId")
	// The repository's Delete is idempotent on zero rows; the "deleting a
	// missing set is 404" semantics are established by this lookup first (same
	// as handleDeleteDirectory).
	if _, err := s.app.Subtitles.Get(r.Context(), ownerOf(r), id); err != nil {
		return err
	}
	if err := s.app.Subtitles.Delete(r.Context(), ownerOf(r), id); err != nil {
		return err
	}
	return writeNoContent(w)
}

// handleVTT renders a set as WebVTT with the set's offset applied. The .vtt
// suffix is optional (see mountSubtitles); a non-numeric id is 404 rather than
// 422 because it is a path segment identifying a resource, not user input.
func (s *Server) handleVTT(w http.ResponseWriter, r *http.Request) error {
	raw := strings.TrimSuffix(chi.URLParam(r, "setId"), ".vtt")
	setID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return domain.ErrNotFound
	}
	videoID := pathID(r, "videoId")
	text, err := s.app.VTT.Build(r.Context(), ownerOf(r), videoID, setID)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
	return nil
}

func toSetDTO(s *library.SubtitleSet, candidates []library.SubtitleCandidate) setDTO {
	dto := setDTO{
		ID:                s.ID,
		VideoID:           s.VideoID,
		Lang:              s.Lang,
		SourceCandidateID: s.SourceCandidateID,
		OffsetMs:          s.OffsetMs,
		IsDefault:         s.IsDefault,
		Excluded:          s.Excluded,
		ImportState:       string(s.ImportState),
	}
	if s.ImportError != "" {
		e := s.ImportError
		dto.ImportError = &e
	}
	if s.ImportedAt != "" {
		a := s.ImportedAt
		dto.ImportedAt = &a
	}
	if s.SourceCandidateID != nil {
		for i := range candidates {
			if candidates[i].ID == *s.SourceCandidateID {
				dto.SourceChanged = candidates[i].SourceChanged
				break
			}
		}
	}
	return dto
}

func toCandidateDTO(c *library.SubtitleCandidate, sets []library.SubtitleSet) candidateDTO {
	dto := candidateDTO{
		ID:            c.ID,
		VideoID:       c.VideoID,
		Kind:          string(c.Kind),
		Format:        c.Format,
		SourceChanged: c.SourceChanged,
	}
	if c.Lang != "" {
		l := c.Lang
		dto.Lang = &l
	}
	if c.Path != "" {
		p := string(c.Path)
		dto.Path = &p
	}
	if c.StreamIndex != nil {
		dto.StreamIndex = c.StreamIndex
	}
	if c.Title != "" {
		t := c.Title
		dto.Title = &t
	}
	for i := range sets {
		if sets[i].SourceCandidateID != nil && *sets[i].SourceCandidateID == c.ID {
			dto.Imported = true
			break
		}
	}
	return dto
}
