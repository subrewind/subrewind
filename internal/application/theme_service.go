// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"errors"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/theme"
)

// ThemeService is the theme use case: list / create / update / delete, plus
// seeding presets for new users.
//
// Create and Update are each a single Save with no transaction: aggregate
// writes have one entry point and one statement is atomic in itself.
type ThemeService struct {
	repo theme.Repository
}

// NewThemeService builds the theme use case. A nil repo (a trimmed wiring
// without the theme tables) makes every method return ErrUnsupported instead of
// silently acting as "no themes": incomplete wiring should surface immediately.
func NewThemeService(repo theme.Repository) *ThemeService { return &ThemeService{repo: repo} }

// List returns all themes of an owner. An empty list is seeded with the preset
// themes before returning: users upgraded from an older build never went
// through bootstrap, and the theme panel should show presets on first open, not
// a blank page. A seeding failure does not change the return (an old empty list
// is fine); it retries next time.
func (s *ThemeService) List(ctx domain.Context, owner domain.OwnerID) ([]theme.Theme, error) {
	if s.repo == nil {
		return nil, domain.ErrUnsupported
	}
	ts, err := s.repo.List(ctx, owner)
	if err != nil {
		return nil, err
	}
	if len(ts) == 0 {
		if err := s.Seed(ctx, owner); err != nil {
			return ts, nil
		}
		return s.repo.List(ctx, owner)
	}
	return ts, nil
}

