// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"encoding/base64"

	"github.com/subrewind/subrewind/internal/domain/search"
)

func b64Decode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

func b64Encode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// highlightAndFilter refines wildcard queries and computes the highlights,
// modifying res in place. Tokenization always goes through the language
// processor of the target language; an unregistered language falls back to
// whitespace splitting.
//
// The compaction works by blanking the Text of non-matching hits and removing
// them afterwards, so the slice is reused rather than reallocated per hit.
//
// Lemma lookups for the whole page go through ONE processor call
// (collectLemmas): a Lemmatize call is a language-service round trip, and
// doing it per token cost hundreds of round trips per page.
func highlightAndFilter(q *search.Query, res *search.Result, mode search.Mode, targetLang string) {
	proc := processorFor(targetLang)
	// Only the wildcard refinement blanks hits; for the lemma table every hit
	// is a candidate, and a blanked one simply contributes a few unused words.
	texts := make([]string, len(res.Items))
	for i := range res.Items {
		texts[i] = res.Items[i].Text
	}
	lemmas := collectLemmas(proc, q, texts, mode)
	for i := range res.Items {
		h := &res.Items[i]
		if q.HasWildcard {
			if !matchWildcard(proc, q, h.Text) {
				res.Items[i].Text = ""
				continue
			}
		}
		h.Highlights = computeHighlightsWith(proc, q, h.Text, mode, lemmas)
	}
	if q.HasWildcard {
		kept := res.Items[:0]
		for _, h := range res.Items {
			if h.Text != "" {
				kept = append(kept, h)
			}
		}
		res.Items = kept
	}
}
