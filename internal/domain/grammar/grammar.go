// SPDX-License-Identifier: AGPL-3.0-only

// Package grammar defines the domain types and input constraints for grammar
// parsing (part of speech + dependency tree).
package grammar

import "unicode/utf8"

// MaxSentenceChars is the character limit for one sentence of input (counted in
// runes, matching the language service's PARSE_MAX_CHARS). The dependency graph
// has to fit on one line, and longer text is not a single English sentence.
const MaxSentenceChars = 500

// Token is one word in a sentence: its part of speech, dependency role, head,
// lemma, and morphology. I is the position within the sentence (from 0); Head
// is the I of the governing word, and the root's Head points at itself.
type Token struct {
	I      int    `json:"i"`
	Text   string `json:"text"`
	Lemma  string `json:"lemma"`
	Pos    string `json:"pos"` // coarse part of speech (Universal POS)
	Tag    string `json:"tag"` // fine-grained part of speech (Penn Treebank)
	Dep    string `json:"dep"` // dependency relation label (normalized UD)
	Head   int    `json:"head"`
	IsRoot bool   `json:"isRoot"`
	Morph  string `json:"morph"` // morphological features (Tense=Past|...), may be empty
}

// Dependency is one directed edge from the governing word From to the dependent
// word To; the root edge is not included.
type Dependency struct {
	From  int    `json:"from"`
	To    int    `json:"to"`
	Label string `json:"label"`
}

// ParseResult is the parse of a single sentence.
type ParseResult struct {
	Tokens       []Token      `json:"tokens"`
	Dependencies []Dependency `json:"dependencies"`
}

// ValidSentence reports whether the input is parseable: 1–500 runes. Callers
// trim first (see application.GrammarService.Parse).
func ValidSentence(s string) bool {
	n := utf8.RuneCountInString(s)
	return n >= 1 && n <= MaxSentenceChars
}
