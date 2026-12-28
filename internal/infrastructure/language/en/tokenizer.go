// SPDX-License-Identifier: AGPL-3.0-only

package en

import (
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
)

// Tokenizer: iterates by grapheme cluster (rivo/uniseg) and emits tokens with
// UTF-16 ranges. Token rules mirror FTS5 unicode61 so the index and the query
// side agree on token boundaries; this is why tokenization cannot be delegated
// to spaCy, which splits on its own rules.

// tokenClass marks the class of a character.
const (
	classLetter     = iota // letter
	classDigit             // digit
	classApostrophe        // apostrophe (both U+0027 and U+2019 count)
	classOther
)

func classify(r rune) int {
	switch {
	case unicode.IsLetter(r):
		return classLetter
	case unicode.IsDigit(r):
		return classDigit
	case r == '\'' || r == '’':
		return classApostrophe
	}
	return classOther
}

// utf16Len returns how many UTF-16 code units r occupies (2 in the astral
// planes).
func utf16Len(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}

// Token is one tokenized unit, aligned with domain/language.Token.
type Token struct {
	Text   string
	Start  int // UTF-16 offset
	Length int // UTF-16 length
}

// Tokenize iterates by grapheme cluster. Token rules mirror unicode61: a run of
// letters and digits (mixed allowed) is one token; an apostrophe joining two
// letters stays inside the token, leading and trailing apostrophes are dropped.
func Tokenize(text string) []Token {
	var tokens []Token
	var clusterStrs []string // grapheme clusters of the token being built
	clusterStart := 0        // start of the current token, in UTF-16 units
	utf16Pos := 0            // scan position, in UTF-16 units

	// First pass: classify each cluster by its first rune and record its UTF-16
	// length. Classification by the first rune is what keeps "e + U+0301" a
	// letter instead of splitting the combining mark off as "other".
	type gInfo struct {
		r      rune
		u16len int
		str    string
	}
	var gs []gInfo
	{
		g := uniseg.NewGraphemes(text)
		for g.Next() {
			cluster := g.Str()
			rs := []rune(cluster)
			l := 0
			for _, r := range rs {
				l += utf16Len(r)
			}
			gs = append(gs, gInfo{r: rs[0], u16len: l, str: cluster})
		}
	}

	flush := func() {
		if len(clusterStrs) == 0 {
			return
		}
		var sb strings.Builder
		for _, cs := range clusterStrs {
			sb.WriteString(cs)
		}
		tokens = append(tokens, Token{
			Text:   sb.String(),
			Start:  clusterStart,
			Length: utf16Pos - clusterStart,
		})
		clusterStrs = nil
	}

	inToken := false
	for i, g := range gs {
		cls := classify(g.r)
		isApostrophe := cls == classApostrophe
		// An apostrophe joins only when a letter follows it; the letter before it
		// is implied by inToken.
		connect := false
		if !isApostrophe && cls != classOther {
			connect = true
		} else if isApostrophe && inToken && i+1 < len(gs) && classify(gs[i+1].r) == classLetter {
			connect = true
		}
		if connect {
			if !inToken {
				clusterStart = utf16Pos
				inToken = true
			}
			clusterStrs = append(clusterStrs, g.str)
		} else {
			flush()
			inToken = false
		}
		utf16Pos += g.u16len
	}
	flush()
	return tokens
}
