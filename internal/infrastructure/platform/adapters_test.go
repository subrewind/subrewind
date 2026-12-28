// SPDX-License-Identifier: AGPL-3.0-only

package platform

import (
	"testing"

	"github.com/subrewind/subrewind/internal/domain/online"
)

// The registry looks adapters up by platform name; an unregistered platform
// returns false instead of panicking.
func TestAdapters_Get(t *testing.T) {
	for _, name := range []string{"bilibili", "youtube"} {
		a, ok := Adapters.Get(name)
		if !ok {
			t.Fatalf("Adapters lacks %s", name)
		}
		if a.Platform() != name {
			t.Errorf("Get(%q).Platform() = %q", name, a.Platform())
		}
	}
	for _, name := range []string{"", "vimeo", "BILIBILI"} {
		if a, ok := Adapters.Get(name); ok {
			t.Errorf("Adapters.Get(%q) must not match, got %T", name, a)
		}
	}
}

// All and Get must cover the same set of platforms: the iterating side (Parse,
// RoundTrip) and the key-lookup side must not each keep their own list.
func TestAdapters_AllMatchesGet(t *testing.T) {
	seen := map[string]bool{}
	for _, a := range Adapters.All() {
		seen[a.Platform()] = true
		if _, ok := Adapters.Get(a.Platform()); !ok {
			t.Errorf("%s from All() cannot be looked up", a.Platform())
		}
	}
	for _, name := range []string{"bilibili", "youtube"} {
		if !seen[name] {
			t.Errorf("All() is missing %s", name)
		}
	}
}

// Parse dispatches a URL to a platform: with the domains swapped, both URLs
// must fail to be recognised, so neither side matches loosely.
func TestAdapters_Parse_Dispatch(t *testing.T) {
	if _, _, ok := Adapters.Parse("https://www.bilibili.com/video/BV1xx411c7mD/?p=2"); !ok {
		t.Fatal("bilibili URL not recognised")
	}
	if _, _, ok := Adapters.Parse("https://www.youtube.com/watch?v=dQw4w9WgXcQ"); !ok {
		t.Fatal("youtube URL not recognised")
	}
	if _, _, ok := Adapters.Parse("https://www.youtube.com/video/BV1xx411c7mD/?p=2"); ok {
		t.Error("a bilibili path under the youtube domain must not be recognised")
	}
	if _, _, ok := Adapters.Parse("https://www.bilibili.com/watch?v=dQw4w9WgXcQ"); ok {
		t.Error("a youtube path under the bilibili domain must not be recognised")
	}
	if _, _, ok := Adapters.Parse("not a url"); ok {
		t.Error("a non-URL must not be recognised")
	}
}

// Over every adapter: PlaybackURL output must parse back to the same Ref
// (round trip), and both kinds of parameters must be present. A new platform is
// covered by these assertions automatically.
func TestAdapters_PlaybackURL_RoundTrip(t *testing.T) {
	for _, a := range Adapters.All() {
		ref := online.Ref{PlatformVideoID: "BV1xx411c7mD", Part: 2}
		if a.Platform() == "youtube" {
			ref = online.Ref{PlatformVideoID: "dQw4w9WgXcQ", Part: 1}
		}
		u := a.PlaybackURL(ref, 1500, 4820)
		if !contains(u, "&t=1&") && !contains(u, "?t=1&") {
			t.Errorf("%s: %q lacks the rounded-down position parameter t=1", a.Platform(), u)
		}
		if !contains(u, "subrewind_ab=1500,4820") {
			t.Errorf("%s: %q lacks the loop parameter", a.Platform(), u)
		}
		got, ok := a.Parse(u)
		if !ok || got != ref {
			t.Errorf("%s: PlaybackURL output does not round-trip: %q → %+v (ok %v)", a.Platform(), u, got, ok)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
