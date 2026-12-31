// SPDX-License-Identifier: AGPL-3.0-only

// Package theme defines appearance themes: named sets of color tokens (CSS
// custom properties) that decide the web client's site-wide palette.
//
// Themes carry colors only. Border radius, font size, and spacing do not vary
// with the theme, so there are no fields for them. Wherever transparency is
// needed (borders, the pale backgrounds of the semantic colors) the clients
// derive it from a base color with color-mix instead of storing it in the
// theme — that keeps every token value a 6-digit hex a color picker can read
// and write directly, and lets the server validate everything with one regex.
package theme

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/subrewind/subrewind/internal/domain"
)

// Mode is a theme's light/dark mode. It decides native control appearance
// (color-scheme) and whether the dark variants apply in clients: a colorful
// theme on a dark base (solarized) must be marked dark, or clients draw
// light-styled control outlines and overlays on top of it.
type Mode string

const (
	ModeLight Mode = "light"
	ModeDark  Mode = "dark"
)

// Tokens is a set of color tokens: keys are CSS custom property names (with
// --), values are lowercase 6-digit hex. The key set is fixed (see TokenNames),
// no more and no fewer.
type Tokens map[string]string

// Theme is one appearance theme. Names are unique per owner, case-insensitively.
type Theme struct {
	ID      int64
	OwnerID domain.OwnerID
	// Name is the user-chosen name, 1–30 characters after trimming surrounding
	// whitespace (counted in characters). The built-in themes' names are stored
	// here too (fixed "dark / light / solarized"), shown as is and never
	// translated with the UI language.
	Name string
	Mode Mode
	// Tokens is the full token set (not an overlay relative to some base): if a
	// built-in theme is improved later, saved themes must not follow. The cost is
	// predictability — the colors the user saw on save stay the colors forever.
	Tokens Tokens
	// Builtin marks a built-in theme ("dark / light / solarized", seeded by Seed): it
	// cannot be renamed, recolored, or deleted. The protection lives in the
	// application layer (Update / Delete refuse); the repository only stores and
	// loads the flag.
	Builtin   bool
	CreatedAt string
	UpdatedAt string
}

// MaxNameRunes is the name length limit, counted in characters (not bytes): the
// rule has to be explainable to users, and nobody can convert "90 bytes" into
// how many CJK characters that is. Same convention as identity.ValidateUsername.
const MaxNameRunes = 30

// TokenNames is the full list of token names, in the order the editor groups
// them. Changing this list means changing ThemeTokens in api/openapi.yaml and
// THEME_TOKEN_NAMES in the web client at the same time (three copies of one key
// set).
//
// Only independently variable colors belong here: keys whose value is always
// equal within a theme (popover==card, secondary/accent==muted, the three
// *-foreground==foreground, primary-foreground==background) and gray text with
// consumers (muted-foreground) are not in the contract — the web client derives
// them from base colors (the alias block in subrewind-web's styles.css), and
// users should not have to tweak each one. --active is the base color of the
// selected background; it used to share a derivation with --brand (brand's 14%
// pale background) and became a separate token because users wanted to tune the
// selected background on its own.
var TokenNames = []string{
	// backgrounds
	"--background", "--card",
	// text
	"--foreground",
	// primary
	"--primary", "--brand", "--active",
	// semantic
	"--destructive", "--success", "--warning", "--info",
}

// tokenSet is a lookup table over TokenNames.
var tokenSet = func() map[string]struct{} {
	s := make(map[string]struct{}, len(TokenNames))
	for _, n := range TokenNames {
		s[n] = struct{}{}
	}
	return s
}()

// hexPattern accepts only lowercase 6-digit hex. Uppercase is normalized in
// NormalizeTokens; anything still not lowercase by here is rejected — the store
// holds one spelling, so reads never have to guess.
var hexPattern = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// Repository is the persistence port for appearance themes.
type Repository interface {
	// List returns all of the owner's themes in creation order.
	List(ctx domain.Context, owner domain.OwnerID) ([]Theme, error)
	// Save is the only write entry point: insert (ID==0, filling in ID and
	// timestamps) or whole-row update (ID!=0, touching only the owner's own row).
	Save(ctx domain.Context, t *Theme) error
	// DeleteByID deletes one theme; a missing ID or one owned by someone else
	// also returns nil (deletion is idempotent).
	DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) error
}

