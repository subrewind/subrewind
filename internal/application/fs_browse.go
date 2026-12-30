// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// ErrBrowseTimeout is raised when a directory listing does not answer before
// the caller's context ends (the HTTP layer sets the deadline). os.ReadDir
// cannot be interrupted — a hung network volume under /Volumes holds the
// goroutine until the syscall returns — so the use case runs it in a goroutine
// and gives up on the caller; the response is timely, the stuck goroutine is
// the file system's to release.
var ErrBrowseTimeout = errors.New("browse timeout")

// maxPathBytes is the longest path the browse accepts; a longer one is a
// malformed request, not something to hand to the file system.
const maxPathBytes = 4096

// FsBrowseService is the directory picker: the browsable starting points
// (Roots) and one listing (Browse). It uses the file system directly, like
// DirectoryService.Create and scanDirectory — there is no file-system port
// because there is no second implementation.
//
// The boundary is a deployment fact, not a user fact. When the deployment
// configures SUBREWIND_BROWSABLE_ROOTS (confined = true, the container image
// does this with /media) the picker may reach those roots and what lies below
// them, and nothing else. When it does not (bare metal) the picker is not
// confined: any directory the server process can read may be listed, which is
// the only workable setting on a machine whose media sits on an automount
// (/mnt/nas) or any other place the well-known locations do not cover.
// Registered media directories never define the boundary in either mode: the
// picker exists to add a directory, and a new one is usually a sibling or a
// cousin of the registered ones, not inside them. Registered paths are only
// flagged in the answers.
type FsBrowseService struct {
	dirs       fsDirLister
	candidates []library.BrowseCandidate
	roots      []string
	confined   bool
}

// fsDirLister is the directory list the picker needs; *DirectoryService's
// repository satisfies it.
type fsDirLister interface {
	List(ctx domain.Context, owner domain.OwnerID) ([]library.MediaDirectory, error)
}

// NewFsBrowseService builds the picker. candidates are the well-known locations
// probed on this server (DefaultBrowseCandidates in production; tests inject
// their own temporary directories); they are starting points only. roots is
// SUBREWIND_BROWSABLE_ROOTS: non-empty confines the picker to those directories
// and switches the starting points to them; empty leaves the picker unconfined.
func NewFsBrowseService(dirs fsDirLister, candidates []library.BrowseCandidate, roots []string) *FsBrowseService {
	return &FsBrowseService{
		dirs:       dirs,
		candidates: candidates,
		roots:      roots,
		confined:   len(roots) > 0,
	}
}

// DefaultBrowseCandidates lists the well-known media locations on this server:
// ~/Movies, ~/Media, ~/media, ~/Downloads and every entry under /Volumes.
// Whether they exist is decided by Roots, not here — except for /Volumes: the
// names come from a ReadDir of /Volumes itself (a local APFS directory, fast)
// and the volumes are never stat'ed by Roots, because stat'ing a disconnected
// network volume can block and the roots list must answer at once. A missing
// or unreadable /Volumes yields no volume candidates, not an error.
func DefaultBrowseCandidates() []library.BrowseCandidate {
	var out []library.BrowseCandidate
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		out = append(out,
			library.BrowseCandidate{Path: filepath.Join(home, "Movies"), Kind: library.RootKindMovies},
			library.BrowseCandidate{Path: filepath.Join(home, "Media"), Kind: library.RootKindMedia},
			library.BrowseCandidate{Path: filepath.Join(home, "media"), Kind: library.RootKindMedia},
			library.BrowseCandidate{Path: filepath.Join(home, "Downloads"), Kind: library.RootKindDownloads},
		)
	}
	if des, err := os.ReadDir("/Volumes"); err == nil {
		for _, d := range des {
			if d.IsDir() && !library.IsHiddenName(d.Name()) {
				out = append(out, library.BrowseCandidate{
					Path: filepath.Join("/Volumes", d.Name()),
					Kind: library.RootKindVolume,
				})
			}
		}
	}
	return out
}

// Roots lists the picker's starting points. Confined: the configured roots,
// each stat'ed (a configured root that does not exist is dropped — it cannot
// be entered, and an entry that answers 404 would only mislead). Unconfined:
// the existing well-known candidates by kind and path. In both modes the
// owner's registered directories are listed first, flagged registered, because
// they are where the user has been; they are starting points, not boundaries.
// A path that is both registered and a candidate appears once, as registered.
// The list may be empty, which is a valid answer: the user types the path.
func (s *FsBrowseService) Roots(ctx domain.Context, owner domain.OwnerID) ([]library.BrowseRoot, error) {
	dirs, err := s.dirs.List(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]library.BrowseRoot, 0, len(dirs)+len(s.candidates)+len(s.roots))
	seen := make(map[string]bool, len(out))
	for i := range dirs {
		p := library.CleanAbsolute(string(dirs[i].Path))
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, library.BrowseRoot{
			Path:       p,
			Kind:       library.RootKindRegistered,
			Label:      filepath.Base(p),
			Registered: true,
		})
	}

	if s.confined {
		for _, r := range s.roots {
			p := library.CleanAbsolute(r)
			if seen[p] {
				continue
			}
			// A configured root is stat'ed unlike a /Volumes candidate: the
			// operator named it explicitly, so a dead one is worth one stat to
			// leave out rather than show as a starting point that cannot open.
			if info, err := os.Stat(p); err != nil || !info.IsDir() {
				continue
			}
			seen[p] = true
			out = append(out, library.BrowseRoot{Path: p, Kind: library.RootKindConfigured, Label: filepath.Base(p)})
		}
		return out, nil
	}

	cands := make([]library.BrowseCandidate, len(s.candidates))
	copy(cands, s.candidates)
	sort.SliceStable(cands, func(i, j int) bool {
		ki, kj := cands[i].Kind, cands[j].Kind
		if ki != kj {
			return library.RootKindOrder(ki) < library.RootKindOrder(kj)
		}
		return cands[i].Path < cands[j].Path
	})
	for _, c := range cands {
		p := library.CleanAbsolute(c.Path)
		if seen[p] {
			continue
		}
		if c.Kind != library.RootKindVolume {
			info, err := os.Stat(p)
			if err != nil || !info.IsDir() {
				continue
			}
		}
		seen[p] = true
		out = append(out, library.BrowseRoot{
			Path:  p,
			Kind:  c.Kind,
			Label: filepath.Base(p),
		})
	}
	return out, nil
}

