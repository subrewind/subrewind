// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"testing"

	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/search"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
)

func init() {
	reg := language.NewRegistry()
	reg.Register(inflang.New())
	language.SetDefaultRegistry(reg)
}

func TestMatchWildcardBasic(t *testing.T) {
	q, err := search.ParseQuery("you ... me", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	cases := map[string]bool{
		"you tell me everything":  true,  // 1-word gap
		"you can always trust me": true,  // 3-word gap
		"you and me":              true,  // gap = 1
		"you me":                  false, // the wildcard needs at least one word
		"you":                     false,
		"tell me you":             false, // wrong order
	}
	for text, want := range cases {
		if got := matchWildcard(proc, q, text); got != want {
			t.Errorf("matchWildcard(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestMatchWildcardMaxSpan(t *testing.T) {
	q, err := search.ParseQuery("a ... b", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	words := "a "
	for i := 0; i < 16; i++ {
		words += "x "
	}
	words += "b"
	if !matchWildcard(proc, q, words) {
		t.Error("a 16-word gap must match")
	}
	words17 := "a "
	for i := 0; i < 17; i++ {
		words17 += "x "
	}
	words17 += "b"
	if matchWildcard(proc, q, words17) {
		t.Error("a 17-word gap must NOT match")
	}
}

func TestMatchWildcardMultiWords(t *testing.T) {
	q, err := search.ParseQuery("what are you ... doing here", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	if !matchWildcard(proc, q, "what are you even doing here") {
		t.Error("multi-word segments must match")
	}
	if matchWildcard(proc, q, "what are you doing here") {
		t.Error("the wildcard needs at least one word between")
	}
}

func TestComputeHighlightsExact(t *testing.T) {
	q, err := search.ParseQuery("watching closely", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	hl := computeHighlights(proc, q, "Are you watching closely?", search.ModeExact)
	if len(hl) != 2 {
		t.Fatalf("highlights = %+v", hl)
	}
	// "watching" at 8..16, "closely" at 17..24
	if hl[0].Start != 8 || hl[0].Length != 8 {
		t.Errorf("highlight[0] = (%d,%d), want (8,8)", hl[0].Start, hl[0].Length)
	}
	if hl[1].Start != 17 || hl[1].Length != 7 {
		t.Errorf("highlight[1] = (%d,%d), want (17,7)", hl[1].Start, hl[1].Length)
	}
}

func TestComputeHighlightsUTF16(t *testing.T) {
	// An emoji (2 UTF-16 units) shifts the offsets.
	q, err := search.ParseQuery("watching", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	hl := computeHighlights(proc, q, "\U0001F600 watching", search.ModeExact)
	if len(hl) != 1 {
		t.Fatalf("highlights = %+v", hl)
	}
	if hl[0].Start != 3 || hl[0].Length != 8 {
		t.Errorf("highlight = (%d,%d), want (3,8)", hl[0].Start, hl[0].Length)
	}
}

func TestComputeHighlightsMultiple(t *testing.T) {
	q, err := search.ParseQuery("the", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	hl := computeHighlights(proc, q, "the more the merrier", search.ModeExact)
	if len(hl) != 2 {
		t.Fatalf("highlights = %+v", hl)
	}
	if hl[0].Start != 0 || hl[1].Start != 9 {
		t.Errorf("starts = %d,%d, want 0,9", hl[0].Start, hl[1].Start)
	}
}

func TestComputeHighlightsCaseInsensitive(t *testing.T) {
	q, err := search.ParseQuery("hello", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	hl := computeHighlights(proc, q, "Say HELLO to me", search.ModeExact)
	if len(hl) != 1 || hl[0].Start != 4 {
		t.Errorf("case-insensitive: %+v", hl)
	}
}

func TestComputeHighlightsLemma(t *testing.T) {
	// Lemma mode, but init() registers the degraded processor (inflang.New()
	// has no language service), so what is verified here is the degraded
	// semantics: the query "go" does not highlight "went" (without the language
	// service no lemma "go" can be derived), only a literal "go" in the text.
	q, err := search.ParseQuery("go", search.ModeLemma)
	if err != nil {
		t.Fatal(err)
	}
	proc := processorFor("en")
	hl := computeHighlights(proc, q, "He went there", search.ModeLemma)
	if len(hl) != 0 {
		t.Errorf("degraded lemma must not highlight went: %+v", hl)
	}
	hl = computeHighlights(proc, q, "He will go there", search.ModeLemma)
	if len(hl) != 1 || hl[0].Start != 8 || hl[0].Length != 2 {
		t.Errorf("lemma highlight go: %+v", hl)
	}
}

func TestComputeHighlightsNoProcessor(t *testing.T) {
	// Unregistered language: whitespace tokenization fallback.
	q, err := search.ParseQuery("hello", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	hl := computeHighlights(nil, q, "say hello there", search.ModeExact)
	if len(hl) != 1 || hl[0].Start != 4 || hl[0].Length != 5 {
		t.Errorf("fallback tokenize: %+v", hl)
	}
}