// NewTheme validates the invariants and builds a theme that is not yet
// persisted (ID 0; Save fills it in). The name is trimmed and token values are
// normalized before being stored; anything invalid yields domain.ErrInvalid
// naming the offending item.
//
// CreatedAt / UpdatedAt stay empty: the repository stamps them on Save.
func NewTheme(owner domain.OwnerID, name string, mode Mode, tokens Tokens) (*Theme, error) {
	t := &Theme{OwnerID: owner, Name: strings.TrimSpace(name), Mode: mode}
	if err := t.SetTokens(tokens); err != nil {
		return nil, err
	}
	if err := t.validateName(t.Name); err != nil {
		return nil, err
	}
	if !validMode(mode) {
		return nil, invalidBecause(fmt.Sprintf("mode must be %q or %q", ModeLight, ModeDark))
	}
	return t, nil
}

func validMode(m Mode) bool { return m == ModeLight || m == ModeDark }

func (t *Theme) validateName(name string) error {
	if name == "" {
		return invalidBecause("name must not be empty")
	}
	if n := utf8.RuneCountInString(name); n > MaxNameRunes {
		return invalidBecause(fmt.Sprintf("name must be at most %d characters", MaxNameRunes))
	}
	return nil
}

// Rename changes the name. In-memory only; persistence goes through Save. An
// invalid name leaves the current one in place and returns the error. Renaming
// to the identical name is allowed (a PATCH carrying only tokens makes the web
// client echo the name back unchanged).
func (t *Theme) Rename(name string) error {
	name = strings.TrimSpace(name)
	if err := t.validateName(name); err != nil {
		return err
	}
	t.Name = name
	return nil
}

// SetMode switches the light/dark mode.
func (t *Theme) SetMode(mode Mode) error {
	if !validMode(mode) {
		return invalidBecause(fmt.Sprintf("mode must be %q or %q", ModeLight, ModeDark))
	}
	t.Mode = mode
	return nil
}

// SetTokens replaces the token set wholesale. Normalize first, then validate:
// the keys must be exactly TokenNames — none missing, none extra. A missing key
// would leave one spot in the client falling back to the default theme's color,
// showing a patch of "some other theme" on the page; an extra key means the
// client's token set and the server's have drifted, which should fail now
// rather than sit in the store waiting to break later.
func (t *Theme) SetTokens(tokens Tokens) error {
	next, err := NormalizeTokens(tokens)
	if err != nil {
		return err
	}
	t.Tokens = next
	return nil
}

// NormalizeTokens returns a validated, normalized copy (the input is not
// modified). Invalid input yields domain.ErrInvalid.
func NormalizeTokens(tokens Tokens) (Tokens, error) {
	if tokens == nil {
		return nil, invalidBecause("tokens must be an object")
	}
	out := make(Tokens, len(tokens))
	for name, value := range tokens {
		if _, ok := tokenSet[name]; !ok {
			return nil, invalidBecause("unknown token " + name)
		}
		v := strings.ToLower(strings.TrimSpace(value))
		if !hexPattern.MatchString(v) {
			return nil, invalidBecause("token " + name + " must be a 6-digit hex color")
		}
		out[name] = v
	}
	for _, name := range TokenNames {
		if _, ok := out[name]; !ok {
			return nil, invalidBecause("missing token " + name)
		}
	}
	return out, nil
}

// RefPrefix is the reference prefix clients use to record which theme is
// selected: a custom theme is referenced as theme:<id>. The built-in dark/light
// themes are referenced as dark / light with no prefix, so they can never
// collide with a custom one.
const RefPrefix = "theme:"

// Ref returns this theme's reference string.
func (t *Theme) Ref() string { return fmt.Sprintf("%s%d", RefPrefix, t.ID) }

// specificInvalid is an error with a specific message that still matches
// domain.ErrInvalid, mirroring the domain package's approach: errors.Is(err,
// domain.ErrInvalid) holds, and the interface layer maps it to 422 as usual.
type specificInvalid struct {
	reason string
}

func (e specificInvalid) Error() string { return e.reason }
func (specificInvalid) Unwrap() error   { return domain.ErrInvalid }

func invalidBecause(reason string) error { return specificInvalid{reason: reason} }
