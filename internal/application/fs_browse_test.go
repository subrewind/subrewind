// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// browseDirLister is the directory list the picker reads: the owner's
// registered paths, in the order the repository would return them.
type browseDirLister struct {
	paths []library.MediaPath
}

func (l *browseDirLister) List(_ domain.Context, _ domain.OwnerID) ([]library.MediaDirectory, error) {
	out := make([]library.MediaDirectory, 0, len(l.paths))
	for _, p := range l.paths {
		out = append(out, library.MediaDirectory{Path: p})
	}
	return out, nil
}

// mkdirAll creates base/elems... (each test passes its t.TempDir() as base) and
// returns the full path.
func mkdirAll(t *testing.T, base string, elems ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{base}, elems...)...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func entryNames(res *library.BrowseResult) []string {
	names := make([]string, 0, len(res.Entries))
	for _, e := range res.Entries {
		names = append(names, e.Name)
	}
	return names
}

func rootPaths(roots []library.BrowseRoot) []string {
	paths := make([]string, 0, len(roots))
	for _, r := range roots {
		paths = append(paths, r.Path)
	}
	return paths
}

// Nothing registered and no candidate: an empty list, not an error — the page
// then asks for the path by hand.
func TestFsBrowseRootsEmptyWhenNothingRegisteredAndNoCandidates(t *testing.T) {
	svc := NewFsBrowseService(&browseDirLister{}, nil)
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if roots == nil || len(roots) != 0 {
		t.Errorf("roots = %v, want empty non-nil slice", roots)
	}
}

func TestFsBrowseRootsListsExistingCandidates(t *testing.T) {
	base := t.TempDir()
	movies := mkdirAll(t, base, "Movies")
	media := filepath.Join(base, "Media") // does not exist
	downloads := mkdirAll(t, base, "Downloads")
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{
		{Path: downloads, Kind: library.RootKindDownloads},
		{Path: media, Kind: library.RootKindMedia},
		{Path: movies, Kind: library.RootKindMovies},
	})
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	// Ordered by kind (movies, downloads), the missing candidate is absent.
	want := []string{movies, downloads}
	if got := rootPaths(roots); !equalStrings(got, want) {
		t.Fatalf("roots = %v, want %v", got, want)
	}
	if roots[0].Kind != library.RootKindMovies || roots[0].Label != "Movies" || roots[0].Registered {
		t.Errorf("first root = %+v, want kind=movies label=Movies registered=false", roots[0])
	}
}

// A registered directory that is also a candidate is listed once, as the
// registered entry (it comes first and carries the flag the client shows).
func TestFsBrowseRootsDeduplicatesRegisteredCandidate(t *testing.T) {
	movies := mkdirAll(t, t.TempDir(), "Movies")
	svc := NewFsBrowseService(
		&browseDirLister{paths: []library.MediaPath{library.MediaPath(movies)}},
		[]library.BrowseCandidate{{Path: movies, Kind: library.RootKindMovies}},
	)
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 {
		t.Fatalf("roots = %v, want exactly one", rootPaths(roots))
	}
	if roots[0].Kind != library.RootKindRegistered || !roots[0].Registered {
		t.Errorf("root = %+v, want registered kind and flag", roots[0])
	}
}

func TestFsBrowseRootsPutsRegisteredFirst(t *testing.T) {
	base := t.TempDir()
	a := mkdirAll(t, base, "a")
	b := mkdirAll(t, base, "b")
	svc := NewFsBrowseService(
		&browseDirLister{paths: []library.MediaPath{library.MediaPath(b), library.MediaPath(a)}},
		[]library.BrowseCandidate{{Path: a, Kind: library.RootKindMedia}},
	)
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{b, a}
	if got := rootPaths(roots); !equalStrings(got, want) {
		t.Fatalf("roots = %v, want %v (registered in list order, candidate deduplicated)", got, want)
	}
}

func TestFsBrowseRootsSkipsNonDirectoryCandidate(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "Movies")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: file, Kind: library.RootKindMovies}})
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 0 {
		t.Errorf("roots = %v, want none (candidate is a file)", rootPaths(roots))
	}
}

// The security property: from a root one may go down, never up or sideways.
func TestFsBrowseDescendsOnlyBelowRoot(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root", "sub")
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})

	if _, err := svc.Browse(context.Background(), 1, root); err != nil {
		t.Fatalf("browse root: %v", err)
	}
	for _, p := range []string{filepath.Dir(root), base} {
		_, err := svc.Browse(context.Background(), 1, p)
		if !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("browse %q: err = %v, want ErrForbidden", p, err)
		}
	}
}

// A registered directory is a root of its own; no candidate needed.
func TestFsBrowseAcceptsRegisteredSubdirectory(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "lib")
	mkdirAll(t, root, "show", "season")
	svc := NewFsBrowseService(
		&browseDirLister{paths: []library.MediaPath{library.MediaPath(root)}},
		nil,
	)
	res, err := svc.Browse(context.Background(), 1, filepath.Join(root, "show"))
	if err != nil {
		t.Fatal(err)
	}
	if got := entryNames(res); !equalStrings(got, []string{"season"}) {
		t.Errorf("entries = %v, want [season]", got)
	}
}

