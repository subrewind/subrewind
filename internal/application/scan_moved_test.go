// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// TestMovedKeepsVideoID: switch on → after a rename and rescan the video id is
// unchanged, the path is updated, and the subtitle set and cues attached to it
// are kept.
func TestMovedKeepsVideoID(t *testing.T) {
	r, db, videos, repos := scanFixture(t)
	dir := t.TempDir()
	content := makeContent(3*fingerprintChunk, 1, 2, 3)
	p1 := writeVideo(t, dir, "old.mp4", content)
	opt := defaultScanOptions()
	opt.useFP = true
	scanDirOnce(t, r, dir, opt)
	v1 := getVideoByPath(t, videos, p1)

	// Attach a subtitle set + cue to simulate related data (the source candidate
	// points at a non-existent file, simulating the subtitle renamed along with
	// the video).
	candID := scanInsertCandidate(t, db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: v1.ID, Kind: library.TrackKindExternal, Path: library.MediaPath(p1 + ".srt"),
		Format: "srt", Lang: "en", CreatedAt: "2026", UpdatedAt: "2026",
	})
	setID := scanInsertSet(t, db, &library.SubtitleSet{
		OwnerID: 1, VideoID: v1.ID, Lang: "en", SourceCandidateID: int64p(candID), ImportState: library.ImportImported,
		CreatedAt: "2026", UpdatedAt: "2026",
	})
	if err := repos.cues.InsertBatch(context.Background(), setID, []indexing.Cue{{SetID: setID, StartMs: 1, EndMs: 2, Text: "hi"}}); err != nil {
		t.Fatal(err)
	}

	// Rename + rescan (mtime may change, but the moved verdict relies on
	// fingerprint + size, not mtime).
	if err := os.Rename(p1, filepath.Join(dir, "new.mp4")); err != nil {
		t.Fatal(err)
	}
	scanDirOnce(t, r, dir, opt)
	v2 := getVideoByPath(t, videos, filepath.Join(dir, "new.mp4"))

	if v2.ID != v1.ID {
		t.Errorf("moved must keep video id: old=%d new=%d", v1.ID, v2.ID)
	}
	if v2.State != library.VideoMoved {
		t.Errorf("state = %s, want moved", v2.State)
	}
	if v2.Fingerprint == "" {
		t.Errorf("fingerprint must be persisted on scan")
	}
	// The old path: the same record was updated (there are not two).
	if _, err := videos.FindByPath(context.Background(), 1, library.MediaPath(p1)); err != domain.ErrNotFound {
		t.Errorf("old path must no longer resolve, got err=%v", err)
	}
	// The subtitle set and cue are kept; the old path's candidate is deleted
	// because the file is gone, and the set's source is nulled.
	set := scanGetSet(t, repos, setID)
	if set.VideoID != v1.ID || set.ImportState != library.ImportImported || set.SourceCandidateID != nil {
		t.Errorf("set lost: %+v", set)
	}
	if cues, _ := repos.cues.ListBySet(context.Background(), setID); len(cues) != 1 {
		t.Errorf("cues must be kept on moved video, got %+v", cues)
	}
}

