// SPDX-License-Identifier: AGPL-3.0-only

package online

import (
	"strings"
	"unicode/utf8"

	"github.com/subrewind/subrewind/internal/domain"
)

// Video is an online video: one playback page on a platform (platform video id
// + part), into which the extension captures subtitles.
// A local video is per file (library.Video); an online video is per playback
// page — every part has its own timeline and subtitles, so the part is part of
// the identity rather than an attribute.
//
// It is stored as two rows: videos (source='online', so that subtitle sets /
// cues / search need not tell local from online) + online_videos (platform
// identity, page URL, title). The aggregate treats the two rows as one whole;
// VideoRepository is responsible for splitting and joining them.
type Video struct {
	ID      int64
	OwnerID domain.OwnerID
	// The identity quadruple (OwnerID, Platform, PlatformVideoID, Part) is
	// immutable after creation: the aggregate offers no way to change it.
	// "Another video" is another aggregate — create anew and delete the old one.
	Platform        string
	PlatformVideoID string
	Part            int
	// PageURL is the URL in the browser's address bar at capture time, for
	// display and provenance only. The URL handed to the player after a search
	// hit is not built from it — the captured URL usually carries platform
	// tracking parameters, so Adapter.PlaybackURL rebuilds it from the identity
	// (design §1, decision 5).
	PageURL string
	// Title is the video title on the platform; videos.filename holds the same
	// value for online videos (shown in search results).
	Title     string
	CreatedAt string
	UpdatedAt string
}

// MaxTitleRunes is the title length limit, counted in characters (not bytes):
// the rule has to be tellable to a user, and nobody can convert "1500 bytes"
// into how many CJK characters that is. Same measure as ValidateUsername.
const MaxTitleRunes = 500

// NewVideo validates the invariants and constructs an online video that is not
// persisted yet (ID 0, filled in by Save).
// String fields are stored trimmed; an empty result after trimming, part < 1
// or a title longer than MaxTitleRunes characters → domain.ErrInvalid.
//
// CreatedAt / UpdatedAt are left empty: the repository stamps them on Save
// (same convention as identity.User, unlike library.Video where the caller
// supplies the timestamps) — the capture use case need not hold a clock, and
// the interface layer need not import one either.
func NewVideo(owner domain.OwnerID, platform, platformVideoID string, part int, pageURL, title string) (Video, error) {
	v := Video{
		OwnerID:         owner,
		Platform:        strings.TrimSpace(platform),
		PlatformVideoID: strings.TrimSpace(platformVideoID),
		Part:            part,
		PageURL:         strings.TrimSpace(pageURL),
		Title:           strings.TrimSpace(title),
	}
	if err := v.validate(); err != nil {
		return Video{}, err
	}
	return v, nil
}

// validate checks every invariant. The title can still change after NewVideo
// (via Rename), so the check is a method of its own and Rename reuses the same
// title rule.
func (v *Video) validate() error {
	if v.Platform == "" || v.PlatformVideoID == "" || v.PageURL == "" {
		return domain.ErrInvalid
	}
	if v.Part < 1 {
		return domain.ErrInvalid
	}
	return validateTitle(v.Title)
}

// validateTitle is the only title rule: non-empty after trimming and at most
// MaxTitleRunes characters.
func validateTitle(title string) error {
	if title == "" || utf8.RuneCountInString(title) > MaxTitleRunes {
		return domain.ErrInvalid
	}
	return nil
}

// Rename changes the title (the platform title changed, or a repeated capture
// brought a new one). The title is stored trimmed; an invalid one returns
// domain.ErrInvalid and leaves the value untouched. In memory only: the caller
// persists it with Save.
// This is the aggregate's only write method — the identity is immutable and no
// field other than the title is user-editable.
func (v *Video) Rename(title string) error {
	title = strings.TrimSpace(title)
	if err := validateTitle(title); err != nil {
		return err
	}
	v.Title = title
	return nil
}

// VideoRepository is the repository interface for online videos.
//
// One online video = one videos row + one online_videos row, so Save writes
// both tables: **the two writes must land in the same transaction, owned by
// the caller** (through domain.TxManager.WithTx — pass the ctx it gives you
// down unchanged). The repository never opens a transaction itself — the
// transaction boundary is application-layer knowledge (only it knows which
// steps of the capture use case live or die together).
type VideoRepository interface {
	// FindByIdentity looks up by the identity quadruple; absent → (zero, false, nil).
	FindByIdentity(ctx domain.Context, owner domain.OwnerID, platform, platformVideoID string, part int) (Video, bool, error)
	// GetByID returns the video by ID; absent or owned by somebody else → domain.ErrNotFound.
	GetByID(ctx domain.Context, owner domain.OwnerID, id int64) (Video, error)
	// List returns every online video of the owner in ascending id order.
	List(ctx domain.Context, owner domain.OwnerID) ([]Video, error)
	// Save is the only write entry point: ID == 0 inserts both tables and fills
	// in the ID; ID != 0 updates the title only (videos.filename and
	// online_videos.title) — the identity is immutable and the repository offers
	// no path to change it.
	// An insert that hits the online_videos unique index (duplicate identity)
	// → domain.ErrConflict.
	Save(ctx domain.Context, v *Video) error
	// DeleteByID deletes the videos row; online_videos / subtitle_sets / cues
	// go with it through the foreign-key cascades (this relies on
	// PRAGMA foreign_keys=1 on the connection, guaranteed by sqlite.Open).
	// Absent or owned by somebody else returns nil.
	DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) error
}
