// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"strings"

	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/search"
)

// processorFor returns the processor of the target language, or nil when the
// tag is empty or unregistered.
func processorFor(lang string) language.Processor {
	if lang == "" {
		return nil
	}
	if proc, ok := language.Active().Get(language.Tag(lang)); ok {
		return proc
	}
	return nil
}

// tokenizeAll tokenizes with the processor when there is one, otherwise by
// whitespace. It returns the token texts and their UTF-16 ranges.
func tokenizeAll(proc language.Processor, text string) []tokenInfo {
	if proc != nil {
		ts := proc.Tokenize(text)
		out := make([]tokenInfo, len(ts))
		for i, t := range ts {
			out[i] = tokenInfo{text: t.Text, start: t.Start, length: t.Length}
		}
		return out
	}
	var out []tokenInfo
	u16pos := 0
	for _, field := range strings.Fields(text) {
		idx, ok := indexOfFieldUTF16(text, field, u16pos)
		if !ok {
			continue
		}
		out = append(out, tokenInfo{text: field, start: idx.start, length: idx.length})
		u16pos = idx.start + idx.length
	}
	return out
}

// tokenInfo is one token's text and its UTF-16 offset / length in the
// original text (the highlight range).
type tokenInfo struct {
	text   string
	start  int
	length int
}

type utf16Range struct{ start, length int }

// indexOfFieldUTF16 finds the first occurrence of field in text at or after
// from (a UTF-16 offset).
func indexOfFieldUTF16(text, field string, from int) (utf16Range, bool) {
	rRunes := []rune(text)
	u16 := 0
	for i, r := range rRunes {
		rl := 1
		if r > 0xFFFF {
			rl = 2
		}
		if u16 >= from {
			if matchRuneString(rRunes, i, field) {
				l := 0
				for _, fr := range field {
					if fr > 0xFFFF {
						l += 2
					} else {
						l++
					}
				}
				return utf16Range{start: u16, length: l}, true
			}
		}
		u16 += rl
	}
	return utf16Range{}, false
}

func matchRuneString(runes []rune, at int, s string) bool {
	frs := []rune(s)
	if at+len(frs) > len(runes) {
		return false
	}
	for i, fr := range frs {
		if runes[at+i] != fr {
			return false
		}
	}
	return true
}

// normalizeToken normalizes a cue token: through the processor when there is
// one, otherwise ASCII lowercase (the fallback of an unregistered language).
func normalizeToken(proc language.Processor, tok string) string {
	if proc != nil {
		return proc.Normalize(tok)
	}
	return strings.ToLower(tok)
}

// matchWildcard is the wildcard refinement: the query's token sequence must
// match in order, each wildcard consumes 1–16 tokens, and the match never
// crosses a cue boundary. The pattern may start at any token, so a bilingual
// cue (a leading translation) still matches.
func matchWildcard(proc language.Processor, q *search.Query, text string) bool {
	toks := tokenizeAll(proc, text)
	if len(toks) == 0 {
		return false
	}
	norms := make([]string, len(toks))
	for i, t := range toks {
		norms[i] = normalizeToken(proc, t.text)
	}
	var pattern []patternItem
	for _, seg := range q.Segments {
		if seg.IsWildcard {
			pattern = append(pattern, patternItem{wildcard: true})
		} else {
			for _, w := range seg.Words {
				pattern = append(pattern, patternItem{word: normalizeQueryWord(proc, w)})
			}
		}
	}
	for start := 0; start < len(norms); start++ {
		if matchSequence(pattern, norms[start:]) {
			return true
		}
	}
	return false
}

type patternItem struct {
	word     string
	wildcard bool
}

// matchSequence matches recursively; a wildcard consumes 1–16 tokens. Tokens
// left over after the last pattern word are allowed (leading / trailing
// wildcards were dropped by the parser).
func matchSequence(pattern []patternItem, norms []string) bool {
	if len(pattern) == 0 {
		return true
	}
	p := pattern[0]
	if !p.wildcard {
		if len(norms) == 0 || norms[0] != p.word {
			return false
		}
		return matchSequence(pattern[1:], norms[1:])
	}
	for skip := 1; skip <= 16 && skip <= len(norms); skip++ {
		if matchSequence(pattern[1:], norms[skip:]) {
			return true
		}
	}
	return false
}