// TestMovedOffGivesNewID: switch off → the same operation yields a new id and
// the old record is marked removed.
func TestMovedOffGivesNewID(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	content := makeContent(3*fingerprintChunk, 1, 2, 3)
	p1 := writeVideo(t, dir, "old.mp4", content)
	opt := defaultScanOptions()
	opt.useFP = true
	scanDirOnce(t, r, dir, opt) // first with fingerprints on, to store one
	v1 := getVideoByPath(t, videos, p1)

	if err := os.Rename(p1, filepath.Join(dir, "new.mp4")); err != nil {
		t.Fatal(err)
	}
	// Rescan with the switch off: no fingerprint computed → delete + add.
	opt.useFP = false
	scanDirOnce(t, r, dir, opt)
	v2 := getVideoByPath(t, videos, filepath.Join(dir, "new.mp4"))

	if v2.ID == v1.ID {
		t.Errorf("fp off: rename must produce a new video id, got same %d", v1.ID)
	}
	if v2.State != library.VideoAdded {
		t.Errorf("state = %s, want added", v2.State)
	}
	if v2.Fingerprint != "" {
		t.Errorf("fp off: new record must not get a fingerprint, got %q", v2.Fingerprint)
	}
	// The old record is marked removed, and its existing fingerprint is not
	// cleared.
	old, err := videos.Get(context.Background(), 1, v1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.State != library.VideoRemoved {
		t.Errorf("old record state = %s, want removed", old.State)
	}
	if old.Fingerprint != v1.Fingerprint {
		t.Errorf("fp off: old record fingerprint must be kept, got %q vs %q", old.Fingerprint, v1.Fingerprint)
	}
}

// TestMovedSameFPSizeMismatch: same fingerprint but different size → not a move
// (each becomes its own record).
func TestMovedSameFPSizeMismatch(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	big := makeContent(3*fingerprintChunk, 1, 2, 3)
	bigger := makeContent(3*fingerprintChunk+4096, 1, 2, 3) // same head and tail, different size
	writeVideo(t, dir, "a.mp4", big)
	opt := defaultScanOptions()
	opt.useFP = true
	scanDirOnce(t, r, dir, opt)
	vA := getVideoByPath(t, videos, filepath.Join(dir, "a.mp4"))

	// Remove a, add a b with the same head and tail but bigger: in a fingerprint
	// collision the size is the gate.
	if err := os.Remove(filepath.Join(dir, "a.mp4")); err != nil {
		t.Fatal(err)
	}
	writeVideo(t, dir, "b.mp4", bigger)
	scanDirOnce(t, r, dir, opt)
	vB := getVideoByPath(t, videos, filepath.Join(dir, "b.mp4"))

	if vB.ID == vA.ID {
		t.Errorf("same fp + different size must NOT be moved (claimed id %d)", vA.ID)
	}
	if vB.State != library.VideoAdded {
		t.Errorf("state = %s, want added", vB.State)
	}
}

// TestMovedTwoCopiesClaimOnce: two new files with the same fingerprint and size
// (both paths seen this time) → neither claims the other; the second file
// does not claim a record the first already claimed.
func TestMovedTwoCopiesClaimOnce(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	content := makeContent(3*fingerprintChunk, 1, 2, 3)
	writeVideo(t, dir, "a.mp4", content)
	opt := defaultScanOptions()
	opt.useFP = true
	scanDirOnce(t, r, dir, opt)
	vA := getVideoByPath(t, videos, filepath.Join(dir, "a.mp4"))

	// a stays, b is an identical copy: a's path is seen this time, so b must
	// not claim a — it becomes its own record.
	writeVideo(t, dir, "b.mp4", content)
	scanDirOnce(t, r, dir, opt)
	vA2 := getVideoByPath(t, videos, filepath.Join(dir, "a.mp4"))
	vB := getVideoByPath(t, videos, filepath.Join(dir, "b.mp4"))
	if vB.ID == vA.ID {
		t.Errorf("a coexisting copy must not claim the seen record %d", vA.ID)
	}
	if vA2.State != library.VideoUnchanged {
		t.Errorf("the original copy must stay unchanged, got %s", vA2.State)
	}
}

// TestFingerprintNotRereadOnRescan proves that with the quick fingerprint on, a
// rescan does not re-read the head and tail blocks of unchanged files to verify
// content (otherwise every rescan reads 2 MB × N over the whole library).
//
//	First scan:  N new files → N reads (fingerprint computed and stored)
//	Second scan: files unchanged → 0 reads
//
// The fingerprint's job is to recognize a move, not to verify content on every
// rescan.
func TestFingerprintNotRereadOnRescan(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	paths := make([]string, 3)
	for i := range paths {
		paths[i] = writeVideo(t, dir, "v"+string(rune('a'+i))+".mp4", makeContent(3*fingerprintChunk, byte(i), 2, 3))
	}
	opt := defaultScanOptions()
	opt.useFP = true

	fingerprintReads = 0
	scanDirOnce(t, r, dir, opt)
	if got := fingerprintReads; got != len(paths) {
		t.Fatalf("first scan: fingerprint reads = %d, want %d (one per new file)", got, len(paths))
	}
	for _, p := range paths {
		if v := getVideoByPath(t, videos, p); v.Fingerprint == "" {
			t.Fatalf("fingerprint must be stored on first scan: %s", p)
		}
	}

	fingerprintReads = 0
	scanDirOnce(t, r, dir, opt)
	if got := fingerprintReads; got != 0 {
		t.Fatalf("rescan of unchanged files: fingerprint reads = %d, want 0", got)
	}
	for _, p := range paths {
		if v := getVideoByPath(t, videos, p); v.State != library.VideoUnchanged {
			t.Errorf("state = %s, want unchanged: %s", v.State, p)
		}
	}
}

// TestFingerprintBackfilledOnceForLegacyRows: switch on but the record has no
// fingerprint yet (old data from before the switch was turned on) → the rescan
// reads once to backfill, then never again. An existing deployment self-heals
// with one rescan after turning the switch on.
func TestFingerprintBackfilledOnceForLegacyRows(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	p := writeVideo(t, dir, "legacy.mp4", makeContent(3*fingerprintChunk, 7, 7, 7))
	opt := defaultScanOptions()

	// Scan once with the switch off → stored without a fingerprint.
	scanDirOnce(t, r, dir, opt)
	if v := getVideoByPath(t, videos, p); v.Fingerprint != "" {
		t.Fatal("precondition: no fingerprint with switch off")
	}

	opt.useFP = true
	fingerprintReads = 0
	scanDirOnce(t, r, dir, opt)
	if got := fingerprintReads; got != 1 {
		t.Fatalf("backfill scan: fingerprint reads = %d, want 1", got)
	}
	if v := getVideoByPath(t, videos, p); v.Fingerprint == "" {
		t.Fatal("fingerprint must be backfilled")
	}

	fingerprintReads = 0
	scanDirOnce(t, r, dir, opt)
	if got := fingerprintReads; got != 0 {
		t.Fatalf("after backfill: fingerprint reads = %d, want 0", got)
	}
}

// TestFingerprintStoredWhenSwitchTurnedOffLater: with the switch off the stored
// fingerprint is neither cleared nor is the file read (turning the switch back
// on needs no re-read).
func TestFingerprintStoredWhenSwitchTurnedOffLater(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	p := writeVideo(t, dir, "keep.mp4", makeContent(3*fingerprintChunk, 9, 9, 9))
	opt := defaultScanOptions()
	opt.useFP = true
	scanDirOnce(t, r, dir, opt)
	want := getVideoByPath(t, videos, p).Fingerprint
	if want == "" {
		t.Fatal("precondition: fingerprint stored")
	}

	fingerprintReads = 0
	opt.useFP = false
	scanDirOnce(t, r, dir, opt)
	if got := fingerprintReads; got != 0 {
		t.Fatalf("switch off: fingerprint reads = %d, want 0", got)
	}
	if got := getVideoByPath(t, videos, p).Fingerprint; got != want {
		t.Errorf("fingerprint must be kept when switch is off: got %q want %q", got, want)
	}
}

// scanDirectory: hidden files / directories, ._* files, symlinks and non-media
// extensions are skipped; subtitles in a subtitle subdirectory attach to the
// parent directory's videos; unrelated subtitles (kind 0) are not attached.
func TestScanDirectoryRules(t *testing.T) {
	dir := t.TempDir()
	writeVideo(t, dir, "v.mp4", []byte("x"))
	writeVideo(t, dir, ".hidden.mp4", []byte("x"))
	writeVideo(t, dir, "._resource.mp4", []byte("x"))
	writeVideo(t, dir, "notes.txt", []byte("x"))
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeVideo(t, filepath.Join(dir, ".git"), "in-hidden.mp4", []byte("x"))
	if err := os.Mkdir(filepath.Join(dir, "Subs"), 0o755); err != nil {
		t.Fatal(err)
	}
	inSubs := writeSub(t, filepath.Join(dir, "Subs"), "v.en.srt", "x", time.Now())
	if err := os.Mkdir(filepath.Join(dir, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Not a subtitle subdirectory: the subtitle pairs only with videos in the
	// same directory, of which there are none.
	writeSub(t, filepath.Join(dir, "other"), "v.zh.srt", "x", time.Now())
	// An unrelated subtitle in the video's directory: kind 0, not attached.
	writeSub(t, dir, "unrelated.srt", "x", time.Now())
	// A symlink is skipped.
	if err := os.Symlink(filepath.Join(dir, "v.mp4"), filepath.Join(dir, "link.mp4")); err != nil {
		t.Fatal(err)
	}

	found, _, err := scanDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || filepath.Base(found[0].path) != "v.mp4" {
		t.Fatalf("only v.mp4 must be found, got %+v", found)
	}
	if len(found[0].subs) != 1 || found[0].subs[0].path != inSubs || !found[0].subs[0].relative {
		t.Errorf("only the Subs/v.en.srt subtitle must be attached, got %+v", found[0].subs)
	}
}

// scanDirectory on a missing path / a file reports an error instead of an empty
// list (the caller reports the directory as unreachable).
func TestScanDirectoryUnreachable(t *testing.T) {
	if _, _, err := scanDirectory(context.Background(), filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing directory must return an error")
	}
	f := filepath.Join(t.TempDir(), "file")
	writeVideo(t, t.TempDir(), "file", []byte("x"))
	if _, _, err := scanDirectory(context.Background(), f); err == nil {
		t.Error("a file must return an error")
	}
}

// langFromFilename: dotted and dashed language hints, none otherwise.
func TestLangFromFilename(t *testing.T) {
	cases := map[string]string{
		"S01E01.en.srt":      "en",
		"movie.eng.ass":      "en",
		"movie-zh.srt":       "zh",
		"movie.chs&eng.srt":  "", // "chs&eng" is not a hint
		"movie.srt":          "",
		"movie.EN.srt":       "en",
		"movie.japanese.vtt": "ja",
		"movie-pt-BR.srt":    "", // not in the hint table
	}
	for name, want := range cases {
		if got := langFromFilename(name); got != want {
			t.Errorf("langFromFilename(%q) = %q, want %q", name, got, want)
		}
	}
}

// findMovedCandidate unit rules on top of the scan-level tests above: an empty
// fingerprint and a claimed record both yield no claim.
func TestFindMovedCandidateRejectsEmptyAndClaimed(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	content := makeContent(3*fingerprintChunk, 1, 2, 3)
	p := writeVideo(t, dir, "a.mp4", content)
	opt := defaultScanOptions()
	opt.useFP = true
	scanDirOnce(t, r, dir, opt)
	v := getVideoByPath(t, videos, p)
	fp := v.Fingerprint
	if fp == "" {
		t.Fatal("precondition: fingerprint stored")
	}
	size := v.Size

	ctx := context.Background()
	if got, err := r.findMovedCandidate(ctx, 1, "", int64(*size), map[string]bool{}, map[int64]bool{}); got != nil || err != domain.ErrNotFound {
		t.Errorf("empty fingerprint must not claim, got %v %v", got, err)
	}
	if got, err := r.findMovedCandidate(ctx, 1, fp, int64(*size), map[string]bool{p: true}, map[int64]bool{}); got != nil || err != domain.ErrNotFound {
		t.Errorf("a seen path must not be claimed, got %v %v", got, err)
	}
	if got, err := r.findMovedCandidate(ctx, 1, fp, int64(*size), map[string]bool{}, map[int64]bool{v.ID: true}); got != nil || err != domain.ErrNotFound {
		t.Errorf("an already claimed record must not be claimed again, got %v %v", got, err)
	}
	if got, err := r.findMovedCandidate(ctx, 1, fp, int64(*size)+1, map[string]bool{}, map[int64]bool{}); got != nil || err != domain.ErrNotFound {
		t.Errorf("a different size must not claim, got %v %v", got, err)
	}
	if got, err := r.findMovedCandidate(ctx, 1, fp, int64(*size), map[string]bool{}, map[int64]bool{}); got == nil || got.ID != v.ID || err != nil {
		t.Errorf("a valid claim must return the record, got %v %v", got, err)
	}
}