// Create adds a theme. A duplicate name (case-insensitive) yields
// domain.ErrConflict.
func (s *ThemeService) Create(ctx domain.Context, owner domain.OwnerID, name string, mode theme.Mode, tokens theme.Tokens) (*theme.Theme, error) {
	if s.repo == nil {
		return nil, domain.ErrUnsupported
	}
	t, err := theme.NewTheme(owner, name, mode, tokens)
	if err != nil {
		return nil, err
	}
	if err := s.repo.Save(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

// Update patches a theme. nil fields in the patch are left alone; non-nil
// tokens replace them wholesale. Missing or foreign themes yield
// domain.ErrNotFound; builtin themes are read-only and yield
// domain.ErrForbidden.
func (s *ThemeService) Update(ctx domain.Context, owner domain.OwnerID, id int64, name *string, mode *theme.Mode, tokens theme.Tokens) (*theme.Theme, error) {
	if s.repo == nil {
		return nil, domain.ErrUnsupported
	}
	t, err := s.find(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if t.Builtin {
		return nil, domain.ErrForbidden
	}
	if name != nil {
		if err := t.Rename(*name); err != nil {
			return nil, err
		}
	}
	if mode != nil {
		if err := t.SetMode(*mode); err != nil {
			return nil, err
		}
	}
	if tokens != nil {
		if err := t.SetTokens(tokens); err != nil {
			return nil, err
		}
	}
	if err := s.repo.Save(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

// Delete removes one theme. A missing or foreign theme still returns nil
// (delete is idempotent); builtin themes yield domain.ErrForbidden. DeleteByID
// is idempotent by itself, but builtin protection needs the lookup first: the
// idempotent semantics only cover "does not exist" and must not swallow
// "builtin" as success.
func (s *ThemeService) Delete(ctx domain.Context, owner domain.OwnerID, id int64) error {
	if s.repo == nil {
		return domain.ErrUnsupported
	}
	t, err := s.find(ctx, owner, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil // same semantics as idempotent delete: missing (incl. someone else's id) → success, no-op
		}
		return err
	}
	if t.Builtin {
		return domain.ErrForbidden
	}
	return s.repo.DeleteByID(ctx, owner, id)
}

// Seed writes the three builtin themes (dark / light / solarized, see
// BuiltinThemes) for an owner. Idempotent: a preset whose name already exists
// is skipped, and since users cannot edit builtin themes this check cannot be
// defeated by user actions. When called inside a transaction it reuses the
// outer one (WithTx is safe to nest).
//
// The idempotency check compares names via lower (ASCII-only folding), the same
// rule as the unique index themes_owner_name's COLLATE NOCASE. strings.ToLower
// would fold non-ASCII too, judging names as "already exists" that the database
// does not have.
func (s *ThemeService) Seed(ctx domain.Context, owner domain.OwnerID) error {
	if s.repo == nil {
		return domain.ErrUnsupported
	}
	existing, err := s.repo.List(ctx, owner)
	if err != nil {
		return err
	}
	have := make(map[string]struct{}, len(existing))
	for _, t := range existing {
		have[lower(t.Name)] = struct{}{}
	}
	for _, p := range BuiltinThemes {
		if _, ok := have[lower(p.Name)]; ok {
			continue
		}
		t, err := theme.NewTheme(owner, p.Name, p.Mode, p.Tokens)
		if err != nil {
			// Builtin palettes are code constants; an invalid one here is a
			// defect that should have been caught at compile time.
			return err
		}
		t.Builtin = true
		if err := s.repo.Save(ctx, t); err != nil {
			if errors.Is(err, domain.ErrConflict) {
				continue // concurrent bootstrap / first List: the other side just inserted the same name, not an error
			}
			return err
		}
	}
	return nil
}

// find looks a theme up by ID within an owner's themes; a miss yields
// ErrNotFound (foreign and nonexistent IDs are treated alike, not leaking
// existence).
func (s *ThemeService) find(ctx domain.Context, owner domain.OwnerID, id int64) (*theme.Theme, error) {
	ts, err := s.repo.List(ctx, owner)
	if err != nil {
		return nil, err
	}
	for i := range ts {
		if ts[i].ID == id {
			return &ts[i], nil
		}
	}
	return nil, domain.ErrNotFound
}

// lower folds ASCII uppercase letters to lowercase and leaves every other byte
// untouched — the same rule as SQLite's COLLATE NOCASE (which is also
// ASCII-only). strings.ToLower would fold non-ASCII too and diverge from the
// index, producing "Seed thinks it exists, the index says it does not".
func lower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// BuiltinThemes are the three themes seeded into the database (Seed sets the
// builtin flag; the slice order is the display order). Names are English and
// shown as is, not translated with the UI language (a theme name is a proper
// noun, the same as the names users type for their own themes); the palettes
// are compiled in, visible as soon as the software is installed (bootstrap).
// Dark and light mirror the same-named blocks in the web client's themes.css —
// the two must stay in sync: the CSS only backstops the bootstrap script's
// first frame, runtime rendering reads these rows. Solarized is the Solarized
// dark cyan palette. Dark always comes first: it is the web client's default
// and fallback theme.
var BuiltinThemes = []struct {
	Name   string
	Mode   theme.Mode
	Tokens theme.Tokens
}{
	{
		Name: "dark", Mode: theme.ModeDark,
		Tokens: theme.Tokens{
			"--background": "#0a0a0a", "--card": "#171717", "--foreground": "#fafafa",
			"--primary": "#5040ba", "--brand": "#709bff", "--active": "#1e1e20",
			"--destructive": "#ff6467", "--success": "#4ade80", "--warning": "#facc15", "--info": "#60a5fa",
		},
	},
	{
		Name: "light", Mode: theme.ModeLight,
		Tokens: theme.Tokens{
			"--background": "#ffffff", "--card": "#e0efff", "--foreground": "#0a0a0a",
			"--primary": "#005da2", "--brand": "#0074ad", "--active": "#cce9ff",
			"--destructive": "#e7000b", "--success": "#16a34a", "--warning": "#a16207", "--info": "#2563eb",
		},
	},
	{
		Name: "solarized", Mode: theme.ModeDark,
		Tokens: theme.Tokens{
			"--background": "#002b36", "--card": "#023643", "--foreground": "#ffffff",
			"--primary": "#02699c", "--brand": "#ffff00", "--active": "#07202c",
			"--destructive": "#fedbdb", "--success": "#b1f5ca", "--warning": "#fde252", "--info": "#dee4fe",
		},
	},
}
