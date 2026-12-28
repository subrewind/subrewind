// SPDX-License-Identifier: AGPL-3.0-only

package library

import "strings"

// SplitCueText classifies each line of a cue's text by script and returns
// "script → that script's lines, in original order, re-joined with \n".
//
// Why split by line rather than by line number: in a bilingual cue, lines and
// languages do not correspond by position — split dialogue is "zh⏎zh⏎en", a
// Chinese-only cue is "zh⏎zh" (title cards, credits), and split English is
// "zh⏎en⏎en". Only a per-line script decision picks the English lines out
// cleanly; splitting by line number would take half a Chinese sentence as
// English.
//
// Undecidable lines (blank, pure punctuation / digits / music marks ♪ ■ —
// DetectScript gives Unknown) follow the previous line's script: a dialogue
// line starting with "-" or a continuation ending in "…" may have no letters,
// but it belongs to the same sentence and dropping it leaves the sentence
// mutilated. An undecidable first line follows the next line; a cue that is
// undecidable throughout goes entirely to ScriptUnknown (the caller decides
// whether to keep it).
func SplitCueText(text string) map[Script]string {
	scripts := classifyLines(text)
	grouped := map[Script][]string{}
	for i, line := range strings.Split(text, "\n") {
		grouped[scripts[i]] = append(grouped[scripts[i]], line)
	}
	out := make(map[Script]string, len(grouped))
	for s, lines := range grouped {
		out[s] = strings.Join(lines, "\n")
	}
	return out
}

// classifyLines assigns one script to every line (including the follow rule for
// undecidable lines). Japanese is not special-cased here: the Japanese-line
// decision needs both "contains kana" and "adjacency", see japaneseLines.
func classifyLines(text string) []Script {
	lines := strings.Split(text, "\n")
	scripts := make([]Script, len(lines))
	for i, line := range lines {
		scripts[i], _ = DetectScript(line)
	}
	// Undecidable lines inherit from the previous line; leading undecidable
	// lines look ahead one line.
	for i, s := range scripts {
		if s != ScriptUnknown {
			continue
		}
		if i > 0 && scripts[i-1] != ScriptUnknown {
			scripts[i] = scripts[i-1]
			continue
		}
		for j := i + 1; j < len(scripts); j++ {
			if scripts[j] != ScriptUnknown {
				scripts[i] = scripts[j]
				break
			}
		}
	}
	return scripts
}

// ExtractScriptLines keeps only the lines of one script from a cue's text and
// re-joins them (\n); empty when the cue has no line of that script. This is
// the target-language extraction entry point of parseSet: a target-language set
// stores only the target language's lines, and an English set only marks "there
// is English during this time range". Classification follows the same rules as
// SplitCueText, so undecidable lines following the previous line ("-", "…")
// go with the target script.
//
// Japanese (ScriptJapanese) goes through japaneseLines instead: extraction by a
// single script would drop the Han lines of Japanese.
func ExtractScriptLines(text string, s Script) string {
	if s == ScriptUnknown {
		return ""
	}
	if s == ScriptJapanese {
		return japaneseLines(text)
	}
	scripts := classifyLines(text)
	var kept []string
	for i, line := range strings.Split(text, "\n") {
		if scripts[i] == s {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// japaneseLines extracts the Japanese lines of a cue (\n-joined): a line
// containing kana is Japanese; so is a line with no kana but with Han
// ideographs that sits directly next to a Japanese line (previous or next) —
// a Japanese sentence is often split as "漢字⏎かな", and keying on kana alone
// would throw away the Han half as Chinese.
// Trade-off: adjacency only, so in a Japanese/Chinese bilingual cue "日⏎中"
// the Chinese line is adjacent to the Japanese one and gets merged into the
// Japanese set. The current library has no Japanese/Chinese bilingual
// subtitles, so the complexity is not added yet; if they appear, tighten to
// "a Chinese line is not adjacent to any kana line".
func japaneseLines(text string) string {
	lines := strings.Split(text, "\n")
	isJP := make([]bool, len(lines))
	for i, line := range lines {
		isJP[i] = hasKana(line)
	}
	for i, line := range lines {
		if isJP[i] {
			continue
		}
		if s, _ := DetectScript(line); s != ScriptHan {
			continue
		}
		prevJP := i > 0 && isJP[i-1]
		nextJP := i+1 < len(lines) && isJP[i+1]
		isJP[i] = prevJP || nextJP
	}
	var kept []string
	for i, line := range lines {
		if isJP[i] {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
