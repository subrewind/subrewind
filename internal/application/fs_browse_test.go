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

// unconfined is the bare-metal picker: starting points only, no boundary.
func unconfined(lister *browseDirLister, cands ...library.BrowseCandidate) *FsBrowseService {
	return NewFsBrowseService(lister, cands, nil)
}

// confined is the container picker: the configured roots are the boundary and
// the only starting points besides registered directories.
func confined(lister *browseDirLister, roots ...string) *FsBrowseService {
	return NewFsBrowseService(lister, nil, roots)
}

// ---- starting points -------------------------------------------------------

func TestFsBrowseRootsEmptyWhenNothingRegisteredAndNoCandidates(t *testing.T) {
	roots, err := unconfined(&browseDirLister{}).Roots(context.Background(), 1)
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
	svc := unconfined(&browseDirLister{},
		library.BrowseCandidate{Path: downloads, Kind: library.RootKindDownloads},
		library.BrowseCandidate{Path: media, Kind: library.RootKindMedia},
		library.BrowseCandidate{Path: movies, Kind: library.RootKindMovies},
	)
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

// Registered directories are starting points, listed first and flagged — not
// boundaries. A candidate with the same path appears once, as registered.
func TestFsBrowseRootsPutsRegisteredFirstAndDeduplicates(t *testing.T) {
	base := t.TempDir()
	a := mkdirAll(t, base, "a")
	b := mkdirAll(t, base, "b")
	svc := unconfined(&browseDirLister{paths: []library.MediaPath{library.MediaPath(b), library.MediaPath(a)}},
		library.BrowseCandidate{Path: a, Kind: library.RootKindMedia},
	)
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{b, a}
	if got := rootPaths(roots); !equalStrings(got, want) {
		t.Fatalf("roots = %v, want %v (registered in list order, candidate deduplicated)", got, want)
	}
	for _, r := range roots[:2] {
		if r.Kind != library.RootKindRegistered || !r.Registered {
			t.Errorf("root %+v must be registered kind and flagged", r)
		}
	}
}

func TestFsBrowseRootsSkipsNonDirectoryCandidate(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "Movies")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	roots, err := unconfined(&browseDirLister{}, library.BrowseCandidate{Path: file, Kind: library.RootKindMovies}).Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 0 {
		t.Errorf("roots = %v, want none (candidate is a file)", rootPaths(roots))
	}
}

// Confined: the configured roots are the starting points, as kind=configured;
// a configured root that does not exist is left out; registered directories
// still come first.
func TestFsBrowseRootsConfinedListsConfiguredRoots(t *testing.T) {
	base := t.TempDir()
	media := mkdirAll(t, base, "media")
	reg := mkdirAll(t, base, "elsewhere", "registered")
	svc := confined(&browseDirLister{paths: []library.MediaPath{library.MediaPath(reg)}},
		media, filepath.Join(base, "gone"))
	roots, err := svc.Roots(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rootPaths(roots), []string{reg, media}; !equalStrings(got, want) {
		t.Fatalf("roots = %v, want %v", got, want)
	}
	if roots[1].Kind != library.RootKindConfigured || roots[1].Label != "media" {
		t.Errorf("configured root = %+v", roots[1])
	}
}

// ---- the boundary ----------------------------------------------------------

// The security property of a confined picker: from a root one may go down,
// never up or sideways.
func TestFsBrowseConfinedDescendsOnlyBelowRoot(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root", "sub")
	svc := confined(&browseDirLister{}, root)
	ctx := context.Background()

	if _, err := svc.Browse(ctx, 1, root); err != nil {
		t.Fatalf("browse root: %v", err)
	}
	for _, p := range []string{filepath.Dir(root), base, "/"} {
		_, err := svc.Browse(ctx, 1, p)
		if !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("browse %q: err = %v, want ErrForbidden", p, err)
		}
	}
}

func TestFsBrowseConfinedRejectsDotDotEscape(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root")
	mkdirAll(t, base, "sibling")
	svc := confined(&browseDirLister{}, root)
	_, err := svc.Browse(context.Background(), 1, filepath.Join(root, "..", "sibling"))
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
}

