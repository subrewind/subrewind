// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/search"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// recordingSearcher records the Filter the use case hands to the searcher and
// the call count, to assert the "input → Filter" translation and that a
// rejected request never reached the searcher.
type recordingSearcher struct {
	last  search.Filter
	calls int
}

func (r *recordingSearcher) Search(_ domain.Context, _ *search.Query, f search.Filter) (search.Result, error) {
	r.last, r.calls = f, r.calls+1
	return search.Result{Items: []search.Hit{}}, nil
}

func (r *recordingSearcher) CountCandidates(_ domain.Context, _ *search.Query, f search.Filter) (int64, error) {
	r.last, r.calls = f, r.calls+1
	return 0, nil
}

func scopeService(t *testing.T) (*SearchService, *recordingSearcher) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/scope.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	rec := &recordingSearcher{}
	return NewSearchService(rec, infsq.NewSettingsRepository(db)), rec
}

// Input → Filter translation: DirectoryIDs is passed through verbatim — nil and
// a non-nil empty slice must keep their distinct shapes; normalizing them would
// lose the "empty set".
func TestSearchInputMapsToFilterScope(t *testing.T) {
	svc, rec := scopeService(t)
	cases := []struct {
		name string
		in   SearchInput
	}{
		{"nil directories", SearchInput{Query: "look", Mode: "exact"}},
		{"directory 1", SearchInput{Query: "look", Mode: "exact", DirectoryIDs: []int64{1}}},
	}
	for _, c := range cases {
		before := rec.calls
		if _, err := svc.Search(context.Background(), 1, c.in); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if rec.calls == before {
			t.Fatalf("%s: searcher was not called", c.name)
		}
		got, want := rec.last.DirectoryIDs, c.in.DirectoryIDs
		if (got == nil) != (want == nil) || len(got) != len(want) {
			t.Errorf("%s: Filter.DirectoryIDs = %#v, want %#v (nil-ness must survive)", c.name, got, want)
		}
		if rec.last.TargetLang != "en" {
			t.Errorf("%s: Filter.TargetLang = %q, want the targetLanguage default en", c.name, rec.last.TargetLang)
		}
	}
}

// An empty scope (an explicit empty directory set) → ErrInvalid (422 at the
// interface layer), and the searcher is never touched: it must not silently
// degrade into "search everything".
func TestSearchRejectsEmptyScope(t *testing.T) {
	svc, rec := scopeService(t)
	_, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact", DirectoryIDs: []int64{}})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("empty scope must be ErrInvalid, got %v", err)
	}
	if rec.calls != 0 {
		t.Fatalf("empty scope must be rejected before reaching the searcher, searcher was called %d times", rec.calls)
	}
	// Control: a non-empty directory set is legal and reaches the searcher.
	if _, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact", DirectoryIDs: []int64{1, 2}}); err != nil {
		t.Fatalf("a non-empty directory set must be accepted, got %v", err)
	}
	if rec.calls == 0 || len(rec.last.DirectoryIDs) != 2 {
		t.Fatalf("searcher must have been called with both directories, got calls=%d dirs=%#v", rec.calls, rec.last.DirectoryIDs)
	}
}

// A malformed cursor is a 422, not a first page in disguise.
func TestSearchRejectsMalformedCursor(t *testing.T) {
	svc, rec := scopeService(t)
	_, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact", Cursor: "not-base64!"})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("malformed cursor must be ErrInvalid, got %v", err)
	}
	if rec.calls != 0 {
		t.Fatalf("a malformed cursor must be rejected before the searcher, calls = %d", rec.calls)
	}
	// A well-formed cursor decodes to (rank, id).
	if _, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact", Cursor: encodeCursor(-42, 7)}); err != nil {
		t.Fatalf("valid cursor: %v", err)
	}
	if rec.last.CursorRank != -42 || rec.last.CursorID != 7 {
		t.Errorf("cursor = (%d,%d), want (-42,7)", rec.last.CursorRank, rec.last.CursorID)
	}
}
