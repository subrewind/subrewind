// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// refFP is the reference fingerprint computed by a full read, cross-checked
// against quickFingerprintFile.
func refFP(data []byte) string {
	h := sha256.New()
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// makeContent builds "head block + middle + tail block" content: head, middle
// and tail are each filled with a different byte.
func makeContent(size int64, headFill, midFill, tailFill byte) []byte {
	out := make([]byte, size)
	for i := int64(0); i < size && i < fingerprintChunk; i++ {
		out[i] = headFill
	}
	// The tail block (from the 1 MB mark from the end when size > 2 MB;
	// otherwise right after the head block).
	tailStart := size - minInt64(fingerprintChunk, size-minInt64(fingerprintChunk, size))
	if size > 2*fingerprintChunk {
		tailStart = size - fingerprintChunk
	}
	for i := tailStart; i < size; i++ {
		out[i] = tailFill
	}
	if tailStart > fingerprintChunk {
		for i := int64(fingerprintChunk); i < tailStart; i++ {
			out[i] = midFill
		}
	}
	return out
}

func TestQuickFingerprintSmallFile(t *testing.T) {
	// < 1 MB: the whole file is the head block, no tail block.
	data := bytes.Repeat([]byte{0xAB}, 1024)
	got, err := quickFingerprintSize(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if want := QuickFingerprintFromBlocks(data, nil); got != want {
		t.Errorf("small file fp = %s, want %s", got, want)
	}
}

func TestQuickFingerprintBetween1MBAnd2MB(t *testing.T) {
	// 1 MB < size < 2 MB: head 1 MB + the remaining tail, together the whole
	// file.
	size := int64(fingerprintChunk + 12345)
	data := makeContent(size, 1, 2, 3)
	got, err := quickFingerprintSize(bytes.NewReader(data), size)
	if err != nil {
		t.Fatal(err)
	}
	if want := QuickFingerprintFromBlocks(data[:fingerprintChunk], data[fingerprintChunk:]); got != want {
		t.Errorf("1-2MB file fp mismatch")
	}
}

func TestQuickFingerprintExactly2MB(t *testing.T) {
	// Exactly 2 MB: head 1 MB + tail 1 MB = the whole file.
	size := int64(2 * fingerprintChunk)
	data := makeContent(size, 1, 2, 3)
	got, err := quickFingerprintSize(bytes.NewReader(data), size)
	if err != nil {
		t.Fatal(err)
	}
	if want := QuickFingerprintFromBlocks(data[:fingerprintChunk], data[fingerprintChunk:]); got != want {
		t.Errorf("2MB file fp mismatch")
	}
}

func TestQuickFingerprintHeadTailOnly(t *testing.T) {
	// > 2 MB: only the first and last 1 MB, the middle is skipped.
	size := int64(3 * fingerprintChunk)
	data := makeContent(size, 0xAA, 0xBB, 0xCC)
	got, err := quickFingerprintSize(bytes.NewReader(data), size)
	if err != nil {
		t.Fatal(err)
	}
	want := QuickFingerprintFromBlocks(
		bytes.Repeat([]byte{0xAA}, fingerprintChunk),
		bytes.Repeat([]byte{0xCC}, fingerprintChunk))
	if got != want {
		t.Errorf("large file fp = %s, want %s", got, want)
	}
	// Cross-check against the reference: the full hash must differ (the middle
	// takes part in the full hash but not in the quick fingerprint).
	if got == refFP(data) {
		t.Errorf("quick fp collides with full hash, unexpected")
	}
}

func TestQuickFingerprintMidChangeSameHeadTail(t *testing.T) {
	// Known limitation: a different middle with the same head and tail → the
	// same fingerprint (the cost of reading only head and tail, 2 MB).
	size := int64(4 * fingerprintChunk)
	a := makeContent(size, 0x11, 0x22, 0x33)
	b := makeContent(size, 0x11, 0x44, 0x33) // only the middle differs
	fa, err := quickFingerprintSize(bytes.NewReader(a), size)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := quickFingerprintSize(bytes.NewReader(b), size)
	if err != nil {
		t.Fatal(err)
	}
	if fa != fb {
		t.Errorf("same head+tail must give same fp (documented limitation): %s vs %s", fa, fb)
	}
	// Moved detection relies on "equal size + equal fingerprint", so these two
	// files are treated as the same one.
}

func TestQuickFingerprintSameContentDifferentPath(t *testing.T) {
	dir := t.TempDir()
	content := makeContent(int64(2*fingerprintChunk), 5, 6, 7)
	p1 := filepath.Join(dir, "a.mp4")
	p2 := filepath.Join(dir, "b.mp4")
	if err := os.WriteFile(p1, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, content, 0o644); err != nil {
		t.Fatal(err)
	}
	f1, err := quickFingerprintFile(p1)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := quickFingerprintFile(p2)
	if err != nil {
		t.Fatal(err)
	}
	if f1 != f2 {
		t.Errorf("same content different paths must give same fp: %s vs %s", f1, f2)
	}
}

func TestQuickFingerprintFileError(t *testing.T) {
	if _, err := quickFingerprintFile(filepath.Join(t.TempDir(), "no-such.mp4")); err == nil {
		t.Error("missing file must return error")
	}
}

// The file-based fingerprint equals the block-based one for the same content,
// at every size class (the ReaderAt path and the os.Open path must agree).
func TestQuickFingerprintFileMatchesBlocks(t *testing.T) {
	for _, size := range []int64{1024, fingerprintChunk + 1, 2 * fingerprintChunk, 3*fingerprintChunk + 7} {
		data := makeContent(size, 1, 2, 3)
		p := filepath.Join(t.TempDir(), "f.mp4")
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		fromFile, err := quickFingerprintFile(p)
		if err != nil {
			t.Fatal(err)
		}
		fromBlocks, err := quickFingerprintSize(bytes.NewReader(data), size)
		if err != nil {
			t.Fatal(err)
		}
		if fromFile != fromBlocks {
			t.Errorf("size %d: file fp %s != block fp %s", size, fromFile, fromBlocks)
		}
	}
}
