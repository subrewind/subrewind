// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"fmt"
	"strconv"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// ErrUnsupportedCapabilities means the client's declared capabilities cannot be
// met (422 unsupported_capabilities). The decision is made against what the
// chosen tier will actually deliver: the window streams are always fMP4 (judged
// as mp4), and a video stream that has to be re-encoded always becomes H.264,
// an audio stream AAC — a client that cannot play even the shape of its own
// tier has nothing this server can give it.
var ErrUnsupportedCapabilities = fmt.Errorf("%w: the declared capabilities cannot play any stream this server can produce", domain.ErrUnsupported)

// PlaybackService issues play tickets: it decides the tier from the client's
// capabilities, hands out the original file URL for the original tier, and
// opens (or reuses) an HLS window session and hands out its playlist URL for
// the other tiers.
type PlaybackService struct {
	videos   videoReadRepo
	sessions *StreamSessions
}

// NewPlaybackService builds the use case. sessions may be nil (tests, or a
// wiring without stream sessions): the original tier still works and the tiers
// that need a window session return an internal error — a play entry point
// without session management is a wiring mistake. The tier decision (original
// included) therefore never depends on ffmpeg: a wiring without ffmpeg can
// still hand the desktop client its original-file ticket.
func NewPlaybackService(videos videoReadRepo, sessions *StreamSessions) *PlaybackService {
	return &PlaybackService{videos: videos, sessions: sessions}
}

// PlaybackInput is one play request: the start position (original timeline,
// milliseconds, 0 = from the beginning) and the client's capabilities (may be
// left undeclared).
type PlaybackInput struct {
	StartMs int64
	Caps    library.Capabilities
}

// PlaybackTicket is a play ticket.
type PlaybackTicket struct {
	// Tier is the tier (original / remux / transcode); for logs and diagnosis
	// only, not shown to the user.
	Tier library.PlaybackTier
	// URL is the play address: the original file stream, or the HLS playlist.
	URL string
	// StartMs is the window origin (original timeline, milliseconds): for
	// original it is the requested value; for remux, the nearest keyframe before
	// the requested time; for transcode, the requested value. The client maps
	// window time back to original time with it.
	StartMs int64
	// SessionID is the window session id (empty for original).
	SessionID string
	// Created reports that a session was opened by this call (false = an
	// existing session was reused, or original has no session at all).
	Created bool
}

// Play decides the tier and issues the ticket.
//
// A negative startMs is treated as 0. Online videos and records without a path
// are ErrNotFound (there is no file to play).
func (s *PlaybackService) Play(ctx domain.Context, owner domain.OwnerID, videoID int64, in PlaybackInput) (*PlaybackTicket, error) {
	v, err := s.videos.Get(ctx, owner, videoID)
	if err != nil {
		return nil, err
	}
	if v.Source != library.SourceLocal || v.Path == "" {
		return nil, domain.ErrNotFound
	}
	if in.StartMs < 0 {
		in.StartMs = 0
	}
	plan := library.ChoosePlaybackPlan(v.Container, v.VideoCodec, v.AudioCodec, in.Caps)
	if plan.Tier == library.TierOriginal {
		return &PlaybackTicket{
			Tier: library.TierOriginal, URL: streamURL(videoID), StartMs: in.StartMs,
		}, nil
	}
	if !satisfiable(plan, in.Caps, v.VideoCodec, v.AudioCodec) {
		return nil, ErrUnsupportedCapabilities
	}
	if s.sessions == nil {
		return nil, fmt.Errorf("playback: stream sessions are not wired up")
	}
	sess, created, err := s.sessions.Open(ctx, owner, v, plan, in.StartMs)
	if err != nil {
		return nil, err
	}
	return &PlaybackTicket{
		Tier: plan.Tier, URL: playlistURL(videoID, sess.ID), StartMs: sess.OriginMs(),
		SessionID: sess.ID, Created: created,
	}, nil
}

// satisfiable reports whether the client can play what this tier will deliver.
// The window stream's container is always fMP4 segments (judged as mp4); the
// streams depend on the tier: remux copies both (which are the source codecs,
// already confirmed decodable by the tier decision); in transcode, a stream
// that gets re-encoded takes a fixed shape — video H.264, audio AAC — and the
// client must accept it; the copied stream was already confirmed. A video
// without an audio track is not judged on audio.
func satisfiable(plan library.PlaybackPlan, caps library.Capabilities, srcVideo, srcAudio string) bool {
	video, audio := srcVideo, srcAudio
	if plan.Tier == library.TierTranscode {
		if !plan.CopyVideo {
			video = "h264"
		}
		if !plan.CopyAudio && srcAudio != "" {
			audio = "aac"
		}
	}
	return caps.Satisfied("mp4", video, audio)
}

func streamURL(videoID int64) string {
	return "/api/v1/videos/" + strconv.FormatInt(videoID, 10) + "/stream"
}

func playlistURL(videoID int64, sessionID string) string {
	return "/api/v1/videos/" + strconv.FormatInt(videoID, 10) + "/play/" + sessionID + "/index.m3u8"
}
