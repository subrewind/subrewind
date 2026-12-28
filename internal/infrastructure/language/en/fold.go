// SPDX-License-Identifier: AGPL-3.0-only

package en

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// fold is the query-side fold: case folding plus basic accent folding, aligned
// with unicode61's remove_diacritics=2 so a query and the index normalize
// accents the same way.
func fold(text string) string {
	if isASCII(text) {
		return strings.ToLower(text)
	}
	lowered := strings.ToLower(text)
	// Unify the curly apostrophe with the ASCII one so "it’s" and "it's" match.
	lowered = strings.ReplaceAll(lowered, "’", "'")
	return removeDiacritics(lowered)
}

// isASCII reports whether s is pure ASCII, which lets fold skip the (costlier)
// Unicode normalization entirely.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// removeDiacritics folds accents by NFD-decomposing and dropping combining
// marks (unicode.Mn), so NFC and NFD input fold to the same result.
func removeDiacritics(s string) string {
	nfd := norm.NFD.String(s)
	var sb strings.Builder
	for _, r := range nfd {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}
