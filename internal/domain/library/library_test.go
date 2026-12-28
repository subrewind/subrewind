// SPDX-License-Identifier: AGPL-3.0-only

package library

import "testing"

func int64p(v int64) *int64 { return &v }

// Sole default: MakeSoleDefault makes this set the default and hands back the
// other default sets that must yield.
func TestMakeSoleDefaultDemotesOtherDefaults(t *testing.T) {
	const now = "2026-12-14T00:00:00Z"
	target := &SubtitleSet{ID: 2, VideoID: 1}
	// Three sets of one video: A is the default, B is the target, C is not default.
	siblings := []SubtitleSet{
		{ID: 1, VideoID: 1, IsDefault: true, UpdatedAt: "old"},
		{ID: 2, VideoID: 1},
		{ID: 3, VideoID: 1, UpdatedAt: "old"},
	}
	// The target itself is among the siblings (the repository's ListByVideo
	// returns every set).

	demoted := target.MakeSoleDefault(siblings, now)
	if !target.IsDefault || target.UpdatedAt != now {
		t.Errorf("target must become default and be re-stamped: default=%v updated=%q", target.IsDefault, target.UpdatedAt)
	}
	if len(demoted) != 1 || demoted[0].ID != 1 {
		t.Fatalf("only A must yield, got %+v", demoted)
	}
	if demoted[0].IsDefault || demoted[0].UpdatedAt != now {
		t.Errorf("yielding set must lose the default and be re-stamped: default=%v updated=%q", demoted[0].IsDefault, demoted[0].UpdatedAt)
	}
	// The argument slice is not modified (copies come back; the caller decides
	// whether to persist them).
	if !siblings[0].IsDefault || siblings[0].UpdatedAt != "old" {
		t.Errorf("MakeSoleDefault must not modify the argument slice: default=%v updated=%q", siblings[0].IsDefault, siblings[0].UpdatedAt)
	}
	// The target is in siblings and must never be its own yielding set.
	for _, d := range demoted {
		if d.ID == target.ID {
			t.Error("target must not demote itself")
		}
	}
}

func TestMakeSoleDefaultNoOtherDefaults(t *testing.T) {
	target := &SubtitleSet{ID: 1}
	demoted := target.MakeSoleDefault([]SubtitleSet{{ID: 1}, {ID: 2}}, "now")
	if demoted != nil {
		t.Errorf("no other default set means no yielding sets, got %+v", demoted)
	}
	if !target.IsDefault {
		t.Error("target must still become default")
	}
}

func TestClearDefaultReportsWhetherChanged(t *testing.T) {
	s := &SubtitleSet{IsDefault: true, UpdatedAt: "old"}
	if !s.ClearDefault("now") || s.IsDefault || s.UpdatedAt != "now" {
		t.Errorf("default set: changed must be true and flag cleared: default=%v updated=%q", s.IsDefault, s.UpdatedAt)
	}
	s = &SubtitleSet{UpdatedAt: "old"}
	if s.ClearDefault("now") || s.UpdatedAt != "old" {
		t.Errorf("non-default set: changed must be false and timestamp untouched: updated=%q", s.UpdatedAt)
	}
}

