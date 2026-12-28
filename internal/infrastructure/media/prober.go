// SPDX-License-Identifier: AGPL-3.0-only

// Package media wraps the ffprobe / ffmpeg subprocesses. Every invocation
// closes stdin and bounds its lifetime with a context deadline; stdout and
// stderr are collected synchronously into in-memory buffers (no reader
// goroutines). An output cap applies only to embedded-subtitle extraction
// (see LimitedBuffer); ffprobe output is uncapped.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// defaultProbeTimeout is used when the configured ffprobe timeout is <= 0.
const defaultProbeTimeout = 30 * time.Second

// FFProbe probes media with `ffprobe -show_streams -show_format -of json`.
//
// A failed probe is not an error: Probe returns a MediaProbe carrying
// ProbeError (timeout, non-zero exit, bad JSON, anything else) with a nil
// error. The scanner stores it in videos.probe_error and may mark the video
// unsupported; a real error is reserved for the caller's context being
// cancelled.
type FFProbe struct {
	Binary  string
	Timeout time.Duration
}

var _ library.Prober = (*FFProbe)(nil)

// NewFFProbe returns a prober running the ffprobe binary at binary; a timeout
// <= 0 falls back to 30s.
func NewFFProbe(binary string, timeout time.Duration) *FFProbe {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	return &FFProbe{Binary: binary, Timeout: timeout}
}

type ffprobeOutput struct {
	Streams []struct {
		Index     int    `json:"index"`
		CodecType string `json:"codec_type"`
		CodecName string `json:"codec_name"`
		Tags      struct {
			Language string `json:"language"`
			Title    string `json:"title"`
		} `json:"tags"`
		Duration string `json:"duration"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
}

// Probe probes one file.
func (p *FFProbe) Probe(ctx domain.Context, path string) (*library.MediaProbe, error) {
	cctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, p.Binary,
		"-v", "error", "-show_streams", "-show_format", "-of", "json", path)
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return &library.MediaProbe{ProbeError: "ffprobe timeout"}, nil
	}
	if err != nil {
		return &library.MediaProbe{ProbeError: fmt.Sprintf("ffprobe: %v: %s", err, truncate(stderr.String(), 200))}, nil
	}
	var out ffprobeOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return &library.MediaProbe{ProbeError: "ffprobe: bad json: " + err.Error()}, nil
	}
	probe := &library.MediaProbe{StreamsTotal: len(out.Streams)}
	probe.Container = normalizeContainer(out.Format.FormatName)
	if d, err := strconv.ParseFloat(out.Format.Duration, 64); err == nil {
		ms := int64(d * 1000)
		probe.DurationMs = &ms
	}
	for _, s := range out.Streams {
		switch s.CodecType {
		case "video":
			if probe.VideoCodec == "" { // the first video stream wins
				probe.VideoCodec = s.CodecName
			}
		case "audio":
			if probe.AudioCodec == "" {
				probe.AudioCodec = s.CodecName
			}
		case "subtitle":
			probe.SubtitleStreams = append(probe.SubtitleStreams, library.ProbeSubtitleStream{
				Index: s.Index,
				Codec: s.CodecName,
				Lang:  s.Tags.Language,
				Title: s.Tags.Title,
			})
		}
	}
	return probe, nil
}

// normalizeContainer folds ffprobe's format_name into a common container name.
func normalizeContainer(formatName string) string {
	names := strings.Split(formatName, ",")
	for _, n := range names {
		switch n {
		case "mov", "mp4", "m4v":
			return "mp4" // mov / mp4 / m4v are one family
		case "matroska", "webm":
			if n == "webm" {
				return "webm"
			}
			return "mkv"
		case "avi":
			return "avi"
		}
	}
	// Otherwise take the first name as-is ("mov,mp4,m4v,3gp" and the like).
	if len(names) > 0 {
		return names[0]
	}
	return formatName
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
