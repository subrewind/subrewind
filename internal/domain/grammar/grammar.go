// SPDX-License-Identifier: AGPL-3.0-only

// Package grammar defines the domain types and input constraints for grammar
// parsing (part of speech + dependency tree).
package grammar

import (
	"fmt"
	"time"
	"unicode/utf8"
)

// MaxSentenceChars is the character limit for one sentence of input (counted in
// runes, matching the language service's PARSE_MAX_CHARS). The dependency graph
// has to fit on one line, and longer text is not a single English sentence.
const MaxSentenceChars = 500

// UpstreamTimeout is the overall deadline for one external parse. It matches
// the built-in subprocess client: spaCy loads its model lazily on the first
// request, and a cold container can take tens of seconds before the first
// answer, so a tighter deadline would turn a slow first parse into a 504.
const UpstreamTimeout = 60 * time.Second

// UpstreamError means the external language service answered with a non-2xx, or
// with a 2xx whose body violates the parse contract (not JSON, no tokens, a
// dependency graph that does not close). StatusCode and Detail let the
// interface layer build the error message; the body snippet is bounded so a
// chatty upstream (an HTML error page) cannot inflate the error.
type UpstreamError struct {
	StatusCode int
	Detail     string // first few hundred bytes of the upstream body
}

func (e *UpstreamError) Error() string {
	// The status code and the upstream snippet go into the message: they are the
	// only clues an end user gets when hunting down "the language container
	// answers 404 on /parse" (an image that is not the language service, say).
	return fmt.Sprintf("language upstream returned %d: %s", e.StatusCode, e.Detail)
}

// UpstreamUnreachableError means the external language service could not be
// reached or the response broke off mid-read (not an explicit upstream answer).
// Err is the underlying error (*url.Error and friends); the interface layer
// maps a timeout inside it to 504 and everything else to 502.
type UpstreamUnreachableError struct {
	Err error
}

func (e *UpstreamUnreachableError) Error() string {
	return "language upstream unreachable: " + e.Err.Error()
}

func (e *UpstreamUnreachableError) Unwrap() error { return e.Err }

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

// ParseResult is the parse of one input, which may contain multiple
// sentences: spaCy yields a dependency forest in that case (one ROOT per
// sentence, and len(Dependencies) == len(Tokens) - rootCount because root
// edges are not emitted).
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
