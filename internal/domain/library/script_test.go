// SPDX-License-Identifier: AGPL-3.0-only

package library

import (
	"math"
	"testing"
)

// Script detection: dominant script + share; digits, punctuation and symbols do
// not count; no classifiable letters → Unknown, 0.
func TestDetectScript(t *testing.T) {
	cases := []struct {
		text      string
		want      Script
		wantShare float64
	}{
		{"The name of the island they found me on", ScriptLatin, 1},
		{"他们找到我的那座岛", ScriptHan, 1},
		{"I've been stranded here for 5 years.", ScriptLatin, 1}, // digits and ' do not count
		{"汉语意为试炼地狱", ScriptHan, 1},
		{"123 ♪ ■ - …（）。", ScriptUnknown, 0}, // no classifiable letters
		{"", ScriptUnknown, 0},
		{"   \n  ", ScriptUnknown, 0},
		{"こんにちは世界", ScriptHiragana, 5.0 / 7.0}, // 5 kana + 2 kanji
		{"カタカナ", ScriptKatakana, 1},
		{"한국어", ScriptHangul, 1},
		{"Привет", ScriptCyrillic, 1},
		{"مرحبا", ScriptArabic, 1},
		// Mixed: dominant script = the most letters; share = dominant / classified.
		{"中文English", ScriptLatin, 7.0 / 9.0},
		{"中文汉语汉字中文English", ScriptHan, 8.0 / 15.0},
		// Full-width punctuation (，。！？) is in no script table.
		{"你好，世界！", ScriptHan, 1},
	}
	for _, tc := range cases {
		got, share := DetectScript(tc.text)
		if got != tc.want {
			t.Errorf("DetectScript(%q) = %q, want %q", tc.text, got, tc.want)
		}
		if math.Abs(share-tc.wantShare) > 1e-9 {
			t.Errorf("DetectScript(%q) share = %v, want %v", tc.text, share, tc.wantShare)
		}
	}
}