func TestFsBrowseRejectsDotDotEscape(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root")
	mkdirAll(t, base, "sibling")
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})
	_, err := svc.Browse(context.Background(), 1, filepath.Join(root, "..", "sibling"))
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

func TestFsBrowseRejectsRelativeAndEmpty(t *testing.T) {
	svc := NewFsBrowseService(&browseDirLister{}, nil)
	if _, err := svc.Browse(context.Background(), 1, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("empty path: err = %v, want ErrInvalid", err)
	}
	_, err := svc.Browse(context.Background(), 1, "videos/tv")
	if !errors.Is(err, domain.ErrInvalid) || err.Error() == domain.ErrInvalid.Error() {
		t.Errorf("relative path: err = %v, want ErrInvalid with a reason", err)
	}
}

func TestFsBrowseNotFoundAndNotDirectory(t *testing.T) {
	root := mkdirAll(t, t.TempDir(), "root")
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})

	if _, err := svc.Browse(context.Background(), 1, filepath.Join(root, "gone")); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing inside root: err = %v, want ErrNotFound", err)
	}
	if _, err := svc.Browse(context.Background(), 1, file); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("file inside root: err = %v, want ErrInvalid", err)
	}
}

func TestFsBrowseFiltersHiddenAndSymlinks(t *testing.T) {
	root := t.TempDir()
	mkdirAll(t, root, ".hidden")
	mkdirAll(t, root, "visible")
	if err := os.WriteFile(filepath.Join(root, "file.mp4"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "visible"), filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks not supported here: %v", err)
	}
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})
	res, err := svc.Browse(context.Background(), 1, root)
	if err != nil {
		t.Fatal(err)
	}
	if got := entryNames(res); !equalStrings(got, []string{"visible"}) {
		t.Errorf("entries = %v, want [visible]", got)
	}
}

func TestFsBrowseMarksRegisteredEntries(t *testing.T) {
	root := t.TempDir()
	a := mkdirAll(t, root, "a")
	mkdirAll(t, root, "b")
	svc := NewFsBrowseService(
		&browseDirLister{paths: []library.MediaPath{library.MediaPath(a)}},
		[]library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}},
	)
	res, err := svc.Browse(context.Background(), 1, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		want := e.Name == "a"
		if e.Registered != want {
			t.Errorf("%s: registered = %v, want %v", e.Name, e.Registered, want)
		}
	}
}

func TestFsBrowseParentPathIsEmptyAtRoot(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root")
	mkdirAll(t, root, "sub")
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})

	atRoot, err := svc.Browse(context.Background(), 1, root)
	if err != nil {
		t.Fatal(err)
	}
	if atRoot.ParentPath != "" {
		t.Errorf("at root: parent = %q, want empty", atRoot.ParentPath)
	}
	below, err := svc.Browse(context.Background(), 1, filepath.Join(root, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if below.ParentPath != root {
		t.Errorf("below root: parent = %q, want %q", below.ParentPath, root)
	}
}

// A trailing slash on a root is the root, not a child with an empty parent.
func TestFsBrowseTreatsTrailingSlashAsRoot(t *testing.T) {
	root := mkdirAll(t, t.TempDir(), "root")
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})
	res, err := svc.Browse(context.Background(), 1, root+"/")
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != root || res.ParentPath != "" {
		t.Errorf("path/parent = %q/%q, want %q/\"\"", res.Path, res.ParentPath, root)
	}
}

func TestFsBrowsePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not apply")
	}
	root := mkdirAll(t, t.TempDir(), "root")
	locked := mkdirAll(t, root, "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})
	_, err := svc.Browse(context.Background(), 1, locked)
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
	if errors.Is(err, fs.ErrPermission) {
		t.Errorf("the raw fs error must not leak past the use case: %v", err)
	}
}

// The deadline gives up on a listing that never answers.
func TestFsBrowseTimesOut(t *testing.T) {
	root := mkdirAll(t, t.TempDir(), "root")
	svc := NewFsBrowseService(&browseDirLister{}, []library.BrowseCandidate{{Path: root, Kind: library.RootKindMovies}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.Browse(ctx, 1, root)
	if !errors.Is(err, ErrBrowseTimeout) {
		t.Fatalf("err = %v, want ErrBrowseTimeout", err)
	}
}

// DefaultBrowseCandidates must never produce a relative path, and a home
// directory that cannot be determined must not panic or add "~".
func TestDefaultBrowseCandidatesAreAbsolute(t *testing.T) {
	t.Setenv("HOME", "")
	for _, c := range DefaultBrowseCandidates() {
		if !filepath.IsAbs(c.Path) {
			t.Errorf("candidate %q is not absolute", c.Path)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cands := DefaultBrowseCandidates()
	if len(cands) < 4 {
		t.Fatalf("candidates = %v, want the four home folders", cands)
	}
	// The home directory itself is never a candidate: listing it would expose
	// ~/Library, ~/.ssh …
	for _, c := range cands {
		if !filepath.IsAbs(c.Path) {
			t.Errorf("candidate %q is not absolute", c.Path)
		}
		if c.Kind != library.RootKindVolume && c.Path == home {
			t.Errorf("candidate %q must be a media folder, not the home", c.Path)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
