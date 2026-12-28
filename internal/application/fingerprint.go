// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
)

// fingerprintChunk is the size of the head and tail blocks of the quick
// fingerprint: 1 MB each (requirement §4.3.5).
const fingerprintChunk = 1 << 20

// QuickFingerprintFromBlocks computes the quick fingerprint from the head and
// tail blocks (a pure function, so it can be unit-tested directly). The
// fingerprint is SHA-256(head || tail), lower-case hex.
//
// Known limitation: only the first and last 1 MB of the file are covered, so two
// files that differ only in the middle share a fingerprint. That is the price of
// being "quick" (2 MB read per file instead of the whole file); the moved
// detection additionally requires an equal size, which rules out most false
// positives.
func QuickFingerprintFromBlocks(head, tail []byte) string {
	h := sha256.New()
	_, _ = h.Write(head)
	_, _ = h.Write(tail)
	return hex.EncodeToString(h.Sum(nil))
}

// fingerprintReads counts how many times quickFingerprintFile actually reads a
// file. Tests assert on it ("a rescan must not re-read unchanged files"); no
// production code reads it.
var fingerprintReads int

// quickFingerprintFile computes the quick fingerprint of a file on disk (I/O,
// which belongs to the application layer, not the domain layer):
//   - size <= 1 MB: the whole file is the head block, no tail block;
//   - 1 MB < size <= 2 MB: head = first 1 MB, tail = the rest (together the
//     whole file);
//   - size > 2 MB: head = first 1 MB, tail = last 1 MB (the middle is skipped).
//
// A read error (file temporarily unreadable, ...) is returned and the caller
// decides how to degrade.
func quickFingerprintFile(path string) (string, error) {
	fingerprintReads++
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	return quickFingerprintSize(f, st.Size())
}

// quickFingerprintSize reads the head and tail blocks for the given size from a
// ReaderAt and computes the fingerprint. size is supplied by the caller so the
// function does not depend on a concrete reader's implicit size.
func quickFingerprintSize(r io.ReaderAt, size int64) (string, error) {
	headLen := minInt64(fingerprintChunk, size)
	head := make([]byte, headLen)
	if _, err := r.ReadAt(head, 0); err != nil && err != io.EOF {
		return "", err
	}
	tailLen := minInt64(fingerprintChunk, size-headLen)
	var tail []byte
	if tailLen > 0 {
		// The tail block starts at size - tailLen: at the 1 MB mark from the
		// end when size > 2 MB, right after the head block when size <= 2 MB
		// (covering the whole file).
		tail = make([]byte, tailLen)
		if _, err := r.ReadAt(tail, size-tailLen); err != nil && err != io.EOF {
			return "", err
		}
	}
	return QuickFingerprintFromBlocks(head, tail), nil
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