func TestCompareFile(t *testing.T) {
	existing := &Video{Size: int64p(1000), MtimeMs: int64p(5000)}
	if got := CompareFile(existing, 1000, 5000, "", false); got != VerdictUnchanged {
		t.Errorf("same size+mtime = unchanged, got %s", got)
	}
	if got := CompareFile(existing, 1001, 5000, "", false); got != VerdictChanged {
		t.Errorf("size change = changed, got %s", got)
	}
	if got := CompareFile(existing, 1000, 5001, "", false); got != VerdictChanged {
		t.Errorf("mtime change = changed, got %s", got)
	}
	// Fingerprint switch on: a non-empty fingerprint takes part in the comparison.
	if got := CompareFile(existing, 1000, 5000, "abc", true); got != VerdictChanged {
		t.Errorf("fingerprint mismatch = changed, got %s", got)
	}
	withFP := &Video{Size: int64p(1000), MtimeMs: int64p(5000), Fingerprint: "abc"}
	if got := CompareFile(withFP, 1000, 5000, "abc", true); got != VerdictUnchanged {
		t.Errorf("fingerprint match = unchanged, got %s", got)
	}
	// Empty fingerprint = the caller did not read the file (size/mtime agree, so
	// it is trusted): unchanged, not changed. This is what keeps a rescan from
	// reading the whole NAS to verify content once the switch is on.
	if got := CompareFile(withFP, 1000, 5000, "", true); got != VerdictUnchanged {
		t.Errorf("empty fingerprint (not read) = unchanged, got %s", got)
	}
	// size/mtime agree but the record has no fingerprint yet (old data from
	// before the switch was turned on): also unchanged; the caller backfills the
	// fingerprint once and never reads it again.
	noFP := &Video{Size: int64p(1000), MtimeMs: int64p(5000)}
	if got := CompareFile(noFP, 1000, 5000, "", true); got != VerdictUnchanged {
		t.Errorf("no stored fingerprint = unchanged, got %s", got)
	}
	// Different size/mtime is changed regardless of the fingerprint (a
	// fingerprint must never hide a change).
	if got := CompareFile(withFP, 1001, 5000, "abc", true); got != VerdictChanged {
		t.Errorf("size change with matching fingerprint = changed, got %s", got)
	}
	// Nil fields (no record).
	if got := CompareFile(&Video{}, 1, 1, "", false); got != VerdictChanged {
		t.Errorf("nil size/mtime = changed, got %s", got)
	}
}

func TestCompareSubtitleFile(t *testing.T) {
	existing := &SubtitleCandidate{Size: int64p(2000), MtimeMs: int64p(9000)}
	if got := CompareSubtitleFile(existing, 2000, 9000); got != VerdictUnchanged {
		t.Errorf("same size+mtime = unchanged, got %s", got)
	}
	if got := CompareSubtitleFile(existing, 2001, 9000); got != VerdictChanged {
		t.Errorf("size change = changed, got %s", got)
	}
	if got := CompareSubtitleFile(existing, 2000, 9001); got != VerdictChanged {
		t.Errorf("mtime change = changed, got %s", got)
	}
	// Legacy data: NULL size → changed.
	if got := CompareSubtitleFile(&SubtitleCandidate{MtimeMs: int64p(9000)}, 2000, 9000); got != VerdictChanged {
		t.Errorf("nil size = changed, got %s", got)
	}
	// Legacy data: NULL mtime → changed.
	if got := CompareSubtitleFile(&SubtitleCandidate{Size: int64p(2000)}, 2000, 9000); got != VerdictChanged {
		t.Errorf("nil mtime = changed, got %s", got)
	}
	// Both NULL → changed.
	if got := CompareSubtitleFile(&SubtitleCandidate{}, 2000, 9000); got != VerdictChanged {
		t.Errorf("both nil = changed, got %s", got)
	}
}

