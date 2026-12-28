// SPDX-License-Identifier: AGPL-3.0-only

package en

import (
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/language"
)

func tokensText(ts []Token) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Text
	}
	return out
}

func TestTokenizeBasic(t *testing.T) {
	ts := Tokenize("Hello, world!")
	got := strings.Join(tokensText(ts), "|")
	if got != "Hello|world" {
		t.Errorf("tokens = %q", got)
	}
}

func TestTokenizeApostrophes(t *testing.T) {
	// Intra-word apostrophes are kept, leading/trailing ones are dropped.
	ts := Tokenize("it's John's 'quoted' don't")
	got := tokensText(ts)
	want := []string{"it's", "John's", "quoted", "don't"}
	if len(got) != len(want) {
		t.Fatalf("tokens = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("token[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestTokenizeCurlyApostrophe(t *testing.T) {
	ts := Tokenize("it’s fine")
	if len(ts) != 2 || ts[0].Text != "it’s" {
		t.Errorf("curly apostrophe should join token: %v", tokensText(ts))
	}
}

func TestTokenizeNFD(t *testing.T) {
	// NFD combining accent (e + U+0301): by grapheme cluster this must be one token.
	ts := Tokenize("cafe\u0301 boy")
	if len(ts) != 2 {
		t.Fatalf("expected 2 tokens, got %d: %v", len(ts), tokensText(ts))
	}
	if ts[0].Text != "cafe\u0301" {
		t.Errorf("NFD e-acute must stay one token, got %q", ts[0].Text)
	}
}

func TestTokenizeUTF16Ranges(t *testing.T) {
	// A letter outside the BMP (𝐀, mathematical italic capital A, U+1D400) is a
	// letter occupying 2 UTF-16 units.
	text := "\U0001D400 bc" // 𝐀 + space + bc
	ts := Tokenize(text)
	if len(ts) != 2 {
		t.Fatalf("tokens = %v", tokensText(ts))
	}
	if ts[0].Text != "\U0001D400" || ts[0].Start != 0 || ts[0].Length != 2 {
		t.Errorf("astral letter range = (%d,%d) text=%q", ts[0].Start, ts[0].Length, ts[0].Text)
	}
	// "bc" starts at 2 + 1 = 3.
	if ts[1].Start != 3 || ts[1].Length != 2 {
		t.Errorf("bc range = (%d,%d), want (3,2)", ts[1].Start, ts[1].Length)
	}
}

func TestTokenizeDigits(t *testing.T) {
	ts := Tokenize("season 2 episode 10")
	if len(ts) != 4 {
		t.Errorf("tokens = %v", tokensText(ts))
	}
	// Mixed alphanumerics form one token.
	ts = Tokenize("mp3 player")
	if len(ts) != 2 || ts[0].Text != "mp3" {
		t.Errorf("alphanumeric mix: %v", tokensText(ts))
	}
}

func TestTokenizeEmptyAndPunct(t *testing.T) {
	if ts := Tokenize(""); len(ts) != 0 {
		t.Errorf("empty text: %v", tokensText(ts))
	}
	if ts := Tokenize("... --- !!!"); len(ts) != 0 {
		t.Errorf("punctuation only: %v", tokensText(ts))
	}
}

func TestNormalize(t *testing.T) {
	p := New()
	if got := p.Normalize("HÉLLÖ"); got != "hello" {
		t.Errorf("Normalize NFC = %q", got)
	}
	if got := p.Normalize("cafe\u0301"); got != "cafe" {
		t.Errorf("Normalize NFD = %q", got)
	}
	if got := p.Normalize("IT’S"); got != "it's" {
		t.Errorf("curly apostrophe: %q", got)
	}
}

// TestLemmatizeDegradedRules covers the exception tables while degraded (no
// language service): contractions expand, everything else is returned as-is.
func TestLemmatizeDegradedRules(t *testing.T) {
	p := New()
	cases := map[string][]string{
		"gonna": {"go", "to"},
		"wanna": {"want", "to"},
		"gotta": {"got", "to"},
		"i'm":   {"i", "be"},
		"can't": {"can", "not"},
		"won't": {"will", "not"},
		"don't": {"do", "not"},
		// Degraded: non-exception words come back unchanged.
		"went":   {"went"},
		"making": {"making"},
		"bigger": {"bigger"}, // comparatives are not lemmatized
		"better": {"better"}, // comparatives are not lemmatized
		"the":    {"the"},
	}
	for in, want := range cases {
		got := p.Lemmatize([]language.Token{{Text: in}})
		if len(got) != 1 || len(got[0].Lemmas) != len(want) {
			t.Errorf("Lemmatize(%q) = %v, want %v", in, got, want)
			continue
		}
		for i := range want {
			if got[0].Lemmas[i] != want[i] {
				t.Errorf("Lemmatize(%q)[%d] = %q, want %q", in, i, got[0].Lemmas[i], want[i])
			}
		}
	}
}

func TestProcessorInterface(t *testing.T) {
	p := New()
	if p.Tag() != language.Tag("en") {
		t.Errorf("tag = %q", p.Tag())
	}
	if p.Identity() != FallbackIdentity {
		t.Errorf("identity = %q", p.Identity())
	}
	ts := p.Tokenize("You gotta be kidding me")
	if len(ts) != 5 {
		t.Fatalf("tokens = %v", ts)
	}
	lemmas := p.Lemmatize(ts)
	// Find the gotta mapping.
	found := false
	for _, lm := range lemmas {
		if ts[lm.TokenIndex].Text == "gotta" {
			found = true
			if len(lm.Lemmas) != 2 || lm.Lemmas[0] != "got" || lm.Lemmas[1] != "to" {
				t.Errorf("gotta -> %v", lm.Lemmas)
			}
		}
	}
	if !found {
		t.Error("gotta lemma not found")
	}
}
