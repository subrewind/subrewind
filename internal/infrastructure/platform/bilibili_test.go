// SPDX-License-Identifier: AGPL-3.0-only

package platform

import (
	"testing"

	"github.com/subrewind/subrewind/internal/domain/online"
)

var (
	bv   = "BV1xx411c7mD"
	ytID = "dQw4w9WgXcQ"
)

// Parse recognises BV playback pages only. av numbers, series, courses,
// collections and malformed p are all false — no guessing (requirements §5.1);
// tracking parameters and fragments do not affect recognition.
func TestBilibili_Parse(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want online.Ref
		ok   bool
	}{
		{"canonical URL", "https://www.bilibili.com/video/BV1xx411c7mD/", online.Ref{PlatformVideoID: bv, Part: 1}, true},
		{"with p", "https://www.bilibili.com/video/BV1xx411c7mD/?p=2", online.Ref{PlatformVideoID: bv, Part: 2}, true},
		{"tracking params ignored", "https://www.bilibili.com/video/BV1xx411c7mD/?p=2&vd_source=xxx&spm_id_from=yyy", online.Ref{PlatformVideoID: bv, Part: 2}, true},
		{"no trailing slash", "https://www.bilibili.com/video/BV1GJ411x7h7?p=12", online.Ref{PlatformVideoID: "BV1GJ411x7h7", Part: 12}, true},
		{"http and bare domain", "http://bilibili.com/video/BV1xx411c7mD", online.Ref{PlatformVideoID: bv, Part: 1}, true},
		{"https bare domain", "https://bilibili.com/video/BV1xx411c7mD", online.Ref{PlatformVideoID: bv, Part: 1}, true},
		{"with port", "https://www.bilibili.com:443/video/BV1xx411c7mD", online.Ref{PlatformVideoID: bv, Part: 1}, true},
		{"fragment ignored", "https://www.bilibili.com/video/BV1xx411c7mD/?p=3#reply=456", online.Ref{PlatformVideoID: bv, Part: 3}, true},
		{"p not first", "https://www.bilibili.com/video/BV1xx411c7mD/?spm_id_from=yyy&p=4", online.Ref{PlatformVideoID: bv, Part: 4}, true},
		// DNS names are case-insensitive; only the host comparison lowercases, the
		// path (BV…) is still matched case-sensitively (see "lowercase bv prefix").
		{"uppercase host", "https://WWW.BILIBILI.COM/video/BV1xx411c7mD/", online.Ref{PlatformVideoID: bv, Part: 1}, true},
		{"mixed-case bare host", "https://BiliBili.Com/video/BV1xx411c7mD", online.Ref{PlatformVideoID: bv, Part: 1}, true},
		{"uppercase host with port and p", "https://WWW.BILIBILI.COM:443/video/BV1xx411c7mD/?p=2", online.Ref{PlatformVideoID: bv, Part: 2}, true},
		// not recognised
		{"empty string", "", online.Ref{}, false},
		{"non-http(s) scheme", "ftp://www.bilibili.com/video/BV1xx411c7mD/", online.Ref{}, false},
		{"protocol-relative URL", "//www.bilibili.com/video/BV1xx411c7mD/", online.Ref{}, false},
		{"malformed URL (non-numeric port)", "https://www.bilibili.com:xx/video/BV1xx411c7mD/", online.Ref{}, false},
		{"lookalike domain (prefix)", "https://www.bilibili.com.example.com/video/BV1xx411c7mD/", online.Ref{}, false},
		{"lookalike domain (suffix)", "https://evilbilibili.com/video/BV1xx411c7mD", online.Ref{}, false},
		{"uppercase lookalike stays rejected", "https://WWW.BILIBILI.COM.example.com/video/BV1xx411c7mD/", online.Ref{}, false},
		{"with userinfo", "https://user@www.bilibili.com/video/BV1xx411c7mD/", online.Ref{}, false},
		{"av number", "https://www.bilibili.com/video/av170001/", online.Ref{}, false},
		{"series (bangumi)", "https://www.bilibili.com/bangumi/play/ep408279", online.Ref{}, false},
		{"course (cheese)", "https://www.bilibili.com/cheese/play/ep123", online.Ref{}, false},
		{"collection (list)", "https://www.bilibili.com/list/ml123456", online.Ref{}, false},
		{"wrong BV length", "https://www.bilibili.com/video/BV1xx411c7m/", online.Ref{}, false},
		{"lowercase bv prefix", "https://www.bilibili.com/video/bv1xx411c7mD/", online.Ref{}, false},
		{"path segment after BV", "https://www.bilibili.com/video/BV1xx411c7mD/x", online.Ref{}, false},
		{"p=0", "https://www.bilibili.com/video/BV1xx411c7mD/?p=0", online.Ref{}, false},
		{"p non-numeric", "https://www.bilibili.com/video/BV1xx411c7mD/?p=abc", online.Ref{}, false},
		{"p negative", "https://www.bilibili.com/video/BV1xx411c7mD/?p=-1", online.Ref{}, false},
		{"p duplicated", "https://www.bilibili.com/video/BV1xx411c7mD/?p=2&p=3", online.Ref{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NewBilibili().Parse(tc.url)
			if ok != tc.ok {
				t.Fatalf("Parse(%q) ok = %v (ref %+v), want ok %v", tc.url, ok, got, tc.ok)
			}
			if got != tc.want {
				t.Fatalf("Parse(%q) = %+v, want %+v", tc.url, got, tc.want)
			}
		})
	}
}

