// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"os"
	"path/filepath"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// DirectoryService is the media directory CRUD use case.
type DirectoryService struct {
	dirs  directoryRepo
	clock domain.Clock
}

type directoryRepo interface {
	List(ctx domain.Context, owner domain.OwnerID) ([]library.MediaDirectory, error)
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.MediaDirectory, error)
	FindByPath(ctx domain.Context, owner domain.OwnerID, path library.MediaPath) (*library.MediaDirectory, error)
	Create(ctx domain.Context, d *library.MediaDirectory) error
	Update(ctx domain.Context, d *library.MediaDirectory) error
	Delete(ctx domain.Context, owner domain.OwnerID, id int64) error
}

// NewDirectoryService builds the use case; clock is the source of the
// directory's created_at / updated_at (tests inject a controllable clock).
func NewDirectoryService(dirs directoryRepo, clock domain.Clock) *DirectoryService {
	return &DirectoryService{dirs: dirs, clock: clock}
}

// DirectoryCreateInput creates a directory. Path is required (empty = 422) and
// normalized through MediaPath.Normalize before storage; a new directory is
// always Enabled and takes IndexScope from the input.
type DirectoryCreateInput struct {
	Path         string
	HostPathHint string
	Alias        string
	IndexScope   bool
}

// Create registers a directory. The path is stored exactly as the client sent
// it (the web client cleans user-pasted input before submitting; the server
// never rewrites a client's path) and must be absolute and exist as a
// directory: an entry pointing at nothing would only fail at scan time with a
// job error, hours after the user typed it — the check belongs at the input
// boundary. A duplicate path is ErrConflict, an unusable path an ErrInvalid
// that names the reason (both mapped by the interface layer).
func (s *DirectoryService) Create(ctx domain.Context, owner domain.OwnerID, in DirectoryCreateInput) (*library.MediaDirectory, error) {
	if in.Path == "" {
		return nil, domain.ErrInvalid
	}
	path := library.MediaPath(in.Path).Normalize()
	if !filepath.IsAbs(string(path)) {
		return nil, domain.InvalidBecause("path must be absolute: " + string(path))
	}
	if info, err := os.Stat(string(path)); err != nil {
		return nil, domain.InvalidBecause("path does not exist on the server: " + string(path))
	} else if !info.IsDir() {
		return nil, domain.InvalidBecause("path is not a directory: " + string(path))
	}
	if _, err := s.dirs.FindByPath(ctx, owner, path); err == nil {
		return nil, domain.ErrConflict
	} else if !isNotFound(err) {
		return nil, err
	}
	now := isoNow(s.clock)
	d := &library.MediaDirectory{
		OwnerID:      owner,
		Path:         path,
		HostPathHint: in.HostPathHint,
		Alias:        in.Alias,
		Enabled:      true,
		IndexScope:   in.IndexScope,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.dirs.Create(ctx, d); err != nil {
		return nil, err
	}
	return s.dirs.Get(ctx, owner, d.ID)
}

func isNotFound(err error) bool {
	return err == domain.ErrNotFound
}

// List lists every directory of the owner, ordered by sort_order and id (with
// the video and cue counts).
func (s *DirectoryService) List(ctx domain.Context, owner domain.OwnerID) ([]library.MediaDirectory, error) {
	return s.dirs.List(ctx, owner)
}

// Get fetches a directory; ErrNotFound when it belongs to another owner.
func (s *DirectoryService) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.MediaDirectory, error) {
	return s.dirs.Get(ctx, owner, id)
}

// DirectoryUpdateInput updates a directory (pointer semantics: nil = keep).
type DirectoryUpdateInput struct {
	HostPathHint *string
	Alias        *string
	Enabled      *bool
	IndexScope   *bool
	SortOrder    *int
}

