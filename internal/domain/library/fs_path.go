// SPDX-License-Identifier: AGPL-3.0-only

package library

import (
	"path/filepath"
	"strings"
)

// The directory picker (GET /fs/roots, /fs/browse) is a read-only view of the
// server's file system. The boundary arithmetic lives here as pure path
// functions; which roots apply is the deployment's decision (see
// FsBrowseService): a container confines the picker to its bound media
// directory, a bare-metal host does not confine it at all. Registered media
// directories are never part of the boundary — only starting points.
//
// Comparison is byte-wise and case-sensitive. On a case-insensitive file
// system (APFS) two spellings of one directory are treated as two paths; that
// is harmless because every path the client sends back comes from a previous
// response, and folding case would widen the boundary on a case-sensitive one
// (ext4).

// CleanAbsolute returns p in the form the browse checks compare: filepath.Clean
// applied, no trailing separator, "/" kept as "/". A relative path is returned
// unchanged — cleaning is not validation, the caller rejects relative paths
// separately. Symbolic links are deliberately not resolved: a root that is a
// link (~/Media -> /Volumes/NAS) is allowed as such, and its children are still
// logically below it.
func CleanAbsolute(p string) string {
	c := filepath.Clean(p)
	if c == "/" || !strings.HasSuffix(c, "/") {
		return c
	}
	return strings.TrimRight(c, "/")
}

// IsWithin reports whether child is root itself or lies below it. The test is
// per path segment: "/a/bc" is not below "/a/b".
func IsWithin(root, child string) bool {
	if root == child {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(child, "/")
	}
	return strings.HasPrefix(child, root+"/")
}

// WithinAny returns the first root child is within, or "" when none — which
// is the browse's authorization decision.
func WithinAny(roots []string, child string) string {
	for _, r := range roots {
		if IsWithin(r, child) {
			return r
		}
	}
	return ""
}

// IsHiddenName reports whether name starts with a dot — the entries a scan
// skips too, so the picker never shows a directory the scan would ignore.
func IsHiddenName(name string) bool {
	return strings.HasPrefix(name, ".")
}

// BrowseRootKind says where a picker starting point comes from.
type BrowseRootKind string

const (
	RootKindMovies     BrowseRootKind = "movies"
	RootKindMedia      BrowseRootKind = "media"
	RootKindDownloads  BrowseRootKind = "downloads"
	RootKindVolume     BrowseRootKind = "volume"
	RootKindConfigured BrowseRootKind = "configured"
	RootKindRegistered BrowseRootKind = "registered"
)

// RootKindOrder is the display order of the candidate kinds (lower first);
// registered directories are listed ahead of every candidate regardless.
func RootKindOrder(k BrowseRootKind) int {
	switch k {
	case RootKindMovies:
		return 0
	case RootKindMedia:
		return 1
	case RootKindDownloads:
		return 2
	case RootKindVolume:
		return 3
	case RootKindConfigured:
		return 4
	}
	return 5
}

// BrowseCandidate is a well-known location probed on the server (~/Movies,
// /Volumes/<name> …). It is a hint, not a guarantee: Roots only lists it when
// it exists and is a directory.
type BrowseCandidate struct {
	Path string
	Kind BrowseRootKind
}

// BrowseRoot is one starting point as listed to the client.
type BrowseRoot struct {
	Path       string
	Kind       BrowseRootKind
	Label      string // last path segment, for display
	Registered bool   // a media directory of this owner has this path
}

// BrowseEntry is one sub-directory in a listing.
type BrowseEntry struct {
	Name       string
	Path       string
	Registered bool
}

// BrowseResult is one directory listing. ParentPath is "" when Path is itself
// a root (there is nothing to go up to); otherwise it is the parent directory,
// which is necessarily inside the same root.
type BrowseResult struct {
	Path       string
	ParentPath string
	Entries    []BrowseEntry
}