// Language normalization must agree with migration v3's CASE expression: on the
// same legacy data, if SQL and Go produce different langs, one language splits
// into two subtitle sets. Every mapping must be covered.
func TestNormalizeLang(t *testing.T) {
	// All 15 entries of the migration SQL CASE (the key set of iso6392to1 must
	// be exactly these).
	cases := map[string]string{
		"eng": "en",
		"zho": "zh", "chi": "zh",
		"jpn": "ja",
		"kor": "ko",
		"fra": "fr", "fre": "fr",
		"deu": "de", "ger": "de",
		"spa": "es",
		"rus": "ru",
		"ita": "it",
		"por": "pt",
		"nld": "nl", "dut": "nl",
	}
	for in, want := range cases {
		if got := NormalizeLang(in); got != want {
			t.Errorf("NormalizeLang(%q) = %q, want %q", in, got, want)
		}
	}
	if len(iso6392to1) != len(cases) {
		t.Errorf("the mapping must match the migration SQL CASE item for item: got %d, want %d", len(iso6392to1), len(cases))
	}

	// Primary tag: everything before the first '-'; two-letter codes pass through.
	if got := NormalizeLang("zh-Hans"); got != "zh" {
		t.Errorf("zh-Hans = %q, want zh", got)
	}
	if got := NormalizeLang("pt-BR"); got != "pt" {
		t.Errorf("pt-BR = %q, want pt", got)
	}
	if got := NormalizeLang("en-US"); got != "en" {
		t.Errorf("en-US = %q, want en", got)
	}
	// A primary tag outside the mapping is returned as is.
	if got := NormalizeLang("klingon-X"); got != "klingon" {
		t.Errorf("klingon-X = %q, want klingon", got)
	}

	// Case and whitespace.
	for in, want := range map[string]string{
		"ENG":     "en",
		"  en  ":  "en",
		" ZHO ":   "zh",
		"ZH-Hans": "zh",
		"\tEng\n": "en",
	} {
		if got := NormalizeLang(in); got != want {
			t.Errorf("NormalizeLang(%q) = %q, want %q", in, got, want)
		}
	}

	// Blank → "" (a candidate's lang may be empty).
	for _, in := range []string{"", "   ", "\t\n"} {
		if got := NormalizeLang(in); got != "" {
			t.Errorf("NormalizeLang(%q) = %q, want empty", in, got)
		}
	}
}