// Update overwrites only the non-nil fields of the input; the rest keep their
// stored values.
func (s *DirectoryService) Update(ctx domain.Context, owner domain.OwnerID, id int64, in DirectoryUpdateInput) (*library.MediaDirectory, error) {
	d, err := s.dirs.Get(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if in.HostPathHint != nil {
		d.HostPathHint = *in.HostPathHint
	}
	if in.Alias != nil {
		d.Alias = *in.Alias
	}
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	if in.IndexScope != nil {
		d.IndexScope = *in.IndexScope
	}
	if in.SortOrder != nil {
		d.SortOrder = *in.SortOrder
	}
	d.UpdatedAt = isoNow(s.clock)
	if err := s.dirs.Update(ctx, d); err != nil {
		return nil, err
	}
	return s.dirs.Get(ctx, owner, id)
}

// VideoService is the read-only video query use case.
type VideoService struct {
	videos videoReadRepo
}

type videoReadRepo interface {
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.Video, error)
	FindByPath(ctx domain.Context, owner domain.OwnerID, path library.MediaPath) (*library.Video, error)
	List(ctx domain.Context, owner domain.OwnerID, q library.VideoQuery, cur library.Cursor) ([]library.Video, library.Cursor, error)
}

// NewVideoService builds the read-only video queries.
func NewVideoService(videos videoReadRepo) *VideoService {
	return &VideoService{videos: videos}
}

// Get fetches a video; ErrNotFound when it belongs to another owner.
func (s *VideoService) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.Video, error) {
	return s.videos.Get(ctx, owner, id)
}

// FindByPath looks a local video up by path; the repository normalizes the path
// before matching, ErrNotFound when absent.
func (s *VideoService) FindByPath(ctx domain.Context, owner domain.OwnerID, path string) (*library.Video, error) {
	return s.videos.FindByPath(ctx, owner, library.MediaPath(path))
}

// List lists videos by cursor; cursor 0 starts from the beginning and the
// returned value is the next page's cursor.
func (s *VideoService) List(ctx domain.Context, owner domain.OwnerID, q library.VideoQuery, cursor int64) ([]library.Video, int64, error) {
	vs, cur, err := s.videos.List(ctx, owner, q, library.Cursor{Value: cursor})
	return vs, cur.Value, err
}

// SubtitleService manages subtitle sets: manual pairing of external files and
// the user's calibration.
type SubtitleService struct {
	sets       setRepo
	candidates candidateRepo
	videos     videoReadRepo
	clock      domain.Clock
	tx         domain.TxManager
	// jobs is the job-creation port. Nothing in this scope submits jobs any more
	// (the candidate import and the regenerate entry points were cut), but the
	// parameter stays in the constructor so the wiring in app.go is unchanged
	// should a use case need it again. May be nil.
	jobs jobCreator
}

// jobCreator is the use-case-level port for submitting asynchronous jobs; the
// production implementation is *JobService.
type jobCreator interface {
	Create(ctx domain.Context, owner domain.OwnerID, in JobCreateInput) (*indexing.Job, error)
}

type setRepo interface {
	ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleSet, error)
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.SubtitleSet, error)
	Save(ctx domain.Context, s *library.SubtitleSet) error
	Delete(ctx domain.Context, owner domain.OwnerID, id int64) error
}

type candidateRepo interface {
	ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleCandidate, error)
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.SubtitleCandidate, error)
	Save(ctx domain.Context, c *library.SubtitleCandidate) error
}

// NewSubtitleService builds the use case. tx is the transaction port and must
// be non-nil: ManualPair (register the candidate and create the set) and Update
// (make the default set the sole default) both rely on it for all-or-nothing
// writes. jobs is kept for wiring compatibility (see the field comment).
func NewSubtitleService(sets setRepo, candidates candidateRepo, videos videoReadRepo, clock domain.Clock, tx domain.TxManager, jobs jobCreator) *SubtitleService {
	return &SubtitleService{sets: sets, candidates: candidates, videos: videos, clock: clock, tx: tx, jobs: jobs}
}

