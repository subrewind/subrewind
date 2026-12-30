// SPDX-License-Identifier: AGPL-3.0-only

package library

import "testing"

// Containment is per segment: a shared prefix is not containment.
func TestIsWithin(t *testing.T) {
	cases := []struct {
		root, child string
		want        bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b", "/a/b/c", true},
		{"/a/b", "/a/bc", false},
		{"/a/b", "/a", false},
		{"/a/b", "/x/a/b", false},
		{"/", "/", true},
		{"/", "/etc", true},
		{"/", "", false},
	}
	for _, tc := range cases {
		if got := IsWithin(tc.root, tc.child); got != tc.want {
			t.Errorf("IsWithin(%q, %q) = %v, want %v", tc.root, tc.child, got, tc.want)
		}
	}
}

// WithinAny answers with the matching root, which is how Browse tells "this
// path is a root" (root == path) from "this path is below one".
func TestWithinAny(t *testing.T) {
	roots := []string{"/a/b", "/c"}
	if got := WithinAny(roots, "/c/d"); got != "/c" {
		t.Errorf("below second root: got %q, want /c", got)
	}
	if got := WithinAny(roots, "/a/b"); got != "/a/b" {
		t.Errorf("exactly a root: got %q, want /a/b", got)
	}
	if got := WithinAny(roots, "/a/bc"); got != "" {
		t.Errorf("prefix only: got %q, want empty", got)
	}
	if got := WithinAny(nil, "/"); got != "" {
		t.Errorf("no roots: got %q, want empty", got)
	}
}

func TestCleanAbsolute(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/a/b/", "/a/b"},
		{"/a//b", "/a/b"},
		{"/a/./b", "/a/b"},
		{"/a/../b", "/b"},
		{"/", "/"},
		{"//", "/"},
		{"a/b", "a/b"},
		{"", "."},
	}
	for _, tc := range cases {
		if got := CleanAbsolute(tc.in); got != tc.want {
			t.Errorf("CleanAbsolute(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsHiddenName(t *testing.T) {
	for name, want := range map[string]bool{".hidden": true, ".": true, "..": true, "visible": false, "a.b": false} {
		if got := IsHiddenName(name); got != want {
			t.Errorf("IsHiddenName(%q) = %v, want %v", name, got, want)
		}
	}
}
