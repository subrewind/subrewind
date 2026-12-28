// SPDX-License-Identifier: AGPL-3.0-only

package search

import (
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
)

func TestParseQueryBasic(t *testing.T) {
	q, err := ParseQuery("hello world", ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	if q.HasWildcard {
		t.Error("no wildcard expected")
	}
	if q.Phrase() != "hello world" {
		t.Errorf("phrase = %q", q.Phrase())
	}
}

func TestParseQueryWildcard(t *testing.T) {
	q, err := ParseQuery("you ... me", ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	if !q.HasWildcard {
		t.Fatal("wildcard expected")
	}
	if len(q.Segments) != 3 {
		t.Fatalf("segments = %d", len(q.Segments))
	}
	if !q.Segments[1].IsWildcard || q.Segments[0].Words[0] != "you" || q.Segments[2].Words[0] != "me" {
		t.Errorf("segments wrong: %+v", q.Segments)
	}
}

func TestParseQueryEdgeOfWildcards(t *testing.T) {
	// Leading/trailing wildcards are dropped: `... go ...` → only go.
	q, err := ParseQuery("... go ...", ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	if q.HasWildcard {
		t.Error("leading/trailing wildcards must be trimmed")
	}
	if q.Phrase() != "go" {
		t.Errorf("phrase = %q", q.Phrase())
	}
	// Four dots and the ellipsis character are both wildcards.
	if _, err := ParseQuery("a .... b", ModeExact); err != nil {
		t.Errorf("four dots should work: %v", err)
	}
	if _, err := ParseQuery("a … b", ModeExact); err != nil {
		t.Errorf("ellipsis should work: %v", err)
	}
	// Two dots are literal text.
	q2, err := ParseQuery("a .. b", ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	if q2.HasWildcard {
		t.Error("two dots are literal text")
	}
}

func TestParseQueryInvalid(t *testing.T) {
	for _, bad := range []string{"", "   ", "...", "……", "... ..."} {
		if _, err := ParseQuery(bad, ModeExact); err != domain.ErrInvalid {
			t.Errorf("ParseQuery(%q) must be ErrInvalid, got %v", bad, err)
		}
	}
}

func TestCoarseLimit(t *testing.T) {
	q, _ := ParseQuery("hello", ModeExact)
	if q.CoarseLimit() != 5000 {
		t.Error("exact limit = 5000")
	}
	q, _ = ParseQuery("a ... b", ModeExact)
	if q.CoarseLimit() != 2000 {
		t.Error("wildcard limit = 2000")
	}
}

func TestCursorPack(t *testing.T) {
	// Encode/decode roundtrip.
	for _, c := range [][2]int64{{0, 0}, {-123456789, 42}, {987654321, 1}, {-1, -1}} {
		pack := EncodeCursorPack(c[0], c[1])
		r, id, ok := DecodeCursorPack(pack)
		if !ok || r != c[0] || id != c[1] {
			t.Errorf("roundtrip failed: %v -> %q -> %v %v %v", c, pack, r, id, ok)
		}
	}
	// Malformed cursors.
	for _, bad := range []string{"", "abc", "1:", ":2", "1:2:3", "x:y"} {
		if _, _, ok := DecodeCursorPack(bad); ok {
			t.Errorf("DecodeCursorPack(%q) must fail", bad)
		}
	}
}

// nil and empty DirectoryIDs both have len 0 but mean opposite things: nil is
// "unrestricted", empty is "nothing". A len()==0 implementation of ScopeEmpty
// would flag every unrestricted search as invalid; a nil-only check would let
// the empty set through and search everything. Both regressions are pinned.
func TestScopeEmptyNilVsEmptySlice(t *testing.T) {
	if ScopeEmpty(Filter{}) {
		t.Error("nil DirectoryIDs means unrestricted and must not be an empty scope")
	}
	if ScopeEmpty(Filter{DirectoryIDs: []int64{3}}) {
		t.Error("a non-empty directory set must not be an empty scope")
	}
	if !ScopeEmpty(Filter{DirectoryIDs: []int64{}}) {
		t.Error("an explicitly empty directory set is an empty scope")
	}
}