// ListByVideo lists the subtitle sets of a video. The video is checked first
// (existence and ownership, the repository error is returned as is), so a
// videoID cannot be used to probe another owner's sets.
func (s *SubtitleService) ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleSet, error) {
	if _, err := s.videos.Get(ctx, owner, videoID); err != nil {
		return nil, err
	}
	return s.sets.ListByVideo(ctx, owner, videoID)
}

// ListCandidates lists every subtitle candidate of a video. Like ListByVideo it
// checks the video's ownership first so a videoID cannot probe another owner's
// candidates.
func (s *SubtitleService) ListCandidates(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleCandidate, error) {
	if _, err := s.videos.Get(ctx, owner, videoID); err != nil {
		return nil, err
	}
	return s.candidates.ListByVideo(ctx, owner, videoID)
}

// Get fetches a subtitle set; ErrNotFound when it belongs to another owner.
func (s *SubtitleService) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.SubtitleSet, error) {
	return s.sets.Get(ctx, owner, id)
}

// ManualPairInput registers an external subtitle file by hand. Lang is the raw
// language tag (en / zh-Hans …), normalized through NormalizeLang; when empty
// the set's lang becomes "und".
type ManualPairInput struct {
	VideoID int64
	Path    string
	Format  string
	Lang    string
}

