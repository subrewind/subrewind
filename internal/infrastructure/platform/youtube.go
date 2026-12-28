// SPDX-License-Identifier: AGPL-3.0-only

package platform

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain/online"
)

// YouTube implements online.Adapter: it recognises /watch?v=<id> only.
type YouTube struct{}

var _ online.Adapter = (*YouTube)(nil)

// NewYouTube constructs a YouTube adapter.
func NewYouTube() *YouTube { return &YouTube{} }

// videoIDPattern is the shape of a YouTube video id: exactly 11 [0-9A-Za-z_-].
// Short links, Shorts and live streams also carry an id of this shape in their
// path, which is why the path has to be checked too (see Parse).
var videoIDPattern = regexp.MustCompile(`^[0-9A-Za-z_-]{11}$`)

// Platform returns the platform name, the value stored in online_videos.platform.
func (*YouTube) Platform() string { return "youtube" }

// Parse recognises /watch?v=<id>; other parameters do not matter. A missing,
// empty, malformed or duplicated v is not recognised.
// youtu.be short links, /shorts, /live, /embed and playlist pages are not the
// canonical form of a "playback page" and are out of scope here — the URL the
// extension reads on a playback page is always in /watch form.
func (*YouTube) Parse(pageURL string) (online.Ref, bool) {
	u, ok := parseHTTPURL(pageURL)
	if !ok || !hostUnder(u, "youtube.com") || u.Path != "/watch" {
		return online.Ref{}, false
	}
	vs := u.Query()["v"]
	if len(vs) != 1 || !videoIDPattern.MatchString(vs[0]) {
		return online.Ref{}, false
	}
	return online.Ref{PlatformVideoID: vs[0], Part: 1}, true
}

// PlaybackURL rebuilds https://www.youtube.com/watch?v=<id>&t=<seconds>&subrewind_ab=<startMs>,<endMs>&subrewind_v=<identity>.
// There is no p: YouTube is always part 1, Ref.Part is not used.
// t is rounded down to whole seconds: rounding to nearest would skip the first
// few hundred milliseconds of a sentence.
// Negative times are clamped to 0 before the division, the same as the VTT
// rendering (VTTService.Build) and Bilibili.PlaybackURL.
// subrewind_v is the guard parameter (same format as the extension's
// videoKeyOf: youtube:<id>); see Bilibili.PlaybackURL for its purpose.
func (*YouTube) PlaybackURL(ref online.Ref, startMs, endMs int) string {
	startMs, endMs = max(startMs, 0), max(endMs, 0)
	return "https://www.youtube.com/watch?v=" + ref.PlatformVideoID +
		"&t=" + strconv.Itoa(startMs/1000) +
		"&subrewind_ab=" + strconv.Itoa(startMs) + "," + strconv.Itoa(endMs) +
		"&subrewind_v=" + url.QueryEscape("youtube:"+ref.PlatformVideoID)
}

// NormalizeLang takes the primary subtag, lowercased. YouTube's auto-generated
// marker is not in the language string (it is the track's kind=asr), which the
// caller takes from the track metadata — hence this always reports false.
func (*YouTube) NormalizeLang(sourceLang string) (string, bool) {
	return normalizePrimarySubtag(strings.ToLower(strings.TrimSpace(sourceLang))), false
}
