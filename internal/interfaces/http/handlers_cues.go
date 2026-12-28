// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// cueDTO is one subtitle cue. Cues have no sequence number: the list order is
// always (startMs, id) and clients must not rely on id ordering.
type cueDTO struct {
	ID        int64  `json:"id"`
	SetID     int64  `json:"setId"`
	StartMs   int    `json:"startMs"`
	EndMs     int    `json:"endMs"`
	Text      string `json:"text"`
	UpdatedAt string `json:"updatedAt"`
}

type cueListDTO struct {
	Items []cueDTO `json:"items"`
}

// mountCues wires the cue routes (mandatory-auth surface). Only listing is in
// the contract: cues are derived data of a subtitle set and never edited here.
func (s *Server) mountCues(authed chi.Router) {
	authed.Get("/subtitle-sets/{setId}/cues", s.wrap(s.handleListCues))
}

func (s *Server) handleListCues(w http.ResponseWriter, r *http.Request) error {
	cues, err := s.app.Cues.ListBySet(r.Context(), ownerOf(r), pathID(r, "setId"))
	if err != nil {
		return err
	}
	items := make([]cueDTO, 0, len(cues))
	for i := range cues {
		items = append(items, toCueDTO(&cues[i]))
	}
	return writeJSON(w, http.StatusOK, cueListDTO{Items: items})
}

func toCueDTO(c *indexing.Cue) cueDTO {
	return cueDTO{ID: c.ID, SetID: c.SetID, StartMs: c.StartMs, EndMs: c.EndMs, Text: c.Text, UpdatedAt: c.UpdatedAt}
}
