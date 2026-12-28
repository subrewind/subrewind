// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// scanFoundVideo is the scan output for one video file.
// size/mtime are deliberately not cached here: the runner re-stats them on the
// spot via sizeOf/mtimeOf when needed, so a file modified between the scan and
// its use does not yield a stale value.
type scanFoundVideo struct {
	path     string
	videoID  int64 // 0 = new
	existing *library.Video
	subs     []scanFoundSub
}

type scanFoundSub struct {
	path     string
	lang     string // language hint extracted from the file name
	relative bool   // whether the file sits in a subtitle subdirectory
}

// scanDirectory walks one directory and collects videos and external subtitles.
// Rules: hidden files, ._* files and symbolic links are skipped; subtitles in
// a subtitle subdirectory (Subs|Subtitles|sub|subs) are attached to the videos
// of the parent directory.
func scanDirectory(ctx context.Context, root string) ([]scanFoundVideo, []scanFoundSub, error) {
	// Reachability check on the root.
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, fmt.Errorf("directory unreachable: %w", err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("not a directory: %s", root)
	}

	type subFile struct {
		path     string
		lang     string
		inSubdir bool
	}
	var (
		mu     sync.Mutex
		videos []scanFoundVideo
		subs   []subFile
		// Subtitles grouped by directory after collection.
		subsByDir = map[string][]subFile{}
	)

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// One unreadable entry: skip it rather than failing the whole scan.
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := d.Name()
		if d.IsDir() {
			if name == "" || path == root {
				return nil
			}
			// Hidden directories are skipped.
			if strings.HasPrefix(name, ".") {
				return fs.SkipDir
			}
			return nil
		}
		// Symbolic links are skipped.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if strings.HasPrefix(name, "._") || strings.HasPrefix(name, ".") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		parent := filepath.Dir(path)
		if library.VideoExtensions[ext] {
			mu.Lock()
			videos = append(videos, scanFoundVideo{path: path})
			mu.Unlock()
			return nil
		}
		if library.SubtitleExtensions[ext] {
			// Files exported by this system (<video>.subrewind.<lang>.srt) are
			// output, not input: registering them as candidates would make every
			// scan after an export turn our own output into a new source set.
			if strings.Contains(name, ".subrewind.") {
				return nil
			}
			inSubdir := isSubtitleSubdir(filepath.Base(parent)) && parent != root
			mu.Lock()
			sf := subFile{path: path, lang: langFromFilename(name), inSubdir: inSubdir}
			subs = append(subs, sf)
			// A subtitle in a subtitle subdirectory belongs to the parent of
			// that subdirectory.
			target := parent
			if inSubdir {
				target = filepath.Dir(parent)
			}
			subsByDir[target] = append(subsByDir[target], sf)
			mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// Attach subtitles to the videos of the same directory. The premise of
	// storing every candidate is "the subtitle can be paired with a video": only
	// a matching name (> prefix > episode) attaches it to that video; a totally
	// unrelated subtitle is not attached, otherwise every video in a directory
	// would carry the whole season's subtitles.
	for i := range videos {
		dir := filepath.Dir(videos[i].path)
		candidates := make([]library.Candidate, 0, len(subsByDir[dir]))
		sfs := make([]subFile, 0, len(subsByDir[dir]))
		for _, sf := range subsByDir[dir] {
			candidates = append(candidates, library.Candidate{Filename: filepath.Base(sf.path), Lang: sf.lang})
			sfs = append(sfs, sf)
		}
		if len(candidates) == 0 {
			continue
		}
		scores := library.ScoreCandidates(library.PairingInput{
			VideoFilename: filepath.Base(videos[i].path),
			Candidates:    candidates,
		})
		for _, sc := range scores {
			// Only subtitles at the same-name / prefix / episode level (kind >= 1)
			// are stored; a "same directory but unrelated" subtitle (kind=0) is
			// not.
			if sc.Score >= 100 {
				sf := sfs[sc.Index]
				videos[i].subs = append(videos[i].subs, scanFoundSub{path: sf.path, lang: sf.lang, relative: sf.inSubdir})
			}
		}
	}
	// A directory without videos: its subtitles are ignored (nothing to pair with).
	return videos, nil, nil
}

// isSubtitleSubdir tells whether a directory name is a subtitle-only subdirectory.
func isSubtitleSubdir(name string) bool {
	switch strings.ToLower(name) {
	case "subs", "subtitles", "sub":
		return true
	}
	return false
}

// langFromFilename extracts the language hint from a subtitle file name
// (.en. / .eng. / .zh. ...).
func langFromFilename(name string) string {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	// Check the extension segments one by one (S01E01.en.srt → en).
	parts := strings.Split(base, ".")
	if len(parts) >= 2 {
		last := parts[len(parts)-1]
		if l := normalizeLangHint(last); l != "" {
			return l
		}
	}
	// The -en form is accepted too.
	if idx := strings.LastIndex(base, "-"); idx >= 0 {
		if l := normalizeLangHint(base[idx+1:]); l != "" {
			return l
		}
	}
	return ""
}

func normalizeLangHint(s string) string {
	switch strings.ToLower(s) {
	case "en", "eng", "english":
		return "en"
	case "zh", "chs", "cht", "zho", "chi", "chinese":
		return "zh"
	case "ja", "jpn", "japanese":
		return "ja"
	case "ko", "kor", "korean":
		return "ko"
	}
	return ""
}
