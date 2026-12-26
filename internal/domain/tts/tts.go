// SPDX-License-Identifier: AGPL-3.0-only

// Package tts defines the ports and constraints of the speech synthesis (TTS)
// use case: the audio cache, input limits, and the speed range. Synthesis
// itself is done by the user's own OpenAI-compatible TTS service (Kokoro, for
// example); the server only proxies and caches.
package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// MaxTextChars is the character limit for one chunk of speech text (counted in
// runes), matching the grammar parser's sentence limit: one utterance is one
// sentence, not an essay.
const MaxTextChars = 500

// The speed multiplier range accepted here — a deliberate subset of the
// OpenAI-compatible protocol, which itself allows 0.25–4.0.
const (
	MinSpeed = 0.5
	MaxSpeed = 2.0
)

// DefaultSpeed is the speed used when a request carries none.
const DefaultSpeed = 1.0

// UpstreamTimeout is the overall deadline for one upstream synthesis: Kokoro
// takes hundreds of milliseconds to several seconds per sentence on CPU, so
// leave ample headroom. Past it the request is abandoned (504) instead of
// leaving the browser spinning.
const UpstreamTimeout = 60 * time.Second

// MaxAudioBytes caps the upstream response body (32 MB): a 500-character
// sentence as 24 kHz 16-bit WAV is well under 1 MB, so anything larger means
// the upstream did not return audio (an error page, say) — do not swallow it
// whole into memory.
const MaxAudioBytes = 32 << 20

// ErrNotConfigured means tts.url is empty (the user has no TTS service).
var ErrNotConfigured = errors.New("tts not configured")

// UpstreamError means the TTS service answered with a non-2xx; StatusCode and
// Detail let the interface layer build the error message.
type UpstreamError struct {
	StatusCode int
	Detail     string // first few hundred bytes of the upstream body, to pin down causes like a bad voice name or rejected text
}

func (e *UpstreamError) Error() string {
	// The status code and the upstream snippet go into the message: they are the
	// only clues an end user gets when hunting down "the voice name is wrong".
	return fmt.Sprintf("tts upstream returned %d: %s", e.StatusCode, e.Detail)
}

// UpstreamUnreachableError means the upstream could not be reached or the
// response broke off mid-read (not an explicit upstream answer). Err is the
// underlying error (*url.Error and friends); the interface layer maps it to
// 502/504.
type UpstreamUnreachableError struct {
	Err error
}

func (e *UpstreamUnreachableError) Error() string {
	return "tts upstream unreachable: " + e.Err.Error()
}

func (e *UpstreamUnreachableError) Unwrap() error { return e.Err }

// Cache is the audio cache port; the implementation lives in infrastructure
// (file system).
//
// Key is the hex of sha256(voice|speed|text); implementations treat it as a
// file name and never parse its contents. On a hit Get refreshes the access
// time (eviction is ordered by it); a miss returns an error satisfying
// errors.Is(err, os.ErrNotExist).
type Cache interface {
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Put(ctx context.Context, key string, audio []byte) error
}

// CacheLimits is the cache capacity switch: LimitMB == 0 reads and writes
// nothing. A separate interface lets the use-case layer adjust the limit the
// moment settings change, without rebuilding the cache instance.
type CacheLimits interface {
	SetLimitMB(mb int64)
}