// computeHighlights returns the UTF-16 ranges of the hit tokens. Every hit
// token is its own range; adjacent ranges are not merged.
//
// A token hits when its normalized text is a query word, or — in lemma mode
// with a processor — when any of its lemmas is. Without a processor lemma mode
// only matches the surface form (the degraded path: "go" does not highlight
// "went").
//
// Lemmas come from lemmaTable, not from the processor directly: that table is
// built once for the whole page by collectLemmas, because each
// processor.Lemmatize call is one round trip to the language service
// (~45 ms on a slow NAS CPU). Asking per token turned a page of hits into
// hundreds of round trips and made search take seconds. A nil table means
// "lemma lookups are not available": the processor is nil, or the call
// failed, and only surface forms highlight.
func computeHighlights(proc language.Processor, q *search.Query, text string, mode search.Mode) []search.Highlight {
	return computeHighlightsWith(proc, q, text, mode, nil)
}

// computeHighlightsWith is computeHighlights with a page-wide lemma table
// (see collectLemmas). The table maps a folded token text to its lemmas.
func computeHighlightsWith(proc language.Processor, q *search.Query, text string, mode search.Mode, lemmas lemmaTable) []search.Highlight {
	toks := tokenizeAll(proc, text)
	if len(toks) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, seg := range q.Segments {
		if seg.IsWildcard {
			continue
		}
		for _, w := range seg.Words {
			want[normalizeQueryWord(proc, w)] = true
		}
	}
	var out []search.Highlight
	for _, t := range toks {
		norm := normalizeToken(proc, t.text)
		if want[norm] {
			out = append(out, search.Highlight{Start: t.start, Length: t.length})
			continue
		}
		if mode == search.ModeLemma && lemmas != nil {
			for _, l := range lemmas[norm] {
				if want[normalizeQueryWord(proc, l)] {
					out = append(out, search.Highlight{Start: t.start, Length: t.length})
					break
				}
			}
		}
	}
	return out
}

// lemmaTable maps a folded token text to the lemmas the processor returned
// for it. Keyed by the normalized text so the lookup needs no token index
// bookkeeping across the two passes.
type lemmaTable map[string][]string

// collectLemmas asks the processor for the lemmas of every token in texts in
// ONE batch call, so the cost is one language-service round trip per page
// instead of one per token. Tokens whose normalized form is already a query
// word are skipped (they highlight on the surface form) and so are tokens
// with no processor or in exact mode; in those cases nil is returned and
// lemma lookups are simply unavailable. A failed call also returns nil:
// highlighting then degrades to surface forms, the same as a missing
// processor, rather than failing the search.
func collectLemmas(proc language.Processor, q *search.Query, texts []string, mode search.Mode) lemmaTable {
	if proc == nil || mode != search.ModeLemma {
		return nil
	}
	want := map[string]bool{}
	for _, seg := range q.Segments {
		if seg.IsWildcard {
			continue
		}
		for _, w := range seg.Words {
			want[normalizeQueryWord(proc, w)] = true
		}
	}
	// Deduplicate by folded text: the same word recurs across cues ("the",
	// "you"), and the table is keyed by text anyway.
	seen := map[string]bool{}
	var tokens []language.Token
	for _, text := range texts {
		for _, t := range tokenizeAll(proc, text) {
			norm := normalizeToken(proc, t.text)
			if want[norm] || seen[norm] {
				continue
			}
			seen[norm] = true
			tokens = append(tokens, language.Token{Text: t.text})
		}
	}
	if len(tokens) == 0 {
		return lemmaTable{}
	}
	lemmas := proc.Lemmatize(tokens)
	if len(lemmas) == 0 {
		return nil
	}
	table := lemmaTable{}
	for _, l := range lemmas {
		if l.TokenIndex < 0 || l.TokenIndex >= len(tokens) {
			continue
		}
		key := normalizeToken(proc, tokens[l.TokenIndex].Text)
		table[key] = append(table[key], l.Lemmas...)
	}
	return table
}

// normalizeQueryWord normalizes a query word on the processor's side (ASCII
// lowercase when there is no processor).
func normalizeQueryWord(proc language.Processor, w string) string {
	if proc != nil {
		return proc.Normalize(w)
	}
	return strings.ToLower(w)
}