func TestNormalizeLangOrUndetermined(t *testing.T) {
	// Blank → und (the set's lang is NOT NULL); non-blank agrees with NormalizeLang.
	for _, in := range []string{"", "   ", "\t\n"} {
		if got := NormalizeLangOrUndetermined(in); got != "und" {
			t.Errorf("NormalizeLangOrUndetermined(%q) = %q, want und", in, got)
		}
	}
	for in, want := range map[string]string{"eng": "en", "zh-Hans": "zh", " EN ": "en"} {
		if got := NormalizeLangOrUndetermined(in); got != want {
			t.Errorf("NormalizeLangOrUndetermined(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScoreCandidates(t *testing.T) {
	in := PairingInput{
		VideoFilename: "Arrow.S01E02.720p.mkv",
		Candidates: []Candidate{
			{Filename: "Arrow.S01E02.720p.en.srt", Lang: "en"},
			{Filename: "Arrow.S01E02.720p.zh.srt", Lang: "zh"},
			{Filename: "Arrow.S01E02.srt", Lang: ""},
			{Filename: "random-garbage.srt", Lang: "en"},
		},
		TargetLang: "en",
	}
	scores := ScoreCandidates(in)
	if len(scores) != 4 {
		t.Fatalf("expected 4 scores, got %d", len(scores))
	}
	// Same name + target language must rank highest.
	if scores[0].Score <= scores[2].Score {
		t.Errorf("same-name + target lang must outrank plain same-name: %d vs %d", scores[0].Score, scores[2].Score)
	}
	// Same-name Chinese vs same-name no language: Chinese adds priority.
	if scores[1].Score <= scores[2].Score {
		t.Errorf("zh lang adds priority: %d vs %d", scores[1].Score, scores[2].Score)
	}
	// Episode match > unrelated with no prefix match.
	if scores[2].Score <= scores[3].Score {
		t.Errorf("episode match must outrank unrelated: %d vs %d", scores[2].Score, scores[3].Score)
	}
}

func TestScoreCandidatesSameName(t *testing.T) {
	in := PairingInput{
		VideoFilename: "Movie.2020.mkv",
		Candidates: []Candidate{
			{Filename: "Movie.2020.srt"},
			{Filename: "Movie.2020.en.srt", Lang: "en"},
		},
		TargetLang: "en",
	}
	s := ScoreCandidates(in)
	// Both have the same base prefix (Movie.2020.en extends Movie.2020 →
	// prefix level); the en one has the language bonus → must score higher.
	if s[1].Score <= s[0].Score {
		t.Errorf("lang hint should add score: %d vs %d", s[1].Score, s[0].Score)
	}
}

func TestExtractEpisode(t *testing.T) {
	cases := map[string]string{
		"Arrow.S01E02.720p": "S1E2",
		"show.s02e10.x264":  "S2E10",
		"Movie.2020":        "",
		"s01e01":            "S1E1",
		"ShowE5":            "",
	}
	for in, want := range cases {
		if got := ExtractEpisode(in); got != want {
			t.Errorf("ExtractEpisode(%q) = %q, want %q", in, got, want)
		}
	}
}

// Playback tier decision: the full cross product of client capabilities ×
// video (container / video / audio). Expected values are written from the rules,
// not copied from the implementation:
//   - nothing declared (all three sets empty) → original, whatever the video is;
//   - declared and all three satisfied → original;
//   - codecs satisfied, only the container not → remux;
//   - video not satisfied → transcode (video re-encoded); video satisfied but
//     audio not → transcode (only audio re-encoded);
//   - an empty set is no restriction: with only video codecs declared, container
//     and audio take no part in the decision.
func TestChoosePlaybackPlan(t *testing.T) {
	containers := []string{"mp4", "mkv", "webm", ""}
	videoCodecs := []string{"h264", "hevc", "vp9", ""}
	audioCodecs := []string{"", "aac", "ac3"}

	// Typical declarations of three engines (from measurements: Chromium does
	// not accept HEVC; WebKit / Firefox do).
	chromium := Capabilities{
		Containers:  map[string]bool{"mp4": true, "webm": true, "mkv": true},
		VideoCodecs: map[string]bool{"h264": true, "vp9": true},
		AudioCodecs: map[string]bool{"aac": true},
	}
	safari := Capabilities{
		Containers:  map[string]bool{"mp4": true},
		VideoCodecs: map[string]bool{"h264": true, "hevc": true},
		AudioCodecs: map[string]bool{"aac": true},
	}
	var none Capabilities
	videoOnly := Capabilities{VideoCodecs: map[string]bool{"h264": true, "hevc": true}}

	n, nOriginal, nRemux, nTranscode := 0, 0, 0, 0
	for _, c := range containers {
		for _, v := range videoCodecs {
			for _, a := range audioCodecs {
				for _, tc := range []struct {
					name string
					caps Capabilities
				}{{"none", none}, {"chromium", chromium}, {"safari", safari}, {"videoOnly", videoOnly}} {
					n++
					got := ChoosePlaybackPlan(c, v, a, tc.caps)
					want := PlaybackPlan{Tier: TierOriginal}
					if tc.caps.Declared() {
						videoOK := len(tc.caps.VideoCodecs) == 0 || tc.caps.VideoCodecs[v]
						audioOK := a == "" || len(tc.caps.AudioCodecs) == 0 || tc.caps.AudioCodecs[a]
						containerOK := len(tc.caps.Containers) == 0 || tc.caps.Containers[c]
						switch {
						case videoOK && audioOK && containerOK:
							want = PlaybackPlan{Tier: TierOriginal}
						case videoOK && audioOK:
							want = PlaybackPlan{Tier: TierRemux, CopyVideo: true, CopyAudio: true}
						default:
							want = PlaybackPlan{Tier: TierTranscode, CopyVideo: videoOK, CopyAudio: audioOK}
						}
					}
					switch want.Tier {
					case TierOriginal:
						nOriginal++
					case TierRemux:
						nRemux++
					case TierTranscode:
						nTranscode++
					}
					if got != want {
						t.Errorf("%s (%s,%s,%s): got %+v, want %+v", tc.name, c, v, a, got, want)
					}
				}
			}
		}
	}
	// Any tier at zero means the coverage is fake.
	if nOriginal == 0 || nRemux == 0 || nTranscode == 0 {
		t.Fatalf("cases = %d (original %d, remux %d, transcode %d), want every tier covered", n, nOriginal, nRemux, nTranscode)
	}
}

// The library's real shape (mkv + 10-bit HEVC + AAC) against several real
// client declarations, pinned case by case.
func TestChoosePlaybackPlanExamples(t *testing.T) {
	cases := []struct {
		name      string
		c, v, a   string
		caps      Capabilities
		tier      PlaybackTier
		copyVideo bool
		copyAudio bool
	}{
		{"desktop declares nothing: always original", "mkv", "hevc", "aac", Capabilities{}, TierOriginal, false, false},
		{"Safari accepts HEVC but not mkv: remux", "mkv", "hevc", "aac",
			Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"h264": true, "hevc": true}, AudioCodecs: map[string]bool{"aac": true}},
			TierRemux, true, true},
		{"Chromium does not accept HEVC: transcode video", "mkv", "hevc", "aac",
			Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"h264": true}, AudioCodecs: map[string]bool{"aac": true}},
			TierTranscode, false, true},
		{"accepts mkv but not HEVC: transcode (container fine, codec not)", "mkv", "hevc", "aac",
			Capabilities{Containers: map[string]bool{"mkv": true}, VideoCodecs: map[string]bool{"h264": true}, AudioCodecs: map[string]bool{"aac": true}},
			TierTranscode, false, true},
		{"video decodes, AC-3 audio does not: transcode audio only", "mp4", "h264", "ac3",
			Capabilities{Containers: map[string]bool{"mp4": true}, VideoCodecs: map[string]bool{"h264": true}, AudioCodecs: map[string]bool{"aac": true}},
			TierTranscode, true, false},
		{"a codec name the server does not know never matches: transcode", "mp4", "flv1", "aac",
			Capabilities{VideoCodecs: map[string]bool{"h264": true, "vp9": true}},
			TierTranscode, false, true},
		{"a misspelled client name (H.264 with a dot) never matches: transcode", "mp4", "h264", "aac",
			Capabilities{VideoCodecs: map[string]bool{"H.264": true}},
			TierTranscode, false, true},
		{"probe failed (all empty) with only containers declared: container never matches → remux (video set empty = no restriction)", "", "", "",
			Capabilities{Containers: map[string]bool{"mp4": true}},
			TierRemux, true, true},
		{"probe failed (all empty) with video codecs declared: empty string never matches → transcode", "", "", "",
			Capabilities{VideoCodecs: map[string]bool{"h264": true}},
			TierTranscode, false, true},
		{"only video codecs declared: container and audio take no part", "mkv", "h264", "ac3", Capabilities{VideoCodecs: map[string]bool{"h264": true}}, TierOriginal, false, false},
	}
	for _, tc := range cases {
		got := ChoosePlaybackPlan(tc.c, tc.v, tc.a, tc.caps)
		if got.Tier != tc.tier || got.CopyVideo != tc.copyVideo || got.CopyAudio != tc.copyAudio {
			t.Errorf("%s: ChoosePlaybackPlan(%q,%q,%q) = %+v, want tier %s video=%v audio=%v",
				tc.name, tc.c, tc.v, tc.a, got, tc.tier, tc.copyVideo, tc.copyAudio)
		}
	}
}

