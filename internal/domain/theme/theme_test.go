// SPDX-License-Identifier: AGPL-3.0-only

package theme

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
)

// fullTokens returns one valid full token set (every value distinct, so
// assertions can tell exactly which one changed).
func fullTokens() Tokens {
	t := Tokens{}
	for i, name := range TokenNames {
		t[name] = "#" + strings.Repeat(string(rune('a'+i/6)), 2) + strings.Repeat(string(rune('0'+i%10)), 4)
	}
	return t
}

func TestTokenNamesMatchContract(t *testing.T) {
	// The contract's ThemeTokens required list (copied here by hand): the three
	// key sets must stay identical.
	contract := []string{
		"--background", "--foreground", "--card", "--primary", "--brand", "--active",
		"--destructive", "--success", "--warning", "--info",
	}
	seen := map[string]bool{}
	for _, n := range TokenNames {
		seen[n] = true
	}
	if len(seen) != len(TokenNames) {
		t.Errorf("TokenNames has duplicates: %v", TokenNames)
	}
	if len(TokenNames) != len(contract) {
		t.Errorf("TokenNames has %d entries, contract has %d", len(TokenNames), len(contract))
	}
	for _, n := range contract {
		if !seen[n] {
			t.Errorf("token %q is in the contract but not in TokenNames", n)
		}
	}
}

func TestNewThemeValid(t *testing.T) {
	th, err := NewTheme(7, "  落日  ", ModeLight, fullTokens())
	if err != nil {
		t.Fatalf("valid theme rejected: %v", err)
	}
	if th.ID != 0 {
		t.Errorf("new theme must have ID 0 (Save fills it in), got %d", th.ID)
	}
	if th.OwnerID != 7 || th.Name != "落日" || th.Mode != ModeLight {
		t.Errorf("theme = owner %d name %q mode %q", th.OwnerID, th.Name, th.Mode)
	}
	if len(th.Tokens) != len(TokenNames) {
		t.Errorf("tokens = %d, want %d", len(th.Tokens), len(TokenNames))
	}
	if th.Ref() != "theme:0" {
		t.Errorf("Ref() = %q, want theme:0", th.Ref())
	}
}

func TestNewThemeRejectsBadInput(t *testing.T) {
	valid := fullTokens()
	cases := []struct {
		name   string
		name_  string
		mode   Mode
		tokens Tokens
	}{
		{"empty name", "   ", ModeLight, valid},
		{"name too long", strings.Repeat("字", MaxNameRunes+1), ModeLight, valid},
		{"bad mode", "x", "blue", valid},
		{"empty mode", "x", "", valid},
		{"nil tokens", "x", ModeLight, nil},
		{"missing token", "x", ModeLight, without(valid, "--primary")},
		{"unknown token", "x", ModeLight, with(valid, "--radius", "#000000")},
		{"hex8", "x", ModeLight, with(valid, "--primary", "#11223344")},
		{"rgb()", "x", ModeLight, with(valid, "--primary", "rgb(1,2,3)")},
		{"no hash", "x", ModeLight, with(valid, "--primary", "112233")},
		{"3 digits", "x", ModeLight, with(valid, "--primary", "#123")},
		{"injection attempt", "x", ModeLight, with(valid, "--primary", "#000000} body{display:none")},
		{"non-hex letters", "x", ModeLight, with(valid, "--primary", "#zzzzzz")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTheme(1, tc.name_, tc.mode, tc.tokens)
			if !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("err = %v, want domain.ErrInvalid", err)
			}
			if err.Error() == domain.ErrInvalid.Error() {
				t.Errorf("message identical to bare ErrInvalid; it should state the specific reason")
			}
		})
	}
}

// Boundary: a name of exactly 30 characters passes (31 is the first rejection).
func TestNameLengthBoundary(t *testing.T) {
	if _, err := NewTheme(1, strings.Repeat("字", MaxNameRunes), ModeDark, fullTokens()); err != nil {
		t.Errorf("name of exactly %d chars rejected: %v", MaxNameRunes, err)
	}
	if _, err := NewTheme(1, strings.Repeat("a", MaxNameRunes+1), ModeDark, fullTokens()); err == nil {
		t.Errorf("name of %d chars accepted", MaxNameRunes+1)
	}
}

// Uppercase hex is lowercased; the input map is not modified.
func TestNormalizeTokensLowersAndCopies(t *testing.T) {
	in := with(fullTokens(), "--background", "#ABCDEF")
	out, err := NormalizeTokens(in)
	if err != nil {
		t.Fatal(err)
	}
	if out["--background"] != "#abcdef" {
		t.Errorf("not lowercased: %q", out["--background"])
	}
	if in["--background"] != "#ABCDEF" {
		t.Errorf("input map was mutated: %q", in["--background"])
	}
}

func TestMutators(t *testing.T) {
	th, _ := NewTheme(1, "a", ModeLight, fullTokens())

	if err := th.Rename("  new  "); err != nil || th.Name != "new" {
		t.Errorf("Rename: err=%v name=%q", err, th.Name)
	}
	if err := th.Rename(""); err == nil || th.Name != "new" {
		t.Errorf("Rename to empty must fail and keep old name: err=%v name=%q", err, th.Name)
	}
	if err := th.SetMode(ModeDark); err != nil || th.Mode != ModeDark {
		t.Errorf("SetMode: err=%v mode=%q", err, th.Mode)
	}
	if err := th.SetMode("blue"); err == nil || th.Mode != ModeDark {
		t.Errorf("SetMode bad must fail and keep old mode: err=%v mode=%q", err, th.Mode)
	}
	before := th.Tokens["--primary"]
	if err := th.SetTokens(with(fullTokens(), "--primary", "red")); err == nil || th.Tokens["--primary"] != before {
		t.Errorf("SetTokens bad must fail and keep old tokens: err=%v primary=%q", err, th.Tokens["--primary"])
	}
	next := with(fullTokens(), "--primary", "#123456")
	if err := th.SetTokens(next); err != nil || th.Tokens["--primary"] != "#123456" {
		t.Errorf("SetTokens: err=%v primary=%q", err, th.Tokens["--primary"])
	}
}

// without returns a copy of src with the key dropped.
func without(src Tokens, drop string) Tokens {
	out := Tokens{}
	for k, v := range src {
		if k != drop {
			out[k] = v
		}
	}
	return out
}

// with returns a copy of src with the key replaced / added.
func with(src Tokens, key, value string) Tokens {
	out := make(Tokens, len(src)+1)
	maps.Copy(out, src)
	out[key] = value
	return out
}
