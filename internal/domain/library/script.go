// SPDX-License-Identifier: AGPL-3.0-only

package library

import (
	"strings"
	"unicode"
)

// Script is the dominant writing system of a text (a subset of ISO 15924
// covering what this project's subtitles actually contain). Language detection
// works per script rather than per language: the script-level distinction (Han
// vs Latin) is exact for subtitle text, while languages sharing a script
// (English vs French) are not told apart — this project has a single target
// language processor (en), so that is enough.
type Script string

const (
	ScriptUnknown  Script = ""      // no classifiable letters
	ScriptLatin    Script = "latin" // English and the like
	ScriptHan      Script = "han"   // CJK ideographs (shared by Chinese/Japanese/Korean)
	ScriptHiragana Script = "hiragana"
	ScriptKatakana Script = "katakana"
	ScriptHangul   Script = "hangul"
	ScriptCyrillic Script = "cyrillic" // Russian and the like
	ScriptArabic   Script = "arabic"
	// ScriptJapanese is not an ISO 15924 script; it is the target of the
	// "Japanese line" decision. A Japanese sentence mixes Han and kana, so
	// extracting by a single script would drop the Han lines; Japanese
	// extraction therefore keys on "the line contains kana" (see
	// ExtractScriptLines).
	ScriptJapanese Script = "ja"
)

// scriptTables lists the scripts that take part in counting. The order is the
// tie-break priority (Han first: a pure-Han text must not be stolen by a stray
// character of another script). The range tables come from the standard
// library's unicode package (not x/text/unicode — that package has no script
// tables).
var scriptTables = []struct {
	script Script
	table  *unicode.RangeTable
}{
	{ScriptHan, unicode.Han},
	{ScriptHiragana, unicode.Hiragana},
	{ScriptKatakana, unicode.Katakana},
	{ScriptHangul, unicode.Hangul},
	{ScriptLatin, unicode.Latin},
	{ScriptCyrillic, unicode.Cyrillic},
	{ScriptArabic, unicode.Arabic},
}

// DetectScript counts the letters of each script in text and returns the
// dominant one with its share of all "classified letters" (0–1). Digits,
// punctuation, whitespace and symbols (full-width punctuation, ■, ♪) are in no
// script table and do not count — so a symbols-only line yields ScriptUnknown,
// 0, and SplitCueText decides where it goes.
func DetectScript(text string) (Script, float64) {
	counts := map[Script]int{}
	for _, r := range text {
		for _, st := range scriptTables {
			if unicode.Is(st.table, r) {
				counts[st.script]++
				break
			}
		}
	}
	best, bestN, total := ScriptUnknown, 0, 0
	for _, st := range scriptTables {
		n := counts[st.script]
		total += n
		if n > bestN {
			best, bestN = st.script, n
		}
	}
	if total == 0 {
		return ScriptUnknown, 0
	}
	return best, float64(bestN) / float64(total)
}

// hasKana reports whether text contains hiragana or katakana.
func hasKana(text string) bool {
	for _, r := range text {
		if unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			return true
		}
	}
	return false
}

// scriptLangs is the script ↔ language mapping shared by ScriptLang and
// LangScript. Languages sharing a script are not told apart: Latin is always
// en (this project has only an en processor) and Han always zh — a pure-Han
// Japanese line (rare) comes out as zh, and DetectLangOf pulls mixed Japanese
// back to ja by the kana share.
var scriptLangs = []struct {
	script Script
	lang   string
}{
	{ScriptLatin, "en"},
	{ScriptHan, "zh"},
	{ScriptHiragana, "ja"},
	{ScriptKatakana, "ja"},
	{ScriptHangul, "ko"},
	{ScriptCyrillic, "ru"},
	{ScriptArabic, "ar"},
}

// ScriptLang maps the dominant script to a language tag; Unknown → "".
// Script and language are not one-to-one (Latin could be French); this returns
// "the most likely one", not a verdict.
func ScriptLang(s Script) string {
	for _, m := range scriptLangs {
		if m.script == s {
			return m.lang
		}
	}
	return ""
}

// LangScript is the inverse of ScriptLang: language tag → the target script
// for extraction. "ja" → ScriptJapanese (not Hiragana): the Japanese-line
// decision is "contains kana", not "all hiragana", so callers passing it to
// ExtractScriptLines do not lose Han lines. Unknown language → ScriptUnknown.
func LangScript(lang string) Script {
	switch NormalizeLang(lang) {
	case "en":
		return ScriptLatin
	case "zh":
		return ScriptHan
	case "ja":
		return ScriptJapanese
	case "ko":
		return ScriptHangul
	case "ru":
		return ScriptCyrillic
	case "ar":
		return ScriptArabic
	}
	return ScriptUnknown
}

// kanaShareThreshold is the kana share above which DetectLangOf calls a text
// Japanese. A normal Japanese sentence is around 30% kana; a Chinese subtitle
// with a stray "の" is a common rhetorical flourish ("…の旅") — 5% keeps that
// stray out while sitting far below real Japanese.
const kanaShareThreshold = 0.05

// DetectLangOf returns a language tag for a text (several cues concatenated);
// "" when it cannot tell. A kana share > 5% → ja: Japanese mixes Han and kana
// and the dominant script may well be Han, so going by dominant script alone
// would call Japanese Chinese. Otherwise it is the ScriptLang of the dominant
// script.
func DetectLangOf(text string) string {
	var kana, total int
	for _, r := range text {
		for _, st := range scriptTables {
			if unicode.Is(st.table, r) {
				total++
				if st.script == ScriptHiragana || st.script == ScriptKatakana {
					kana++
				}
				break
			}
		}
	}
	if total == 0 {
		return ""
	}
	if float64(kana)/float64(total) > kanaShareThreshold {
		return "ja"
	}
	s, _ := DetectScript(text)
	return ScriptLang(s)
}

// FormatQuality scores a subtitle format, lower is better: srt/vtt = 0,
// ass/ssa = 1, anything else = 2. ASS parsing is lossy ({} tags stripped, \N
// newlines), so ASS is not chosen when the same content exists as SRT; other
// formats (none today) sort last and do not compete with the known ones.
func FormatQuality(format string) int {
	switch strings.ToLower(format) {
	case "srt", "vtt":
		return 0
	case "ass", "ssa":
		return 1
	}
	return 2
}