// A registered directory does not widen a confined picker.
func TestFsBrowseConfinedIgnoresRegisteredDirectoriesAsRoots(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root")
	reg := mkdirAll(t, base, "outside")
	svc := confined(&browseDirLister{paths: []library.MediaPath{library.MediaPath(reg)}}, root)
	_, err := svc.Browse(context.Background(), 1, reg)
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("browse registered dir outside roots: err = %v, want ErrForbidden", err)
	}
}

// Unconfined (bare metal): any absolute path is accepted, in particular the
// parent of a registered directory — the place a sibling show lives.
func TestFsBrowseUnconfinedAcceptsAnyAbsolutePath(t *testing.T) {
	base := t.TempDir()
	reg := mkdirAll(t, base, "tv", "show")
	mkdirAll(t, base, "tv", "other show")
	svc := unconfined(&browseDirLister{paths: []library.MediaPath{library.MediaPath(reg)}})
	res, err := svc.Browse(context.Background(), 1, filepath.Dir(reg))
	if err != nil {
		t.Fatalf("browse parent of registered dir: %v", err)
	}
	if got := entryNames(res); !equalStrings(got, []string{"other show", "show"}) {
		t.Errorf("entries = %v, want [other show show]", got)
	}
	// The registered child is flagged, the sibling is not.
	for _, e := range res.Entries {
		if want := e.Name == "show"; e.Registered != want {
			t.Errorf("%s: registered = %v, want %v", e.Name, e.Registered, want)
		}
	}
}

// ---- parent ----------------------------------------------------------------

func TestFsBrowseParentPathEmptyAtConfinedRootAndAtFilesystemRoot(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root")
	mkdirAll(t, root, "sub")
	svc := confined(&browseDirLister{}, root)
	ctx := context.Background()

	atRoot, err := svc.Browse(ctx, 1, root)
	if err != nil {
		t.Fatal(err)
	}
	if atRoot.ParentPath != "" {
		t.Errorf("at confined root: parent = %q, want empty (its parent is outside)", atRoot.ParentPath)
	}
	below, err := svc.Browse(ctx, 1, filepath.Join(root, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if below.ParentPath != root {
		t.Errorf("below root: parent = %q, want %q", below.ParentPath, root)
	}

	// Unconfined: a starting point has a parent (going up is how one reaches
	// siblings); only the file system root has none.
	if _, err := os.Stat("/"); err != nil {
		t.Skip("no file system root here")
	}
	top, err := unconfined(&browseDirLister{}).Browse(ctx, 1, "/")
	if err != nil {
		t.Skipf("cannot list /: %v", err)
	}
	if top.ParentPath != "" {
		t.Errorf("at /: parent = %q, want empty", top.ParentPath)
	}
}

func TestFsBrowseTreatsTrailingSlashAsRoot(t *testing.T) {
	root := mkdirAll(t, t.TempDir(), "root")
	res, err := confined(&browseDirLister{}, root).Browse(context.Background(), 1, root+"/")
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != root || res.ParentPath != "" {
		t.Errorf("path/parent = %q/%q, want %q/\"\"", res.Path, res.ParentPath, root)
	}
}

// ---- input validation and file-system answers -------------------------------

func TestFsBrowseRejectsRelativeAndEmpty(t *testing.T) {
	svc := unconfined(&browseDirLister{})
	if _, err := svc.Browse(context.Background(), 1, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("empty path: err = %v, want ErrInvalid", err)
	}
	_, err := svc.Browse(context.Background(), 1, "videos/tv")
	if !errors.Is(err, domain.ErrInvalid) || err.Error() == domain.ErrInvalid.Error() {
		t.Errorf("relative path: err = %v, want ErrInvalid with a reason", err)
	}
}

func TestFsBrowseNotFoundAndNotDirectory(t *testing.T) {
	base := t.TempDir()
	root := mkdirAll(t, base, "root")
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := confined(&browseDirLister{}, root)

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
	res, err := unconfined(&browseDirLister{}).Browse(context.Background(), 1, root)
	if err != nil {
		t.Fatal(err)
	}
	if got := entryNames(res); !equalStrings(got, []string{"visible"}) {
		t.Errorf("entries = %v, want [visible]", got)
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
	_, err := confined(&browseDirLister{}, root).Browse(context.Background(), 1, locked)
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
	svc := confined(&browseDirLister{}, root)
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
