// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
	infmedia "github.com/subrewind/subrewind/internal/infrastructure/media"
)

type videoDTO struct {
	ID          int64   `json:"id"`
	Source      string  `json:"source"`
	DirectoryID *int64  `json:"directoryId"`
	Path        *string `json:"path"`
	Filename    string  `json:"filename"`
	Size        *int64  `json:"size"`
	MtimeMs     *int64  `json:"mtimeMs"`
	DurationMs  *int64  `json:"durationMs"`
	Container   *string `json:"container"`
	VideoCodec  *string `json:"videoCodec"`
	AudioCodec  *string `json:"audioCodec"`
	State       string  `json:"state"`
	CreatedAt   string  `json:"createdAt"`
	UpdatedAt   string  `json:"updatedAt"`
}

type videoListDTO struct {
	Items      []videoDTO `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

type videoDetailDTO struct {
	videoDTO
	// Sets holds the video's subtitle sets (at most one per language);
	// Candidates every subtitle source, scanned or registered by hand. Only the
	// candidates a set points at produce cues.
	Sets       []setDTO       `json:"sets"`
	Candidates []candidateDTO `json:"candidates"`
}

// mountVideos wires the video list / detail / media stream / play ticket / HLS
// window session routes (all on the mandatory-auth surface). Subtitle sets and
// candidates live in mountSubtitles, cues in mountCues.
//
// The session routes spell out all three file names (index.m3u8 / init.mp4 /
// seg_{n}.m4s): the segment name is a parameter segment with a literal suffix,
// and the contract test compares paths verbatim, so no "equivalence table" is
// kept anywhere.
func (s *Server) mountVideos(authed chi.Router) {
	authed.Get("/videos", s.wrap(s.handleListVideos))
	authed.Get("/videos/{videoId}", s.wrap(s.handleGetVideo))
	authed.Get("/videos/{videoId}/stream", s.wrap(s.handleStream))
	authed.Post("/videos/{videoId}/play", s.wrap(s.handlePlay))
	authed.Get("/videos/{videoId}/play/{sessionId}/index.m3u8", s.wrap(s.handleStreamFile("index.m3u8")))
	authed.Get("/videos/{videoId}/play/{sessionId}/init.mp4", s.wrap(s.handleStreamFile("init.mp4")))
	authed.Get("/videos/{videoId}/play/{sessionId}/seg_{n}.m4s", s.wrap(s.handleStreamSegment))
}

// mountSearch wires the search routes (mandatory-auth surface).
func (s *Server) mountSearch(authed chi.Router) {
	authed.Get("/search", s.wrap(s.handleSearch))
}

func (s *Server) handleListVideos(w http.ResponseWriter, r *http.Request) error {
	q := library.VideoQuery{}
	if v := r.URL.Query().Get("directoryId"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			q.DirectoryID = &n
		}
	}
	if v := r.URL.Query().Get("path"); v != "" {
		q.Path = library.MediaPath(v)
	}
	cursor := int64(0)
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, err := strconv.ParseInt(c, 10, 64)
		if err != nil {
			return domain.ErrInvalid
		}
		cursor = n
	}
	limit := clampLimit(r.URL.Query().Get("limit"))
	vs, next, err := s.app.Videos.List(r.Context(), ownerOf(r), q, cursor)
	if err != nil {
		return err
	}
	items := make([]videoDTO, 0, len(vs))
	for i := range vs {
		items = append(items, s.toVideoDTO(&vs[i]))
	}
	var nextCur *string
	if len(vs) == limit && len(vs) > 0 {
		c := strconv.FormatInt(next, 10)
		nextCur = &c
	}
	return writeJSON(w, http.StatusOK, videoListDTO{Items: items, NextCursor: nextCur})
}

func (s *Server) handleGetVideo(w http.ResponseWriter, r *http.Request) error {
	v, err := s.app.Videos.Get(r.Context(), ownerOf(r), pathID(r, "videoId"))
	if err != nil {
		return err
	}
	sets, err := s.app.Subtitles.ListByVideo(r.Context(), ownerOf(r), v.ID)
	if err != nil {
		return err
	}
	candidates, err := s.app.Subtitles.ListCandidates(r.Context(), ownerOf(r), v.ID)
	if err != nil {
		return err
	}
	dto := videoDetailDTO{
		videoDTO:   s.toVideoDTO(v),
		Sets:       make([]setDTO, 0, len(sets)),
		Candidates: make([]candidateDTO, 0, len(candidates)),
	}
	for i := range sets {
		dto.Sets = append(dto.Sets, toSetDTO(&sets[i], candidates))
	}
	for i := range candidates {
		dto.Candidates = append(dto.Candidates, toCandidateDTO(&candidates[i], sets))
	}
	return writeJSON(w, http.StatusOK, dto)
}

// handleStream serves the original file as-is. http.ServeContent provides
// Range / 206 / If-Range; ModTime is the stored mtime so a stale
// Last-Modified never comes from the current clock. A file that vanished from
// disk since the scan is 404, not 500: to the client it is simply gone.
// The route is registered for GET only, so a HEAD request is answered 405 by
// the router and never reaches ServeContent.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) error {
	_, src, err := s.app.Stream.Open(r.Context(), ownerOf(r), pathID(r, "videoId"))
	if err != nil {
		return err
	}
	f, err := os.Open(src.Path)
	if err != nil {
		return domain.ErrNotFound
	}
	defer func() { _ = f.Close() }()
	name := src.Name
	if name == "" {
		name = "video"
	}
	http.ServeContent(w, r, name, src.ModTime, f)
	return nil
}

// playRequestDTO is the body of POST /videos/{id}/play. All three capability
// sets may be omitted: all omitted = no decision = the original file.
type playRequestDTO struct {
	StartMs     int64    `json:"startMs"`
	Containers  []string `json:"containers"`
	VideoCodecs []string `json:"videoCodecs"`
	AudioCodecs []string `json:"audioCodecs"`
}

// playResponseDTO is the play ticket: mode is for logging and diagnostics
// only; startMs is the window origin (original-file time).
type playResponseDTO struct {
	Mode    string `json:"mode"`
	URL     string `json:"url"`
	StartMs int64  `json:"startMs"`
}

// handlePlay requests playback: picks the tier from the client's capabilities
// and issues a ticket. A new session → 201; a reused session or the original
// tier (nothing was created) → 200. Unsatisfiable capabilities → 422
// unsupported_capabilities; concurrent sessions full → 503 too_many_streams
// with Retry-After.
//
// The body may be omitted (the desktop client sends no capabilities: no
// decision = original). ContentLength == 0 is the "omitted" signal; a body,
// when present, must be valid JSON.
func (s *Server) handlePlay(w http.ResponseWriter, r *http.Request) error {
	if s.app.Playback == nil {
		return errors.New("playback is not configured")
	}
	var body playRequestDTO
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return domain.ErrInvalid
		}
	}
	ticket, err := s.app.Playback.Play(r.Context(), ownerOf(r), pathID(r, "videoId"), application.PlaybackInput{
		StartMs: body.StartMs,
		Caps: library.Capabilities{
			Containers:  nameSet(body.Containers),
			VideoCodecs: nameSet(body.VideoCodecs),
			AudioCodecs: nameSet(body.AudioCodecs),
		},
	})
	if err != nil {
		if errors.Is(err, application.ErrTooManyStreams) {
			// An explicit refusal with a retry hint, never a queue: waiting
			// inside the request would hide ffmpeg's start-up cost behind a
			// response of unknown timing.
			w.Header().Set("Retry-After", "5")
		}
		return err
	}
	status := http.StatusOK
	if ticket.Created {
		status = http.StatusCreated
	}
	return writeJSON(w, status, playResponseDTO{Mode: string(ticket.Tier), URL: ticket.URL, StartMs: ticket.StartMs})
}

// nameSet turns the declared name list into a set: trimmed, lowercased, empty
// entries dropped. Case-folding is lenient towards the caller (HEVC and hevc
// are the same name); spellings the server does not know still never match.
func nameSet(names []string) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			set[n] = true
		}
	}
	return set
}

// streamReadyWait caps how long an unready file is waited for: ffmpeg usually
// produces the first segment within a second, and past this the client gets a
// 404 and retries, which an HLS player does anyway.
const streamReadyWait = 3 * time.Second

// streamReadyPoll is the poll interval while waiting for a file.
const streamReadyPoll = 50 * time.Millisecond

// handleStreamFile serves a fixed file of the session directory (manifest /
// init). Both appear only after ffmpeg has started, so they go through the
// same short wait-then-404.
func (s *Server) handleStreamFile(name string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		return s.serveSessionFile(w, r, name)
	}
}

// handleStreamSegment serves the n-th segment (file name seg_NNN.m4s).
func (s *Server) handleStreamSegment(w http.ResponseWriter, r *http.Request) error {
	n, err := strconv.Atoi(chi.URLParam(r, "n"))
	if err != nil || n < 0 {
		return domain.ErrNotFound
	}
	return s.serveSessionFile(w, r, infmedia.SegmentName(n))
}

// serveSessionFile looks up the session (authorized by owner: someone else's
// sessionId is as good as nonexistent), waits until the file is servable and
// sends it. Every response carries Cache-Control: no-store: sessions are
// short-lived, and any intermediate cache would point at something that no
// longer exists once the session is over.
//
// "Servable" is not "exists": ffmpeg writes in place. The init segment is
// written when the first segment starts and the manifest is rewritten whole
// every time a segment is produced. The ticket returns right after ffmpeg
// starts and the client immediately asks for init / manifest, so an "exists"
// check would send half-written content. Readiness is therefore judged by
// content (see readReadyFile): segments rely on ffmpeg's temp_file flag
// (renamed into place once complete, so existence means complete); the manifest
// must be structurally complete; the init segment must already be referenced by
// a complete manifest. The wait is bounded; on timeout, 404.
//
// The idle timer is refreshed only after a file has actually been sent (Touch):
// a lookup never extends a session, otherwise repeatedly requesting a segment
// that will never appear (out of range, misspelled) would keep the session and
// ffmpeg alive indefinitely, and a transcode session keeps burning CPU.
func (s *Server) serveSessionFile(w http.ResponseWriter, r *http.Request, name string) error {
	if s.app.StreamSessions == nil {
		return errors.New("playback is not configured")
	}
	owner := ownerOf(r)
	sessionID := chi.URLParam(r, "sessionId")
	sess, ok := s.app.StreamSessions.Lookup(owner, sessionID)
	if !ok {
		return domain.ErrNotFound
	}
	content, err := readWhenReady(r, sess, name)
	if err != nil {
		return domain.ErrNotFound
	}
	s.app.StreamSessions.Touch(owner, sessionID)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", streamContentType(name))
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	_, _ = w.Write(content)
	return nil
}

// streamFile is one of the servable files of a session directory.
type streamFile int

const (
	filePlaylist streamFile = iota
	fileInit
	fileSegment
)

// kindOf classifies by file name; the contract knows only three names, the
// router keeps everything else out.
func kindOf(name string) streamFile {
	switch name {
	case "index.m3u8":
		return filePlaylist
	case "init.mp4":
		return fileInit
	default:
		return fileSegment
	}
}

// readWhenReady reads a servable file's content. While it is not ready it
// retries every streamReadyPoll until it is ready, the session's ffmpeg has
// exited (one last look after that), or streamReadyWait has passed; the latter
// two return an error. A cancelled request context returns at once: the
// client is gone, no need to keep waiting.
func readWhenReady(r *http.Request, sess *application.StreamSession, name string) ([]byte, error) {
	kind := kindOf(name)
	deadline := time.Now().Add(streamReadyWait)
	for {
		if content, ok := readReadyFile(sess, name, kind); ok {
			return content, nil
		}
		if time.Now().After(deadline) {
			return nil, os.ErrNotExist
		}
		select {
		case <-sess.Done():
			// Process exit and file landing may be one poll apart: look once more.
			if content, ok := readReadyFile(sess, name, kind); ok {
				return content, nil
			}
			return nil, os.ErrNotExist
		case <-time.After(streamReadyPoll):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
}

// readReadyFile reads the file and decides whether it is servable; not
// servable returns ok=false (wait for the next round).
//
//   - segment: ffmpeg runs with -hls_flags temp_file, so existence means
//     complete; serve what was read;
//   - manifest: the structure must be complete (playlistComplete);
//   - init: the manifest is complete (at least one segment written, by which
//     time init has long been settled) and init itself is non-empty. init is
//     not written via temp_file: it is written when the first segment starts,
//     so an "exists" check alone would read a truncated file.
func readReadyFile(sess *application.StreamSession, name string, kind streamFile) ([]byte, bool) {
	if kind == fileInit || kind == filePlaylist {
		playlist, err := os.ReadFile(sess.Path("index.m3u8"))
		if err != nil || !playlistComplete(playlist) {
			return nil, false
		}
		if kind == filePlaylist {
			return playlist, true
		}
	}
	content, err := os.ReadFile(sess.Path(name))
	if err != nil || len(content) == 0 {
		return nil, false
	}
	return content, true
}

// playlistComplete decides whether the manifest is one complete rewrite:
// ffmpeg rewrites the whole file for every segment, and a half-written one
// lacks the tail (possibly even #EXTM3U). Complete = starts with #EXTM3U, has
// EXT-X-MAP, has at least one segment reference, and the last line is a
// segment name or ENDLIST (a truncated manifest's last line is usually not a
// complete URI).
func playlistComplete(b []byte) bool {
	text := string(b)
	if !strings.HasPrefix(text, "#EXTM3U") || !strings.Contains(text, "#EXT-X-MAP") || !strings.Contains(text, "#EXTINF") {
		return false
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	return strings.HasSuffix(last, ".m4s") || last == "#EXT-X-ENDLIST"
}

// streamContentType picks the Content-Type of a session file: the manifest is
// HLS, init and segments are fMP4.
func streamContentType(name string) string {
	switch {
	case strings.HasSuffix(name, ".m3u8"):
		return "application/vnd.apple.mpegurl"
	case strings.HasSuffix(name, ".m4s"):
		return "video/iso.segment"
	default:
		return "video/mp4"
	}
}

type searchHitDTO struct {
	CueID          int64          `json:"cueId"`
	VideoID        int64          `json:"videoId"`
	VideoFilename  string         `json:"videoFilename"`
	DirectoryAlias *string        `json:"directoryAlias"`
	SetID          int64          `json:"setId"`
	StartMs        int            `json:"startMs"`
	EndMs          int            `json:"endMs"`
	Text           string         `json:"text"`
	Highlights     []highlightDTO `json:"highlights"`
	// Source / Platform / Links are the contract's online-video additions
	// (1.2.0): source decides which playback URL the client uses, platform is
	// the online video's platform for display (null for a local video), links
	// carries the URLs the client may open.
	Source   string   `json:"source"`
	Platform *string  `json:"platform"`
	Links    linksDTO `json:"links"`
}

// linksDTO holds the playback links of a hit. External is the playback page
// URL of an online video (built by the use case from the platform identity,
// time position included); null for a local video or when no platform adapter
// could build it — the client then takes its "no link" branch. A partial
// address is never filled in.
type linksDTO struct {
	External *string `json:"external"`
}

type highlightDTO struct {
	Start  int `json:"start"`
	Length int `json:"length"`
}

type searchRespDTO struct {
	Items         []searchHitDTO `json:"items"`
	NextCursor    *string        `json:"nextCursor"`
	Truncated     bool           `json:"truncated"`
	LemmaDegraded bool           `json:"lemmaDegraded"`
}

// handleSearch runs a search. The "absent" shapes of the two scope parameters
// each mean something different and must not be merged:
//   - directoryIds absent = unrestricted (nil); explicitly empty = restricted
//     to the empty set (a non-nil empty slice). Query().Get returns "" for both,
//     so Has decides.
//   - includeOnline absent = online videos included (nil); present, it must be
//     true / false — anything else is 422 and never silently treated as the
//     default.
//
// An empty scope (empty directory set + includeOnline=false) is rejected by
// the use case with 422, not here: that is use case semantics, not an
// interface-layer parsing detail.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) error {
	params := r.URL.Query()
	q := params.Get("q")
	mode := params.Get("mode")
	filename := params.Get("filename")
	limit := clampLimit(params.Get("limit"))
	cursor := params.Get("cursor")

	var dirs []int64
	if params.Has("directoryIds") {
		ids, ok := parseDirectoryIDs(params.Get("directoryIds"))
		if !ok {
			return domain.ErrInvalid
		}
		dirs = ids
	}
	var includeOnline *bool
	if params.Has("includeOnline") {
		v, ok := parseStrictBool(params.Get("includeOnline"))
		if !ok {
			return domain.ErrInvalid
		}
		includeOnline = &v
	}

	out, err := s.app.Search.Search(r.Context(), ownerOf(r), application.SearchInput{
		Query: q, Mode: mode, DirectoryIDs: dirs, IncludeOnline: includeOnline,
		Filename: filename, Limit: limit, Cursor: cursor,
	})
	if err != nil {
		return err
	}
	items := make([]searchHitDTO, 0, len(out.Items))
	for _, h := range out.Items {
		dto := searchHitDTO{
			CueID:         h.CueID,
			VideoID:       h.VideoID,
			VideoFilename: h.VideoFilename,
			SetID:         h.SetID,
			StartMs:       h.StartMs,
			EndMs:         h.EndMs,
			Text:          h.Text,
			Highlights:    make([]highlightDTO, 0, len(h.Highlights)),
			Source:        h.Source,
		}
		if h.DirectoryAlias != "" {
			dto.DirectoryAlias = &h.DirectoryAlias
		}
		// The platform name is meaningful only on an online hit (the web client
		// shows a badge / the platform name); a local hit keeps null, not "".
		if h.Platform != "" {
			dto.Platform = &h.Platform
		}
		for _, hl := range h.Highlights {
			dto.Highlights = append(dto.Highlights, highlightDTO{Start: hl.Start, Length: hl.Length})
		}
		// When no URL can be built (no adapter and the like) the use case
		// leaves it empty and this stays null: the web client takes its "no
		// link" branch, and a half-built address is never sent.
		if h.ExternalURL != "" {
			dto.Links.External = &h.ExternalURL
		}
		items = append(items, dto)
	}
	var nextCur *string
	if out.NextCursor != "" {
		nextCur = &out.NextCursor
	}
	return writeJSON(w, http.StatusOK, searchRespDTO{
		Items: items, NextCursor: nextCur, Truncated: out.Truncated, LemmaDegraded: out.LemmaDegraded,
	})
}

// toVideoDTO assembles the video DTO. Playability is not decided here: it
// depends on the client's capabilities and is only computed when playback is
// requested (POST /videos/{id}/play).
func (s *Server) toVideoDTO(v *library.Video) videoDTO {
	dto := videoDTO{
		ID:        v.ID,
		Source:    string(v.Source),
		Filename:  v.Filename,
		State:     string(v.State),
		CreatedAt: v.CreatedAt,
		UpdatedAt: v.UpdatedAt,
	}
	if v.DirectoryID != nil {
		dto.DirectoryID = v.DirectoryID
	}
	if v.Path != "" {
		p := string(v.Path)
		dto.Path = &p
	}
	dto.Size = v.Size
	dto.MtimeMs = v.MtimeMs
	dto.DurationMs = v.DurationMs
	if v.Container != "" {
		c := v.Container
		dto.Container = &c
	}
	if v.VideoCodec != "" {
		c := v.VideoCodec
		dto.VideoCodec = &c
	}
	if v.AudioCodec != "" {
		c := v.AudioCodec
		dto.AudioCodec = &c
	}
	return dto
}
