// SPDX-License-Identifier: AGPL-3.0-only

package online

import (
	"errors"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
)

func validVideoArgs() (domain.OwnerID, string, string, int, string, string) {
	return 7, "bilibili", "BV1xx411c7mD", 2, "https://www.bilibili.com/video/BV1xx411c7mD?p=2", "【官方双语】GCC 优化入门"
}

func TestNewVideoRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		mut  func(p *string, id *string, part *int, url *string, title *string)
	}{
		{"blank platform", func(p *string, _ *string, _ *int, _ *string, _ *string) { *p = " \t " }},
		{"blank platform video id", func(_ *string, id *string, _ *int, _ *string, _ *string) { *id = "" }},
		{"part zero", func(_ *string, _ *string, part *int, _ *string, _ *string) { *part = 0 }},
		{"part negative", func(_ *string, _ *string, part *int, _ *string, _ *string) { *part = -1 }},
		{"blank page url", func(_ *string, _ *string, _ *int, url *string, _ *string) { *url = "\n" }},
		{"blank title", func(_ *string, _ *string, _ *int, _ *string, title *string) { *title = " " }},
		{"title over 500 runes", func(_ *string, _ *string, _ *int, _ *string, title *string) { *title = strings.Repeat("字", 501) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, platform, id, part, url, title := validVideoArgs()
			tc.mut(&platform, &id, &part, &url, &title)
			v, err := NewVideo(owner, platform, id, part, url, title)
			if !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("err = %v, want domain.ErrInvalid", err)
			}
			if v.ID != 0 {
				t.Fatalf("rejected video must not carry an ID, got %d", v.ID)
			}
		})
	}
}

// Boundary: exactly 500 characters are valid, 501 are not; the count is in
// runes, not bytes — 500 CJK characters are 1500 bytes.
func TestNewVideoTitleLengthCountsRunes(t *testing.T) {
	owner, platform, id, part, url, _ := validVideoArgs()
	if _, err := NewVideo(owner, platform, id, part, url, strings.Repeat("字", 500)); err != nil {
		t.Fatalf("exactly 500 runes must be accepted, got %v", err)
	}
	if _, err := NewVideo(owner, platform, id, part, url, strings.Repeat("字", 501)); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("501 runes must be rejected (bytes would have rejected far earlier), got %v", err)
	}
	// Mixed: ASCII and CJK both count as one character each.
	mixed := strings.Repeat("a", 250) + strings.Repeat("好", 250)
	if _, err := NewVideo(owner, platform, id, part, url, mixed); err != nil {
		t.Fatalf("250 ascii + 250 cjk = 500 runes must be accepted, got %v", err)
	}
}

// Valid input: fields land on the aggregate trimmed, ID is 0 (not persisted).
func TestNewVideoAcceptsValidInput(t *testing.T) {
	owner, platform, id, part, url, title := validVideoArgs()
	v, err := NewVideo(owner, "  "+platform+" ", " "+id+" ", part, url, "  "+title+"\n")
	if err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	if v.OwnerID != owner || v.Platform != platform || v.PlatformVideoID != id || v.Part != part ||
		v.PageURL != url || v.Title != title {
		t.Fatalf("fields = %+v, want trimmed values", v)
	}
	if v.ID != 0 {
		t.Fatalf("new video must have ID 0, got %d", v.ID)
	}
	if v.CreatedAt != "" || v.UpdatedAt != "" {
		t.Fatalf("timestamps are stamped by the repository, must be empty here: %q %q", v.CreatedAt, v.UpdatedAt)
	}
}

// Rename: a valid title takes effect; an invalid one returns ErrInvalid and
// leaves the value untouched (a failed write must not leave a half-done state).
func TestRename(t *testing.T) {
	owner, platform, id, part, url, title := validVideoArgs()
	v, err := NewVideo(owner, platform, id, part, url, title)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Rename("  新标题  "); err != nil {
		t.Fatalf("valid rename rejected: %v", err)
	}
	if v.Title != "新标题" {
		t.Fatalf("title = %q, want trimmed new title", v.Title)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("字", 501)} {
		if err := v.Rename(bad); !errors.Is(err, domain.ErrInvalid) {
			t.Fatalf("Rename(%q...) err = %v, want ErrInvalid", firstRunes(bad), err)
		}
		if v.Title != "新标题" {
			t.Fatalf("failed Rename must leave title untouched, got %q", v.Title)
		}
	}
	// Renaming to the same title is still a success: the caller need not compare first.
	if err := v.Rename("新标题"); err != nil || v.Title != "新标题" {
		t.Fatalf("idempotent rename: title=%q err=%v", v.Title, err)
	}
}

func firstRunes(s string) string {
	if r := []rune(s); len(r) > 8 {
		return string(r[:8]) + "…"
	}
	return s
}