// Capability set edges: an empty set is no restriction, no audio track escapes
// the audio set, and undeclared and "declared but empty" are the same thing.
func TestCapabilitiesSatisfied(t *testing.T) {
	if (Capabilities{}).Declared() {
		t.Error("zero capabilities must count as undeclared")
	}
	if (Capabilities{Containers: map[string]bool{}}).Declared() {
		t.Error("an explicitly empty set still counts as undeclared (nothing is declared)")
	}
	videoOnly := Capabilities{VideoCodecs: map[string]bool{"hevc": true}}
	if !videoOnly.Declared() {
		t.Fatal("a non-empty set is a declaration")
	}
	if !videoOnly.Satisfied("anything", "hevc", "whatever") {
		t.Errorf("undeclared groups must not restrict: %v", videoOnly)
	}
	if videoOnly.Satisfied("anything", "h264", "whatever") {
		t.Error("declared group must restrict by exact name")
	}
	// A video without audio (empty AudioCodec) is not restricted by the audio set.
	audioOnly := Capabilities{AudioCodecs: map[string]bool{"aac": true}}
	if !audioOnly.Satisfied("", "", "") {
		t.Error("a video without audio must satisfy an audio-only declaration")
	}
	if audioOnly.Satisfied("", "", "ac3") {
		t.Error("an audio codec outside the declared set must not satisfy")
	}
}
