// SPDX-License-Identifier: AGPL-3.0-only

package en

import (
	"strings"
)

// spaCy exception tables: tokens matching these never reach the language
// service (see processor.go).
//
// Why an exception table is needed at all (established empirically):
//   - spaCy returns None for colloquial contractions: gonna, i'm, didn't. These
//     must be expanded by table (gonna → [go, to]).
//   - spaCy folds comparatives and superlatives to the base form: better→well,
//     worse→bad, best→good. We do not want that fold (searching "well" must not
//     match "better"), so these words stay as they are.

// contractions are colloquial contractions without an apostrophe.
var contractions = map[string][]string{
	"gonna": {"go", "to"},
	"wanna": {"want", "to"},
	"gotta": {"got", "to"},
	"kinda": {"kind", "of"},
	"sorta": {"sort", "of"},
	"outta": {"out", "of"},
	"lotta": {"lot", "of"},
	"lemme": {"let", "me"},
	"gimme": {"give", "me"},
	"dunno": {"do", "not", "know"},
	"imma":  {"i", "am", "going", "to"},
	"y'all": {"you", "all"},
	"c'mon": {"come", "on"},
}

// apostropheContractions are contractions with an apostrophe. "’s" is
// context-dependent (be/have); the common forms are listed explicitly here.
var apostropheContractions = map[string][]string{
	"i'm":       {"i", "be"},
	"you're":    {"you", "be"},
	"we're":     {"we", "be"},
	"they're":   {"they", "be"},
	"he's":      {"he", "be"},
	"she's":     {"she", "be"},
	"it's":      {"it", "be"},
	"that's":    {"that", "be"},
	"there's":   {"there", "be"},
	"what's":    {"what", "be"},
	"who's":     {"who", "be"},
	"can't":     {"can", "not"},
	"won't":     {"will", "not"},
	"don't":     {"do", "not"},
	"doesn't":   {"do", "not"},
	"didn't":    {"do", "not"},
	"isn't":     {"be", "not"},
	"aren't":    {"be", "not"},
	"wasn't":    {"be", "not"},
	"weren't":   {"be", "not"},
	"haven't":   {"have", "not"},
	"hasn't":    {"have", "not"},
	"hadn't":    {"have", "not"},
	"wouldn't":  {"would", "not"},
	"shouldn't": {"should", "not"},
	"couldn't":  {"can", "not"},
	"i'll":      {"i", "will"},
	"you'll":    {"you", "will"},
	"we'll":     {"we", "will"},
	"they'll":   {"they", "will"},
	"he'll":     {"he", "will"},
	"she'll":    {"she", "will"},
	"it'll":     {"it", "will"},
	"that'll":   {"that", "will"},
	"i've":      {"i", "have"},
	"you've":    {"you", "have"},
	"we've":     {"we", "have"},
	"they've":   {"they", "have"},
	"i'd":       {"i", "would"},
	"you'd":     {"you", "would"},
	"he'd":      {"he", "would"},
	"she'd":     {"she", "would"},
	"we'd":      {"we", "would"},
	"they'd":    {"they", "would"},
	"let's":     {"let", "us"},
	"ain't":     {"be", "not"},
	"y'know":    {"you", "know"},
}

// noLemma lists words that are returned as-is instead of being sent to the
// service. The class-wide "comparatives and superlatives are not lemmatized"
// rule is enforced by part-of-speech tag on the service side (COMPARATIVE_TAGS
// in server.py); this table only pins the four most common ones so the rule
// holds even when the service is unavailable.
var noLemma = map[string]struct{}{
	"better": {}, "worse": {}, "best": {}, "worst": {},
}

// exceptionLookup consults the exception tables; a hit returns (lemmas, true).
func exceptionLookup(word string) ([]string, bool) {
	w := strings.ToLower(word)
	w = strings.ReplaceAll(w, "’", "'")
	if w == "" {
		return nil, false
	}
	if _, ok := noLemma[w]; ok {
		return []string{w}, true
	}
	if ls, ok := contractions[w]; ok {
		return ls, true
	}
	if ls, ok := apostropheContractions[w]; ok {
		return ls, true
	}
	// Has an apostrophe but is not in the tables: the service returns None for
	// such tokens too, so split 's / 're / 've / 'll / 'd / 'm / 't conservatively.
	if i := strings.IndexByte(w, '\''); i > 0 {
		stem, suffix := w[:i], w[i+1:]
		switch suffix {
		case "s":
			return []string{stem}, true
		case "re", "m":
			return []string{stem, "be"}, true
		case "ve":
			return []string{stem, "have"}, true
		case "ll":
			return []string{stem, "will"}, true
		case "d":
			return []string{stem, "would"}, true
		case "t":
			return []string{stem, "not"}, true
		}
	}
	return nil, false
}
