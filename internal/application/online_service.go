// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/online"
)

// onlineReader is the repository capability the online-video list use case needs.
type onlineReader interface {
	List(ctx domain.Context, owner domain.OwnerID) ([]online.Video, error)
	FindByIdentity(ctx domain.Context, owner domain.OwnerID, platform, platformVideoID string, part int) (online.Video, bool, error)
	DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) error
}

// setLister lists the subtitle sets of a video.
type setLister interface {
	ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleSet, error)
}

// OnlineService is the list / delete use case for online videos; capture is
// CaptureService.
//
// When the list is filtered by playback page URL the URL is recognised here:
// an unrecognised URL yields found=false rather than an error — an empty list
// is all the extension needs to mark "not captured", and reporting
// "unrecognised" as a 422 would only make the extension's marking feature fail
// whenever the user is on some other page.
type OnlineService struct {
	videos   onlineReader
	sets     setLister
	adapters PlatformRegistry
}

// NewOnlineService builds the online-video list / delete use case. adapters may
// be nil: no URL is then ever recognised and the URL filter always yields an
// empty list.
func NewOnlineService(videos onlineReader, sets setLister, adapters PlatformRegistry) *OnlineService {
	return &OnlineService{videos: videos, sets: sets, adapters: adapters}
}

// OnlineVideo is one list entry: the online video itself plus all its subtitle
// sets.
type OnlineVideo struct {
	Video online.Video
	Sets  []library.SubtitleSet
}

// List lists the owner's online videos. A non-empty pageURL returns only the
// one it denotes (unrecognised or not captured → empty); every entry carries
// the video's subtitle sets.
func (s *OnlineService) List(ctx domain.Context, owner domain.OwnerID, pageURL string) ([]OnlineVideo, error) {
	var videos []online.Video
	if pageURL != "" {
		v, found, err := s.findByPageURL(ctx, owner, pageURL)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, nil
		}
		videos = []online.Video{v}
	} else {
		vs, err := s.videos.List(ctx, owner)
		if err != nil {
			return nil, err
		}
		videos = vs
	}
	out := make([]OnlineVideo, 0, len(videos))
	for _, v := range videos {
		sets, err := s.sets.ListByVideo(ctx, owner, v.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, OnlineVideo{Video: v, Sets: sets})
	}
	return out, nil
}

// findByPageURL resolves the video a playback page URL denotes. An
// unrecognised URL or a video never captured both yield found=false.
func (s *OnlineService) findByPageURL(ctx domain.Context, owner domain.OwnerID, pageURL string) (online.Video, bool, error) {
	if s.adapters == nil {
		return online.Video{}, false, nil
	}
	ref, platform, ok := s.adapters.Parse(pageURL)
	if !ok {
		return online.Video{}, false, nil
	}
	return s.videos.FindByIdentity(ctx, owner, platform, ref.PlatformVideoID, ref.Part)
}

// Delete deletes an online video (subtitle sets and cues go through the foreign
// key cascade). Idempotent: a missing id is still nil.
func (s *OnlineService) Delete(ctx domain.Context, owner domain.OwnerID, id int64) error {
	return s.videos.DeleteByID(ctx, owner, id)
}