// Browse lists the sub-directories of rawPath. rawPath must be absolute; after
// cleaning, a confined picker refuses anything outside its configured roots
// (ForbiddenBecause) while an unconfined one accepts every path. The cleaning
// here is for the check and the echo only; nothing is stored. A path that does
// not exist is ErrNotFound, one that names a file is invalid, one the process
// may not read is forbidden. Hidden entries and symbolic links are never
// listed, matching what a scan would skip.
//
// ParentPath is the parent directory whenever there is one (every path except
// the file system root), regardless of the starting points: going up from a
// starting point is how the user reaches its siblings, which is the whole
// point of the picker. In confined mode the parent is inside the same root
// whenever the path is below it, so it needs no check of its own; the parent
// of a root itself is outside, and the client hides "go up" there.
func (s *FsBrowseService) Browse(ctx domain.Context, owner domain.OwnerID, rawPath string) (*library.BrowseResult, error) {
	if rawPath == "" {
		return nil, domain.ErrInvalid
	}
	if !filepath.IsAbs(rawPath) {
		return nil, domain.InvalidBecause("path must be absolute: " + rawPath)
	}
	if strings.ContainsRune(rawPath, 0) || len(rawPath) > maxPathBytes {
		return nil, domain.InvalidBecause("path is invalid")
	}
	path := library.CleanAbsolute(rawPath)

	if s.confined && library.WithinAny(s.roots, path) == "" {
		return nil, domain.ForbiddenBecause("path is outside the browsable roots")
	}

	dirs, err := s.dirs.List(ctx, owner)
	if err != nil {
		return nil, err
	}
	registered := make(map[string]bool, len(dirs))
	for i := range dirs {
		registered[library.CleanAbsolute(string(dirs[i].Path))] = true
	}

	// Stat follows symbolic links on purpose: a root that is a link must be
	// usable. Only the children are judged by their link status, below.
	info, err := statWithin(ctx, path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, domain.InvalidBecause("path is not a directory: " + path)
	}
	entries, err := readDirWithin(ctx, path)
	if err != nil {
		return nil, err
	}

	out := &library.BrowseResult{Path: path, Entries: make([]library.BrowseEntry, 0, len(entries))}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 || library.IsHiddenName(e.Name()) {
			continue
		}
		full := filepath.Join(path, e.Name())
		out.Entries = append(out.Entries, library.BrowseEntry{
			Name:       e.Name(),
			Path:       full,
			Registered: registered[full],
		})
	}
	// os.ReadDir already sorts by name; sorting again keeps that a property of
	// this function rather than of the file system.
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Name < out.Entries[j].Name })
	// "Go up" is offered unless there is nowhere to go: the file system root
	// (Dir("/") == "/"), or a configured root in confined mode — its parent is
	// outside the boundary and would answer 403. The client disables the
	// control on an empty parent.
	atConfinedRoot := s.confined && library.WithinAny(s.roots, path) == path
	if parent := filepath.Dir(path); parent != path && !atConfinedRoot {
		out.ParentPath = parent
	}
	return out, nil
}

// statWithin is os.Stat under the browse deadline.
func statWithin(ctx context.Context, path string) (os.FileInfo, error) {
	type result struct {
		info os.FileInfo
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		info, err := os.Stat(path)
		ch <- result{info, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, mapFSErr(r.err, path)
		}
		return r.info, nil
	case <-ctx.Done():
		return nil, ErrBrowseTimeout
	}
}

// readDirWithin is os.ReadDir under the browse deadline.
func readDirWithin(ctx context.Context, path string) ([]fs.DirEntry, error) {
	type result struct {
		entries []fs.DirEntry
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		entries, err := os.ReadDir(path)
		ch <- result{entries, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, mapFSErr(r.err, path)
		}
		return r.entries, nil
	case <-ctx.Done():
		return nil, ErrBrowseTimeout
	}
}

// mapFSErr turns a file-system error into the domain error the interface layer
// maps: missing → ErrNotFound, permission → a forbidden naming the directory;
// anything else is returned as is (an internal error, the raw text stays in the
// log).
func mapFSErr(err error, path string) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return domain.ErrNotFound
	case errors.Is(err, fs.ErrPermission):
		return domain.ForbiddenBecause("permission denied: " + path)
	}
	return err
}