// ManualPair registers an external subtitle file as a candidate and creates a
// set for it right away (pending, imported by the reindex job). Subtitles the
// scan could not pair (a different name or episode number than the video) go
// through here, by the user's explicit choice.
//
// When a set already exists for the (video, language) pair the result is
// ErrConflict: there is one set per (video, language), and the set the user is
// currently using must never be replaced silently. The whole use case runs in
// one transaction — the candidate and the set are stored together or not at all,
// leaving no "candidate registered, set missing" half state.
func (s *SubtitleService) ManualPair(ctx domain.Context, owner domain.OwnerID, in ManualPairInput) (*library.SubtitleSet, error) {
	v, err := s.videos.Get(ctx, owner, in.VideoID)
	if err != nil {
		return nil, err
	}
	if v.Source != library.SourceLocal {
		return nil, domain.ErrInvalid
	}
	format := in.Format
	if format == "" {
		dot := lastDot(in.Path)
		ext := lower(in.Path[dot:])
		switch ext {
		case ".srt":
			format = "srt"
		case ".vtt":
			format = "vtt"
		case ".ass", ".ssa":
			format = "ass"
		default:
			return nil, domain.ErrUnsupported
		}
	}
	switch format {
	case "srt", "vtt", "ass", "ssa":
	default:
		return nil, domain.ErrInvalid
	}
	if in.Lang != "" && len(in.Lang) > 35 {
		return nil, domain.ErrInvalid
	}
	lang := library.NormalizeLang(in.Lang)
	setLang := library.NormalizeLangOrUndetermined(lang)
	now := isoNow(s.clock)
	c := &library.SubtitleCandidate{
		OwnerID:   owner,
		VideoID:   in.VideoID,
		Kind:      library.TrackKindExternal,
		Path:      library.MediaPath(in.Path).Normalize(),
		Format:    format,
		Lang:      lang,
		CreatedAt: now,
		UpdatedAt: now,
	}
	// An external subtitle is a file of its own: record size/mtime so a rescan
	// can tell whether the source changed.
	if st, err := os.Stat(string(c.Path)); err == nil {
		size, mtime := st.Size(), st.ModTime().UnixMilli()
		c.Size, c.MtimeMs = &size, &mtime
	}

	var out *library.SubtitleSet
	err = s.tx.WithTx(ctx, func(tctx domain.Context) error {
		existing, err := s.candidates.ListByVideo(tctx, owner, in.VideoID)
		if err != nil {
			return err
		}
		// The same file registered again reuses the existing candidate (identity
		// = kind + path), refreshing format, language and the file statistics
		// (the old values stay when the statistics cannot be read). The language
		// is the one the user gave explicitly and wins: a file whose language the
		// scan could not detect ends up with candidate and set agreeing.
		if e := findCandidate(existing, c); e != nil {
			size, mtime := c.Size, c.MtimeMs
			c = e
			c.Format = format
			if lang != "" {
				c.Lang = lang
			}
			if size != nil {
				c.Size, c.MtimeMs = size, mtime
			}
			c.UpdatedAt = now
		}
		if err := s.candidates.Save(tctx, c); err != nil {
			return err
		}
		sets, err := s.sets.ListByVideo(tctx, owner, in.VideoID)
		if err != nil {
			return err
		}
		for i := range sets {
			if sets[i].Lang == setLang {
				return domain.ErrConflict
			}
		}
		out = &library.SubtitleSet{
			OwnerID:           owner,
			VideoID:           in.VideoID,
			Lang:              setLang,
			SourceCandidateID: &c.ID,
			ImportState:       library.ImportPending,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		// A video without a default set takes this one as default (the same rule
		// the scan follows when it creates sets).
		if !hasDefaultSet(sets) {
			out.IsDefault = true
		}
		return s.sets.Save(tctx, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// findCandidate finds an existing candidate by identity (kind + path +
// stream_index) in the list; nil when there is none.
func findCandidate(list []library.SubtitleCandidate, c *library.SubtitleCandidate) *library.SubtitleCandidate {
	for i := range list {
		e := &list[i]
		if e.Kind == c.Kind && e.Path == c.Path && sameStreamIndex(e.StreamIndex, c.StreamIndex) {
			return e
		}
	}
	return nil
}

func sameStreamIndex(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func hasDefaultSet(sets []library.SubtitleSet) bool {
	for i := range sets {
		if sets[i].IsDefault {
			return true
		}
	}
	return false
}

// SetUpdateInput is the user's calibration of a subtitle set.
type SetUpdateInput struct {
	IsDefault *bool
	OffsetMs  *int
	Excluded  *bool
}

// Update applies the user's calibration (a per-user fact a rescan never
// overwrites).
//
// The use case runs in one transaction: making a set the default means "clear
// the other default sets of the video" plus "mark this one default", several
// UPDATEs over several rows, and any failure rolls the whole thing back —
// otherwise "two default sets" or "none at all" could be left behind. Which
// set yields is decided by the aggregate method MakeSoleDefault; this code only
// persists.
func (s *SubtitleService) Update(ctx domain.Context, owner domain.OwnerID, id int64, in SetUpdateInput) (*library.SubtitleSet, error) {
	var out *library.SubtitleSet
	err := s.tx.WithTx(ctx, func(tctx domain.Context) error {
		set, err := s.sets.Get(tctx, owner, id)
		if err != nil {
			return err
		}
		if in.IsDefault != nil {
			if *in.IsDefault {
				list, err := s.sets.ListByVideo(tctx, owner, set.VideoID)
				if err != nil {
					return err
				}
				demoted := set.MakeSoleDefault(list, isoNow(s.clock))
				for i := range demoted {
					if err := s.sets.Save(tctx, &demoted[i]); err != nil {
						return err
					}
				}
			} else {
				set.ClearDefault(isoNow(s.clock))
			}
		}
		if in.OffsetMs != nil {
			set.OffsetMs = *in.OffsetMs
		}
		if in.Excluded != nil {
			set.Excluded = *in.Excluded
		}
		set.UpdatedAt = isoNow(s.clock)
		if err := s.sets.Save(tctx, set); err != nil {
			return err
		}
		out, err = s.sets.Get(tctx, owner, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Delete removes a subtitle set; its cues go with it through the foreign key.
func (s *SubtitleService) Delete(ctx domain.Context, owner domain.OwnerID, id int64) error {
	return s.sets.Delete(ctx, owner, id)
}

// lastDot is the offset of the last '.' in s, or len(s) when there is none.
func lastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return len(s)
}
