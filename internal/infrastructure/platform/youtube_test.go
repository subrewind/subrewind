// SPDX-License-Identifier: AGPL-3.0-only

package platform

import (
	"testing"

	"github.com/subrewind/subrewind/internal/domain/online"
)

// Parse recognises /watch?v=<id> only. Short links, Shorts, live streams and
// playlist pages are all false — no guessing (requirements §5.1).
func TestYouTube_Parse(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want online.Ref
		ok   bool
	}{
		{"canonical URL", "https://www.youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"other params ignored", "https://www.youtube.com/watch?list=PLrAXtm&t=42s&v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"mobile subdomain", "https://m.youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"music subdomain", "https://music.youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"http and bare domain", "http://youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"https bare domain", "https://youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"with port", "https://www.youtube.com:443/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"fragment ignored", "https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=30s#top", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		// DNS names are case-insensitive; only the host comparison lowercases, the
		// video id is still matched case-sensitively.
		{"uppercase host", "https://WWW.YOUTUBE.COM/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		{"mixed-case subdomain", "https://M.YouTube.com/watch?v=dQw4w9WgXcQ", online.Ref{PlatformVideoID: ytID, Part: 1}, true},
		// not recognised
		{"empty string", "", online.Ref{}, false},
		{"non-http(s) scheme", "ftp://www.youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"protocol-relative URL", "//www.youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"malformed URL", "https://www.youtube.com:xx/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"lookalike domain (prefix)", "https://www.youtube.com.evil.com/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"lookalike domain (suffix)", "https://notyoutube.com/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"uppercase lookalike stays rejected", "https://WWW.YOUTUBE.COM.evil.com/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"with userinfo", "https://user@www.youtube.com/watch?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"short link", "https://youtu.be/dQw4w9WgXcQ", online.Ref{}, false},
		{"short link with param", "https://youtu.be/dQw4w9WgXcQ?t=42", online.Ref{}, false},
		{"Shorts", "https://www.youtube.com/shorts/dQw4w9WgXcQ", online.Ref{}, false},
		{"live", "https://www.youtube.com/live/abc", online.Ref{}, false},
		{"playlist page", "https://www.youtube.com/playlist?list=PLrAXtm", online.Ref{}, false},
		{"no v param", "https://www.youtube.com/watch?list=PLrAXtm", online.Ref{}, false},
		{"empty v", "https://www.youtube.com/watch?v=", online.Ref{}, false},
		{"wrong v length", "https://www.youtube.com/watch?v=short", online.Ref{}, false},
		{"v with illegal char", "https://www.youtube.com/watch?v=dQw4w9WgXc@", online.Ref{}, false},
		{"v duplicated", "https://www.youtube.com/watch?v=dQw4w9WgXcQ&v=aaaaaaaaaaa", online.Ref{}, false},
		{"embed page", "https://www.youtube.com/embed/dQw4w9WgXcQ", online.Ref{}, false},
		{"Shorts path with v param", "https://www.youtube.com/shorts/abc?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"non-watch path with v param", "https://www.youtube.com/results?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"watch with trailing slash", "https://www.youtube.com/watch/?v=dQw4w9WgXcQ", online.Ref{}, false},
		{"v in the path", "https://www.youtube.com/watch/v=dQw4w9WgXcQ", online.Ref{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NewYouTube().Parse(tc.url)
			if ok != tc.ok {
				t.Fatalf("Parse(%q) ok = %v (ref %+v), want ok %v", tc.url, ok, got, tc.ok)
			}
			if got != tc.want {
				t.Fatalf("Parse(%q) = %+v, want %+v", tc.url, got, tc.want)
			}
		})
	}
}

// PlaybackURL carries the platform's own position parameter (t; fallback
// without the extension) and the extension loop parameter (requirements §5.6).
// Part never appears: YouTube is always part 1, there are no parts.
func TestYouTube_PlaybackURL(t *testing.T) {
	cases := []struct {
		name           string
		ref            online.Ref
		startMs, endMs int
		want           string
	}{
		{"rounded down", online.Ref{PlatformVideoID: ytID}, 1500, 4820,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=1&subrewind_ab=1500,4820&subrewind_v=youtube%3AdQw4w9WgXcQ"},
		{"whole second does not round up", online.Ref{PlatformVideoID: ytID}, 1999, 2000,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=1&subrewind_ab=1999,2000&subrewind_v=youtube%3AdQw4w9WgXcQ"},
		{"Part other than 1 is ignored", online.Ref{PlatformVideoID: ytID, Part: 3}, 0, 1000,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=0&subrewind_ab=0,1000&subrewind_v=youtube%3AdQw4w9WgXcQ"},
		{"zero start", online.Ref{PlatformVideoID: ytID}, 0, 0,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=0&subrewind_ab=0,0&subrewind_v=youtube%3AdQw4w9WgXcQ"},
		// A negative set offset pushes the first cues below zero; both t and
		// subrewind_ab are clamped (the VTT rendering clamps the same way). The
		// whole-second case must clamp before the division, or t would come out
		// as -1 while subrewind_ab reads 0,0.
		{"negative start clamps to 0", online.Ref{PlatformVideoID: ytID}, -1500, 4820,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=0&subrewind_ab=0,4820&subrewind_v=youtube%3AdQw4w9WgXcQ"},
		{"negative start within a second", online.Ref{PlatformVideoID: ytID}, -500, 2000,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=0&subrewind_ab=0,2000&subrewind_v=youtube%3AdQw4w9WgXcQ"},
		{"whole cue before zero clamps to 0,0", online.Ref{PlatformVideoID: ytID}, -9000, -1500,
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=0&subrewind_ab=0,0&subrewind_v=youtube%3AdQw4w9WgXcQ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewYouTube().PlaybackURL(tc.ref, tc.startMs, tc.endMs); got != tc.want {
				t.Fatalf("PlaybackURL = %q, want %q", got, tc.want)
			}
		})
	}
}

// NormalizeLang takes the primary subtag lowercased. YouTube's auto-generated
// marker is not in the language string (it is kind=asr), so this function
// always returns false; the second value is left to the caller to take from
// the track metadata.
func TestYouTube_NormalizeLang(t *testing.T) {
	cases := []struct {
		in       string
		wantLang string
	}{
		{"en-US", "en"},
		{"zh-Hans", "zh"},
		{"pt-BR", "pt"},
		{"EN_us", "en"},
		{"  en-US  ", "en"},
		{"klingon-Qa", "klingon"},
		{"ar", "ar"},    // starts with a: guards against the "ai- prefix" rule leaking into YouTube
		{"ai-zh", "ai"}, // YouTube has no ai- convention; treated as a plain primary subtag
		{"asr-en", "asr"},
		{"", "und"},
		{"   ", "und"},
	}
	for _, tc := range cases {
		lang, auto := NewYouTube().NormalizeLang(tc.in)
		if lang != tc.wantLang || auto {
			t.Errorf("NormalizeLang(%q) = (%q, %v), want (%q, false)", tc.in, lang, auto, tc.wantLang)
		}
	}
}
