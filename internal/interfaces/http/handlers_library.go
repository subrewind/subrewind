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

type mediaDirDTO struct {
	ID           int64   `json:"id"`
	Path         string  `json:"path"`
	HostPathHint *string `json:"hostPathHint"`
	Alias        *string `json:"alias"`
	Enabled      bool    `json:"enabled"`
	IndexScope   bool    `json:"indexScope"`
	SortOrder    int     `json:"sortOrder"`
	VideoCount   int64   `json:"videoCount"`
	CueCount     int64   `json:"cueCount"`
	CreatedAt    string  `json:"createdAt"`
	UpdatedAt    string  `json:"updatedAt"`
	// ScanStartedAt / ScanCompletedAt are null until the event happened;
	// ScanState is derived from them plus the two unfinished-work counts, never
	// stored. The client picks its button from ScanState alone.
	ScanStartedAt   *string `json:"scanStartedAt"`
	ScanCompletedAt *string `json:"scanCompletedAt"`
	ScanState       string  `json:"scanState"`
	PendingSets     int64   `json:"pendingSets"`
	NullLemmaCues   int64   `json:"nullLemmaCues"`
}

type mediaDirListDTO struct {
	Items []mediaDirDTO `json:"items"`
}

type createDirReq struct {
	Path         string `json:"path"`
	HostPathHint string `json:"hostPathHint"`
	Alias        string `json:"alias"`
	IndexScope   *bool  `json:"indexScope"`
}

type updateDirReq struct {
	HostPathHint *string `json:"hostPathHint"`
	Alias        *string `json:"alias"`
	Enabled      *bool   `json:"enabled"`
	IndexScope   *bool   `json:"indexScope"`
	SortOrder    *int    `json:"sortOrder"`
}

// mountLibrary wires the media directory routes (mandatory-auth surface).
func (s *Server) mountLibrary(authed chi.Router) {
	authed.Get("/media-directories", s.wrap(s.handleListDirectories))
	authed.Post("/media-directories", s.wrap(s.handleCreateDirectory))
	authed.Get("/media-directories/{directoryId}", s.wrap(s.handleGetDirectory))
	authed.Patch("/media-directories/{directoryId}", s.wrap(s.handleUpdateDirectory))
	authed.Delete("/media-directories/{directoryId}", s.wrap(s.handleDeleteDirectory))
}

func (s *Server) handleListDirectories(w http.ResponseWriter, r *http.Request) error {
	dirs, err := s.app.Dirs.List(r.Context(), ownerOf(r))
	if err != nil {
		return err
	}
	items := make([]mediaDirDTO, 0, len(dirs))
	for i := range dirs {
		items = append(items, toDirDTO(&dirs[i]))
	}
	return writeJSON(w, http.StatusOK, mediaDirListDTO{Items: items})
}

func (s *Server) handleCreateDirectory(w http.ResponseWriter, r *http.Request) error {
	var req createDirReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	// The contract defaults indexScope to true; an omitted field must not be
	// read as false.
	indexScope := true
	if req.IndexScope != nil {
		indexScope = *req.IndexScope
	}
	d, err := s.app.Dirs.Create(r.Context(), ownerOf(r), application.DirectoryCreateInput{
		Path:         req.Path,
		HostPathHint: req.HostPathHint,
		Alias:        req.Alias,
		IndexScope:   indexScope,
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, toDirDTO(d))
}

func (s *Server) handleGetDirectory(w http.ResponseWriter, r *http.Request) error {
	d, err := s.app.Dirs.Get(r.Context(), ownerOf(r), pathID(r, "directoryId"))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toDirDTO(d))
}

func (s *Server) handleUpdateDirectory(w http.ResponseWriter, r *http.Request) error {
	var req updateDirReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	d, err := s.app.Dirs.Update(r.Context(), ownerOf(r), pathID(r, "directoryId"), application.DirectoryUpdateInput{
		HostPathHint: req.HostPathHint,
		Alias:        req.Alias,
		Enabled:      req.Enabled,
		IndexScope:   req.IndexScope,
		SortOrder:    req.SortOrder,
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toDirDTO(d))
}

// handleDeleteDirectory does not delete synchronously: it creates a
// remove-directory job and returns 202 with it. The existence check comes first
// so a missing directory is 404 rather than a job that fails later; it also
// surfaces the 409 the use case raises when a conflicting job is active.
func (s *Server) handleDeleteDirectory(w http.ResponseWriter, r *http.Request) error {
	id := pathID(r, "directoryId")
	if _, err := s.app.Dirs.Get(r.Context(), ownerOf(r), id); err != nil {
		return err
	}
	j, err := s.app.Jobs.CreateImplicitRemove(r.Context(), ownerOf(r), id)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusAccepted, toJobDTO(j))
}

func toDirDTO(d *library.MediaDirectory) mediaDirDTO {
	dto := mediaDirDTO{
		ID:            d.ID,
		Path:          string(d.Path),
		Enabled:       d.Enabled,
		IndexScope:    d.IndexScope,
		SortOrder:     d.SortOrder,
		VideoCount:    d.VideoCount,
		CueCount:      d.CueCount,
		CreatedAt:     d.CreatedAt,
		UpdatedAt:     d.UpdatedAt,
		ScanState:     string(d.ScanState()),
		PendingSets:   d.PendingSets,
		NullLemmaCues: d.NullLemmaCues,
	}
	if d.HostPathHint != "" {
		dto.HostPathHint = &d.HostPathHint
	}
	if d.Alias != "" {
		dto.Alias = &d.Alias
	}
	if d.ScanStartedAt != "" {
		dto.ScanStartedAt = &d.ScanStartedAt
	}
	if d.ScanCompletedAt != "" {
		dto.ScanCompletedAt = &d.ScanCompletedAt
	}
	return dto
}

