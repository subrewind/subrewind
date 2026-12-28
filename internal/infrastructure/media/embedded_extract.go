// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// MaxExtractOutput caps embedded-subtitle extraction at 64 MB.
const MaxExtractOutput = 64 << 20

// extractTimeout bounds one extraction run; a stuck ffmpeg must not pin an
// indexing worker forever.
const extractTimeout = 10 * time.Minute

// FFmpeg runs ffmpeg for one-shot jobs. It is a separate type from Streamer:
// that one keeps a long-lived process writing segments into a directory and
// lets the caller decide when to end it; this one writes subtitle bytes to
// stdout and exits on its own.
type FFmpeg struct {
	Binary string
}

var _ indexing.SubtitleExtractor = (*FFmpeg)(nil)

// NewFFmpeg returns an extractor running the ffmpeg binary at binary.
func NewFFmpeg(binary string) *FFmpeg { return &FFmpeg{Binary: binary} }

// ExtractSubtitleStream extracts one embedded subtitle stream to stdout
// (stream copy, nothing written to disk). Timeout 10 minutes, output capped at
// 64 MB. Unlike FFProbe.Probe this returns an error on failure: the caller
// marks the subtitle set as failed.
func (f *FFmpeg) ExtractSubtitleStream(ctx domain.Context, videoPath string, streamIndex int, format string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, extractTimeout)
	defer cancel()
	outFmt := "srt"
	if format == "ass" {
		outFmt = "ass"
	}
	args := []string{"-nostdin", "-v", "error", "-i", videoPath,
		"-map", fmt.Sprintf("0:%d", streamIndex), "-f", outFmt, "-"}
	cmd := exec.CommandContext(cctx, f.Binary, args...)
	cmd.Stdin = nil
	var stdout LimitedBuffer
	stdout.Limit = MaxExtractOutput
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("ffmpeg extract timeout after 10m")
	}
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, truncate(stderr.String(), 200))
	}
	return stdout.Bytes(), nil
}

// LimitedBuffer keeps only the first Limit bytes and silently drops the rest
// (truncation, not an error). Write always reports len(p) so os/exec's pipe
// copy never aborts on a short write.
type LimitedBuffer struct {
	buf   bytes.Buffer
	Limit int
}

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.Limit {
		remaining := b.Limit - b.buf.Len()
		if remaining > 0 {
			b.buf.Write(p[:remaining])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *LimitedBuffer) Bytes() []byte { return b.buf.Bytes() }
