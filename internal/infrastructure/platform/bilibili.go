// SPDX-License-Identifier: AGPL-3.0-only

// Package platform holds the platform adapter implementations and the registry.
// Every adapter only does string processing: recognises the playback page URLs
// of its platform, rebuilds them with a time position, and normalises language
// tags. No platform is ever accessed — subtitles are read by the extension in
// the user's browser; the server does not scrape.
package platform

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain/online"
)

// Bilibili implements online.Adapter: it recognises BV-number playback pages
// /video/<BV> only.
type Bilibili struct{}

var _ online.Adapter = (*Bilibili)(nil)

// NewBilibili constructs a Bilibili adapter.
func NewBilibili() *Bilibili { return &Bilibili{} }

// bvPattern is the shape of a BV number: BV followed by 10 [0-9A-Za-z]. The av
// number is deliberately not included — not recognising is better than
// guessing, a wrong guess would attach subtitles to a different video.
var bvPattern = regexp.MustCompile(`^BV[0-9A-Za-z]{10}$`)

// Platform returns the platform name, the value stored in online_videos.platform.
func (*Bilibili) Platform() string { return "bilibili" }

// Parse recognises a BV playback page and extracts p (default 1). Tracking
// parameters and fragments do not affect recognition.
// p must be a positive integer and appear exactly once: when it is duplicated
// or malformed there is no telling which part the user is watching, so the
// URL is not recognised.
func (*Bilibili) Parse(pageURL string) (online.Ref, bool) {
	u, ok := parseHTTPURL(pageURL)
	if !ok || !hostUnder(u, "bilibili.com") {
		return online.Ref{}, false
	}
	// Playback page URLs commonly carry a trailing slash (/video/BV…/); strip
	// it before matching the shape.
	id, ok := strings.CutPrefix(strings.TrimSuffix(u.Path, "/"), "/video/")
	if !ok || !bvPattern.MatchString(id) {
		return online.Ref{}, false
	}
	part := 1
	if ps := u.Query()["p"]; len(ps) > 0 {
		if len(ps) != 1 {
			return online.Ref{}, false
		}
		n, err := strconv.Atoi(ps[0])
		if err != nil || n < 1 {
			return online.Ref{}, false
		}
		part = n
	}
	return online.Ref{PlatformVideoID: id, Part: part}, true
}

// PlaybackURL rebuilds https://www.bilibili.com/video/<BV>?p=<part>&t=<seconds>&subrewind_ab=<startMs>,<endMs>&subrewind_v=<identity>.
// A multi-part video must carry p, otherwise it jumps to part 1
// (requirements §5.6); a zero Ref.Part means part 1.
// t is rounded down to whole seconds: rounding to nearest would skip the first
// few hundred milliseconds of a sentence.
// Negative times are clamped to 0 before the division, the same as the VTT
// rendering (VTTService.Build): a set's offset is unbounded and may push the
// first cues below zero, but no player has a negative position — and clamping
// after the division would leave a negative t=-1 while hiding it from
// startMs/1000.
// subrewind_v is the guard parameter (same format as the extension's
// videoKeyOf: bilibili:<BV>:<part>): the platform is an SPA, and when it
// switches videos in place the router carries subrewind_ab to the new URL. The
// extension uses the guard to decide whether "the subrewind parameters in the
// URL still belong to the current video"; when they do not match it does nothing.
func (*Bilibili) PlaybackURL(ref online.Ref, startMs, endMs int) string {
	part := max(ref.Part, 1)
	startMs, endMs = max(startMs, 0), max(endMs, 0)
	return "https://www.bilibili.com/video/" + ref.PlatformVideoID +
		"?p=" + strconv.Itoa(part) +
		"&t=" + strconv.Itoa(startMs/1000) +
		"&subrewind_ab=" + strconv.Itoa(startMs) + "," + strconv.Itoa(endMs) +
		"&subrewind_v=" + url.QueryEscape("bilibili:"+ref.PlatformVideoID+":"+strconv.Itoa(part))
}

// NormalizeLang takes the primary subtag, lowercased. Bilibili's AI subtitle
// tag carries an ai- prefix (e.g. ai-zh); the prefix is not part of the
// language, so it is dropped and "auto-generated" is reported, for display and
// dedup priority.
func (*Bilibili) NormalizeLang(sourceLang string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(sourceLang))
	if rest, ok := strings.CutPrefix(s, "ai-"); ok {
		return normalizePrimarySubtag(rest), true
	}
	return normalizePrimarySubtag(s), false
}

// normalizePrimarySubtag returns everything before the first '-' or '_'; empty
// input returns "und" (BCP-47 "undetermined").
// The input must already be lowercased (both callers do). library.NormalizeLang
// is deliberately not reused: its ISO 639-2 three-letter mapping belongs to
// source detection of local subtitles, whereas platform language tags are all
// BCP-47 shaped and need none of it.
func normalizePrimarySubtag(s string) string {
	if i := strings.IndexAny(s, "-_"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "und"
	}
	return s
}