// mountJobs wires the job routes (mandatory-auth surface).
func (s *Server) mountJobs(authed chi.Router) {
	authed.Get("/jobs", s.wrap(s.handleListJobs))
	authed.Post("/jobs", s.wrap(s.handleCreateJob))
	authed.Get("/jobs/{jobId}", s.wrap(s.handleGetJob))
	authed.Delete("/jobs/{jobId}", s.wrap(s.handleCancelJob))
}

type jobDTO struct {
	ID         int64          `json:"id"`
	Type       string         `json:"type"`
	State      string         `json:"state"`
	Scope      map[string]any `json:"scope,omitempty"`
	Progress   *float64       `json:"progress"`
	Detail     *string        `json:"detail"`
	Error      *string        `json:"error"`
	CreatedAt  string         `json:"createdAt"`
	StartedAt  *string        `json:"startedAt"`
	FinishedAt *string        `json:"finishedAt"`
}

type jobListDTO struct {
	Items      []jobDTO `json:"items"`
	NextCursor *string  `json:"nextCursor"`
}

type createJobReq struct {
	Type  string                `json:"type"`
	Scope *application.JobScope `json:"scope"`
}

// handleListJobs pages by id descending: the cursor is the id of the last item
// of the previous page, so a fresh list starts above every existing id. An
// unparseable cursor is 422 rather than silently treated as the first page.
func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) error {
	limit := clampLimit(r.URL.Query().Get("limit"))
	state := r.URL.Query().Get("state")
	jt := r.URL.Query().Get("type")
	after := int64(1) << 40
	if c := r.URL.Query().Get("cursor"); c != "" {
		v, err := strconv.ParseInt(c, 10, 64)
		if err != nil {
			return domain.ErrInvalid
		}
		after = v
	}
	jobs, err := s.app.Jobs.List(r.Context(), ownerOf(r), state, jt, after, limit)
	if err != nil {
		return err
	}
	items := make([]jobDTO, 0, len(jobs))
	for i := range jobs {
		items = append(items, toJobDTO(&jobs[i]))
	}
	// A full page may have more behind it; a short one certainly does not.
	var next *string
	if len(jobs) == limit && len(jobs) > 0 {
		c := strconv.FormatInt(jobs[len(jobs)-1].ID, 10)
		next = &c
	}
	return writeJSON(w, http.StatusOK, jobListDTO{Items: items, NextCursor: next})
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) error {
	var req createJobReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return domain.ErrInvalid
	}
	var scope application.JobScope
	if req.Scope != nil {
		scope = *req.Scope
	}
	j, err := s.app.Jobs.Create(r.Context(), ownerOf(r), application.JobCreateInput{Type: req.Type, Scope: scope})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusAccepted, toJobDTO(j))
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) error {
	j, err := s.app.Jobs.Get(r.Context(), ownerOf(r), pathID(r, "jobId"))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, toJobDTO(j))
}

// handleCancelJob always answers 202 with the job's current view: a queued job
// is already cancelled in that view, a running one is still running (the
// worker finalizes it). A terminal job is rejected by the use case (409).
func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) error {
	j, err := s.app.Jobs.RequestCancel(r.Context(), ownerOf(r), pathID(r, "jobId"))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusAccepted, toJobDTO(j))
}

func toJobDTO(j *application.JobView) jobDTO {
	dto := jobDTO{
		ID:        j.ID,
		Type:      j.Type,
		State:     string(j.State),
		Progress:  j.Progress,
		CreatedAt: j.CreatedAt,
	}
	if j.Detail != "" {
		dto.Detail = &j.Detail
	}
	if j.Error != "" {
		dto.Error = &j.Error
	}
	if j.StartedAt != "" {
		dto.StartedAt = &j.StartedAt
	}
	if j.FinishedAt != "" {
		dto.FinishedAt = &j.FinishedAt
	}
	if j.Scope != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(j.Scope), &m); err == nil {
			dto.Scope = m
		}
	}
	return dto
}

// clampLimit keeps limit inside the contract's 1..200 range; anything missing
// or malformed falls back to the default of 50.
func clampLimit(v string) int {
	if v == "" {
		return 50
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 50
	}
	if n > 200 {
		return 200
	}
	return n
}

// parseDirectoryIDs parses the comma-separated directoryIds scope. An empty
// string is a legal "restrict to the empty set" and yields a non-nil empty
// slice (it must short-circuit before Split, which would turn "" into one
// empty element and reject it). Any non-integer item fails the whole list:
// dropping items silently would make an all-garbage list look like nil, i.e.
// "unrestricted", contradicting that the scope is an explicit choice.
func parseDirectoryIDs(v string) ([]int64, bool) {
	if v == "" {
		return []int64{}, true
	}
	out := make([]int64, 0, strings.Count(v, ",")+1)
	for part := range strings.SplitSeq(v, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// parseStrictBool accepts only the true / false spellings the contract
// documents (case-insensitive). strconv.ParseBool is deliberately not used: it
// also takes 1 / 0 / t / f and friends, and the contract says only true /
// false, so the implementation must not be wider than the contract. The second
// result reports whether v was a recognised spelling.
func parseStrictBool(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}