// PlaybackURL carries the platform's own position parameters (p and t; fallback
// without the extension), the extension loop parameter (requirements §5.6) and
// the guard parameter subrewind_v (same format as the extension's videoKeyOf).
// The guard literals are mirrored by the guardMatches case in the extension's
// ab-loop-model.test.js — change one side, change the other.
// t is rounded down to whole seconds: rounding to nearest would cut off the
// start of a sentence.
func TestBilibili_PlaybackURL(t *testing.T) {
	cases := []struct {
		name           string
		ref            online.Ref
		startMs, endMs int
		want           string
	}{
		{"part + rounded down", online.Ref{PlatformVideoID: bv, Part: 2}, 1500, 4820,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=2&t=1&subrewind_ab=1500,4820&subrewind_v=bilibili%3ABV1xx411c7mD%3A2"},
		{"whole second does not round up", online.Ref{PlatformVideoID: bv, Part: 2}, 1999, 2000,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=2&t=1&subrewind_ab=1999,2000&subrewind_v=bilibili%3ABV1xx411c7mD%3A2"},
		{"zero Part means part 1", online.Ref{PlatformVideoID: bv}, 0, 1000,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=1&t=0&subrewind_ab=0,1000&subrewind_v=bilibili%3ABV1xx411c7mD%3A1"},
		{"hour-scale time", online.Ref{PlatformVideoID: bv, Part: 12}, 3_600_599, 3_661_500,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=12&t=3600&subrewind_ab=3600599,3661500&subrewind_v=bilibili%3ABV1xx411c7mD%3A12"},
		// A negative set offset pushes the first cues below zero; both t and
		// subrewind_ab are clamped (the VTT rendering clamps the same way). The
		// whole-second case must clamp before the division, or t would come out
		// as -1 while subrewind_ab reads 0,0.
		{"negative start clamps to 0", online.Ref{PlatformVideoID: bv, Part: 2}, -1500, 4820,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=2&t=0&subrewind_ab=0,4820&subrewind_v=bilibili%3ABV1xx411c7mD%3A2"},
		{"negative start within a second", online.Ref{PlatformVideoID: bv, Part: 2}, -500, 2000,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=2&t=0&subrewind_ab=0,2000&subrewind_v=bilibili%3ABV1xx411c7mD%3A2"},
		{"whole cue before zero clamps to 0,0", online.Ref{PlatformVideoID: bv}, -9000, -1500,
			"https://www.bilibili.com/video/BV1xx411c7mD?p=1&t=0&subrewind_ab=0,0&subrewind_v=bilibili%3ABV1xx411c7mD%3A1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewBilibili().PlaybackURL(tc.ref, tc.startMs, tc.endMs); got != tc.want {
				t.Fatalf("PlaybackURL = %q, want %q", got, tc.want)
			}
		})
	}
}

// NormalizeLang takes the primary subtag lowercased; Bilibili's ai- prefix means
// an AI-generated track and must be dropped and flagged as auto after
// normalisation.
func TestBilibili_NormalizeLang(t *testing.T) {
	cases := []struct {
		in       string
		wantLang string
		wantAuto bool
	}{
		{"zh-CN", "zh", false},
		{"zh-Hans", "zh", false},
		{"en-US", "en", false},
		{"ja-JP", "ja", false},
		{"ai-zh", "zh", true},
		{"AI-zh", "zh", true},
		{"pt", "pt", false},
		{"klingon-Qa", "klingon", false},
		{"  EN_us  ", "en", false}, // surrounding whitespace and '_' are both normalised away
		{"", "und", false},
		{"   ", "und", false},
	}
	for _, tc := range cases {
		lang, auto := NewBilibili().NormalizeLang(tc.in)
		if lang != tc.wantLang || auto != tc.wantAuto {
			t.Errorf("NormalizeLang(%q) = (%q, %v), want (%q, %v)", tc.in, lang, auto, tc.wantLang, tc.wantAuto)
		}
	}
}