// Japanese: kana share > 5% → ja; pure-Han Japanese (no kana) comes out zh —
// languages sharing a script are not told apart, a known trade-off. The
// threshold is relative to the total classified letters, and DetectLangOf's
// contract is text concatenated from several cues: one stray "の" in a whole
// track is far below 5%, but on a single short line it would be amplified —
// callers must not detect a language from one cue.
func TestDetectLangOf(t *testing.T) {
	zhWithStrayKana := "神秘の旅\n他们找到我的那座岛\n我在此困居了五年\n为了生存我不断突破自己\n每个寒冷黑夜我都期盼着有人前来相救\n活下去且有朝一日重返家园"
	cases := map[string]string{
		"The name of the island they found me on\nI've been stranded here for 5 years.": "en",
		"他们找到我的那座岛\n名为炼狱\n我在此困居了五年":                                                     "zh",
		"":        "",
		"- … ♪ ■": "",
		"彼の名はオリバーです\n私はここに五年いる": "ja", // hiragana + katakana + kanji
		"東京都庁舎":            "zh", // pure-kanji Japanese: undetectable, dominant script gives zh
		zhWithStrayKana:    "zh", // one "の" in a whole track: about 1/55, far below the threshold
		"한국어 드라마":          "ko",
		"Привет, как дела": "ru",
	}
	for in, want := range cases {
		if got := DetectLangOf(in); got != want {
			t.Errorf("DetectLangOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScriptLangLangScript(t *testing.T) {
	// ScriptLang: script → language.
	for s, want := range map[Script]string{
		ScriptLatin: "en", ScriptHan: "zh", ScriptHiragana: "ja", ScriptKatakana: "ja",
		ScriptHangul: "ko", ScriptCyrillic: "ru", ScriptArabic: "ar", ScriptUnknown: "",
	} {
		if got := ScriptLang(s); got != want {
			t.Errorf("ScriptLang(%q) = %q, want %q", s, got, want)
		}
	}
	// LangScript: language → extraction target script; ja gives ScriptJapanese
	// (a contains-kana decision, not a single script); case and region subtags go
	// through NormalizeLang (only '-' separated, as in NormalizeLang).
	for lang, want := range map[string]Script{
		"en": ScriptLatin, "zh": ScriptHan, "ja": ScriptJapanese, "ko": ScriptHangul,
		"ru": ScriptCyrillic, "ar": ScriptArabic, " EN ": ScriptLatin, "zh-Hans": ScriptHan,
		"": ScriptUnknown, "klingon": ScriptUnknown,
	} {
		if got := LangScript(lang); got != want {
			t.Errorf("LangScript(%q) = %q, want %q", lang, got, want)
		}
	}
}

// Per-line split: each line goes to its script, original order kept; undecidable
// lines follow the previous line; a leading undecidable line follows the next;
// all undecidable → Unknown.
func TestSplitCueText(t *testing.T) {
	// Typical bilingual: Chinese over English.
	got := SplitCueText("他们找到我的那座岛\nThe name of the island they found me on")
	if got[ScriptHan] != "他们找到我的那座岛" || got[ScriptLatin] != "The name of the island they found me on" {
		t.Errorf("bilingual split = %v", got)
	}
	if len(got) != 2 {
		t.Errorf("exactly two scripts expected, got %v", got)
	}
	// Split dialogue: two Chinese lines + English lines.
	got = SplitCueText("要是我早知道\n你是如何度过自己的夜晚\nIf I only knew\nhow you were spending your nights.")
	if got[ScriptHan] != "要是我早知道\n你是如何度过自己的夜晚" {
		t.Errorf("han lines must keep order, got %q", got[ScriptHan])
	}
	if got[ScriptLatin] != "If I only knew\nhow you were spending your nights." {
		t.Errorf("latin lines must keep order, got %q", got[ScriptLatin])
	}
	// Undecidable lines follow the previous line: "-" and "…" join the previous script.
	got = SplitCueText("Hello\n- …\n你好")
	if got[ScriptLatin] != "Hello\n- …" {
		t.Errorf("punctuation-only line must follow previous line, got %q", got[ScriptLatin])
	}
	// Leading undecidable line → follows the next line.
	got = SplitCueText("♪\nHello world")
	if got[ScriptLatin] != "♪\nHello world" {
		t.Errorf("leading unknown line must follow next line, got %q", got[ScriptLatin])
	}
	// All undecidable → Unknown.
	got = SplitCueText("■\n♪\n-")
	if got[ScriptUnknown] != "■\n♪\n-" || len(got) != 1 {
		t.Errorf("all-unknown cue must be Unknown as a whole, got %v", got)
	}
}

// Target-script extraction: only that script's lines; undecidable lines following
// the previous line go with it; no line of the script → empty.
func TestExtractScriptLines(t *testing.T) {
	const bi = "要是我早知道\n你是如何度过自己的夜晚\nIf I only knew\nhow you were spending your nights."
	if got := ExtractScriptLines(bi, ScriptLatin); got != "If I only knew\nhow you were spending your nights." {
		t.Errorf("latin extract = %q", got)
	}
	if got := ExtractScriptLines(bi, ScriptHan); got != "要是我早知道\n你是如何度过自己的夜晚" {
		t.Errorf("han extract = %q", got)
	}
	if got := ExtractScriptLines(bi, ScriptHangul); got != "" {
		t.Errorf("absent script must give empty, got %q", got)
	}
	if got := ExtractScriptLines(bi, ScriptUnknown); got != "" {
		t.Errorf("ScriptUnknown extract must give empty, got %q", got)
	}
	// An undecidable line follows the previous line's script: "…" after an
	// English line goes to the English set.
	if got := ExtractScriptLines("I was wrong.\n…\n我错了", ScriptLatin); got != "I was wrong.\n…" {
		t.Errorf("trailing punctuation line must follow latin, got %q", got)
	}
}

// Japanese extraction: lines with kana are Japanese; kana-less Han lines
// adjacent to a Japanese line are merged in. Covers a Japanese cue alternating
// Han and kana lines, and a pure-Chinese line not adjacent to any kana line
// staying out.
func TestExtractScriptLinesJapanese(t *testing.T) {
	// Alternating: pure-Han ⏎ kana ⏎ pure-Han ⏎ kana — all four are Japanese.
	const jp = "東京都\nに行った\n明日東京\nまた来る"
	if got := ExtractScriptLines(jp, ScriptJapanese); got != jp {
		t.Errorf("alternating kanji/kana lines must all be Japanese, got %q", got)
	}
	// A pure-Han line sandwiched between kana lines is also merged in (chained:
	// the previous line is already Japanese).
	if got := ExtractScriptLines("私は\n東京大学\n行った", ScriptJapanese); got != "私は\n東京大学\n行った" {
		t.Errorf("kanji-only line between kana lines must be kept, got %q", got)
	}
	// Known trade-off: a Chinese line adjacent to a Japanese line (Japanese
	// first in a Japanese/Chinese bilingual cue) is merged into the Japanese set.
	if got := ExtractScriptLines("こんにちは\n你好世界", ScriptJapanese); got != "こんにちは\n你好世界" {
		t.Errorf("han line adjacent to jp line is merged (known trade-off), got %q", got)
	}
	// A pure-Han line not adjacent to any kana line stays out: separated by a Latin line.
	if got := ExtractScriptLines("你好\nHello\nこんにちは", ScriptJapanese); got != "こんにちは" {
		t.Errorf("han line separated from jp by latin must not merge, got %q", got)
	}
	// No kana → empty (pure Han is not Japanese; that goes to zh).
	if got := ExtractScriptLines("東京都庁舎", ScriptJapanese); got != "" {
		t.Errorf("kanji-only cue must not be Japanese, got %q", got)
	}
}

// Format quality: srt/vtt tie for best, ass/ssa next, everything else last;
// case-insensitive.
func TestFormatQuality(t *testing.T) {
	cases := map[string]int{"srt": 0, "vtt": 0, "ass": 1, "ssa": 1, "SRT": 0, "": 2, "subrip": 2}
	for in, want := range cases {
		if got := FormatQuality(in); got != want {
			t.Errorf("FormatQuality(%q) = %d, want %d", in, got, want)
		}
	}
}
