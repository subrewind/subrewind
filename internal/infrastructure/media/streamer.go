// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// stderrTailLimit is how much of ffmpeg's stderr is kept for an error message
// (about 4 KB). When ffmpeg fails the real cause (missing encoder, conflicting
// options) is in the last few lines; the stream dump before it has no
// diagnostic value.
const stderrTailLimit = 4096

// HardwareAcceleration is the transcode tier's hardware acceleration method.
type HardwareAcceleration string

const (
	HWAccelNone         HardwareAcceleration = "none"         // software libx264 (default)
	HWAccelQSV          HardwareAcceleration = "qsv"          // Intel Quick Sync Video
	HWAccelVAAPI        HardwareAcceleration = "vaapi"        // Linux VA-API (Intel / AMD)
	HWAccelNVENC        HardwareAcceleration = "nvenc"        // NVIDIA NVENC / NVDEC
	HWAccelVideoToolbox HardwareAcceleration = "videotoolbox" // macOS VideoToolbox
)

// defaultHWAccelDevice is the device node used by vaapi / qsv when none is
// configured (the usual node inside a container).
const defaultHWAccelDevice = "/dev/dri/renderD128"

// ParseHardwareAcceleration normalizes a configured value (case-insensitive,
// surrounding whitespace trimmed); unknown values return ok=false.
func ParseHardwareAcceleration(s string) (HardwareAcceleration, bool) {
	switch h := HardwareAcceleration(strings.ToLower(strings.TrimSpace(s))); h {
	case HWAccelNone, HWAccelQSV, HWAccelVAAPI, HWAccelNVENC, HWAccelVideoToolbox:
		return h, true
	}
	return "", false
}

// Streamer opens HLS window sessions with ffmpeg (implements library.Streamer).
//
// It is a separate type from FFmpeg (embedded-subtitle extraction): that one
// writes subtitle bytes to stdout and exits; this one starts a long-lived
// process that keeps writing segments into a directory, and the caller decides
// when it ends.
type Streamer struct {
	Binary string // ffmpeg executable path
	// ProbeBinary is the ffprobe executable path; when empty it is derived
	// from the ffmpeg path's directory (ffmpeg -> ffprobe).
	ProbeBinary string
	// HWAccel is the transcode tier's hardware acceleration; none = software
	// libx264. The remux tier does not encode, so it is unaffected.
	HWAccel HardwareAcceleration
	// HWAccelDevice is the device node for vaapi / qsv.
	HWAccelDevice string
	// ProbeTimeout bounds the ffprobe / ffmpeg runs that precede a session
	// start; <= 0 falls back to 30s.
	ProbeTimeout time.Duration
}

var _ library.Streamer = (*Streamer)(nil)

// NewStreamer returns a streamer running the ffmpeg binary at binary with the
// given hardware acceleration; an empty hwAccelDevice falls back to
// /dev/dri/renderD128.
func NewStreamer(binary string, hwAccel HardwareAcceleration, hwAccelDevice string) *Streamer {
	if hwAccelDevice == "" {
		hwAccelDevice = defaultHWAccelDevice
	}
	return &Streamer{Binary: binary, HWAccel: hwAccel, HWAccelDevice: hwAccelDevice, ProbeTimeout: defaultProbeTimeout}
}

// WithProbe sets the ffprobe path (ffmpeg and ffprobe are two separate
// configuration values; nothing is derived). Call it during wiring.
func (s *Streamer) WithProbe(binary string) *Streamer {
	s.ProbeBinary = binary
	return s
}

// Fixed file names inside a session directory (the GET …/play/{sessionId}/{file}
// contract knows only these three).
const (
	PlaylistName = "index.m3u8"
	InitName     = "init.mp4"
)

// SegmentName returns the file name of the n-th segment (n from 0, zero-padded
// to three digits to match ffmpeg's seg_%03d).
func SegmentName(n int) string { return fmt.Sprintf("seg_%03d.m4s", n) }

// Start launches one ffmpeg process that reads the source from the window
// origin and keeps writing HLS (fMP4 segments) into req.Dir per req.Plan until
// the source ends or Stop is called.
//
// Before returning it works out the window origin: for the remux tier, `-ss`
// lands on the keyframe nearest before the requested time; for the transcode
// tier it equals the requested value (see probeStart). ctx bounds only the
// start-up (probing + launching); the process itself lives as long as the
// session (Stop / idle cleanup) and is not tied to the request's ctx —
// otherwise ffmpeg would be killed the moment the ticket request returned.
func (s *Streamer) Start(ctx domain.Context, req library.StreamRequest) (library.StreamSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	originMs, fps := req.StartMs, 0.0
	switch req.Plan.Tier {
	case library.TierRemux:
		var err error
		if originMs, err = s.remuxLandingMs(ctx, req.Src, req.StartMs); err != nil {
			return nil, err
		}
	case library.TierTranscode:
		var err error
		if fps, err = s.frameRate(ctx, req.Src); err != nil {
			return nil, err
		}
	}
	// ffmpeg must be pointed at the **requested time**, not the measured
	// landing: seeking is not idempotent (measured: -ss 594.135 lands at
	// 593.134, -ss 576.743 at 566.316), so seeking again from the landing
	// point drops one more GOP and the ticket's origin no longer matches the
	// actual content. Measurement and session use the same requested time, so
	// both land in the same place.
	args, err := streamArgs(streamSpec{
		Src: req.Src, Dir: req.Dir, Plan: req.Plan, StartMs: req.StartMs, Fps: fps,
		ReadAheadSec: req.ReadAheadSec, HWAccel: s.HWAccel, HWAccelDevice: s.HWAccelDevice,
	})
	if err != nil {
		return nil, err
	}
	// exec.Command, not CommandContext: the process belongs to the session,
	// not to the request (see the method comment).
	cmd := exec.Command(s.Binary, args...)
	cmd.Stdin = nil
	stderr := &tailBuffer{limit: stderrTailLimit}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	sess := &ffmpegSession{cmd: cmd, stderr: stderr, originMs: originMs, done: make(chan struct{})}
	go sess.wait()
	return sess, nil
}

// remuxLandingMs asks ffmpeg where the remux tier's `-ss <startMs>` actually
// lands (source timestamp, milliseconds).
//
// Why not derive it from a keyframe table on the server: which keyframe
// ffmpeg's input seek lands on depends on the demuxer's index and seek
// semantics, and is **not** "the nearest keyframe <= target". Measured on mkv
// + 10-bit HEVC (with B-frame reordering): a request for 594.135 (a keyframe
// itself) lands at 593.134, a request for 576.8 at 566.316 instead of 576.743
// — very close to the target it lands on the *previous* keyframe, with a
// boundary width that varies by position (0.06–0.37 s) and no derivable rule.
// The window origin is the client's reference for subtitle timing, so a few
// milliseconds off is a subtitle offset.
//
// So the same ffmpeg with the same input arguments copies a single packet and
// reports the first packet's pts:
// `-ss <startMs> -copyts -i <src> -frames:v 1 -map 0:V:0 -c copy -f framecrc -`,
// one stdout line `stream,dts,pts,size,crc` (time columns in milliseconds).
// Same seek semantics as the real session, so the result necessarily matches.
// No decoding, one packet read: 0.05 s warm, 0.12 s cold.
//
// A request before the first keyframe lands at the start of the file and
// reports that pts (usually 0). When not a single packet can be copied (empty
// file, missing stream) it returns 0.
func (s *Streamer) remuxLandingMs(ctx context.Context, src string, startMs int64) (int64, error) {
	out, err := s.runFFmpeg(ctx,
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-ss", seconds(startMs), "-copyts", "-i", src,
		"-frames:v", "1", "-map", "0:V:0", "-c", "copy", "-f", "framecrc", "-")
	if err != nil {
		return 0, err
	}
	return firstFramePtsMs(out), nil
}

// firstFramePtsMs parses framecrc output: each line `stream_index,dts,pts,size,crc`
// with time columns in milliseconds. It returns the pts of the first video
// packet, or 0 when unparseable.
func firstFramePtsMs(framecrcOutput string) int64 {
	for _, line := range strings.Split(framecrcOutput, "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) < 3 {
			continue
		}
		pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		if err != nil {
			continue
		}
		return max(0, pts)
	}
	return 0
}

// runFFmpeg runs ffmpeg once with a timeout and returns stdout; on failure the
// error carries a stderr summary.
func (s *Streamer) runFFmpeg(ctx context.Context, args ...string) (string, error) {
	timeout := s.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.Binary, args...)
	cmd.Stdin = nil
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ffmpeg: %w: %s", err, truncate(stderr.String(), 200))
	}
	return stdout.String(), nil
}

// frameRate returns the first video stream's frame rate (r_frame_rate); a
// missing or unparseable stream yields 0 (keyframe interval falls back to the
// default).
func (s *Streamer) frameRate(ctx context.Context, src string) (float64, error) {
	out, err := s.probe(ctx, "-select_streams", "V:0",
		"-show_entries", "stream=r_frame_rate", "-of", "default=noprint_wrappers=1:nokey=1", src)
	if err != nil {
		return 0, err
	}
	return parseRate(strings.TrimSpace(out)), nil
}

// probe runs ffprobe (-v error) once with a timeout and returns stdout; on
// failure the error carries a stderr summary.
func (s *Streamer) probe(ctx context.Context, args ...string) (string, error) {
	timeout := s.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, s.probeBinary(), append([]string{"-v", "error"}, args...)...)
	cmd.Stdin = nil
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ffprobe: %w: %s", err, truncate(stderr.String(), 200))
	}
	return stdout.String(), nil
}

// probeBinary is the ffprobe path: the explicit one when set, otherwise derived
// from the ffmpeg path's directory (keeping the extension if there is one).
func (s *Streamer) probeBinary() string {
	if s.ProbeBinary != "" {
		return s.ProbeBinary
	}
	dir, base := filepath.Split(s.Binary)
	return filepath.Join(dir, "ffprobe"+filepath.Ext(base))
}

// parseRate parses ffprobe's fractional frame rate ("24000/1001"); a plain
// decimal is accepted too. Unparseable input returns 0.
func parseRate(s string) float64 {
	num, den, ok := strings.Cut(s, "/")
	if !ok {
		f, _ := strconv.ParseFloat(s, 64)
		return f
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || d == 0 {
		return 0
	}
	return n / d
}

func seconds(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }

// ffmpegSession is one running ffmpeg HLS process (implements library.StreamSession).
type ffmpegSession struct {
	cmd      *exec.Cmd
	stderr   *tailBuffer
	originMs int64
	done     chan struct{}
	stopOnce sync.Once
	err      error // written before done closes, read-only afterwards
}

var _ library.StreamSession = (*ffmpegSession)(nil)

func (s *ffmpegSession) OriginMs() int64       { return s.originMs }
func (s *ffmpegSession) Done() <-chan struct{} { return s.done }

// Err is meaningful only after Done has closed: a non-zero ffmpeg exit yields
// an error with the stderr tail; a normal end or a kill yields nil.
func (s *ffmpegSession) Err() error { return s.err }

// Stop ends the process and blocks until it has exited. Safe to call
// repeatedly; a process that already exited on its own returns at once.
func (s *ffmpegSession) Stop() {
	s.stopOnce.Do(func() { _ = s.cmd.Process.Kill() })
	<-s.done
}

// wait waits for the process to exit. Termination by signal (Stop / idle
// cleanup / service shutdown) is an expected end and not an error; any other
// non-zero exit is recorded as an error with the stderr tail.
func (s *ffmpegSession) wait() {
	err := s.cmd.Wait()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != -1 {
			s.err = fmt.Errorf("ffmpeg: %w: %s", err, s.stderr.String())
		}
	}
	close(s.done)
}

// tailBuffer is an io.Writer keeping only the last limit bytes (ffmpeg's
// stderr can be long, and the diagnostics are at its end).
type tailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

// String returns the retained tail. The buffer is already capped at limit, so
// this only trims surrounding whitespace — a second truncation by character
// count would defeat the 4 KB cap and cut off the diagnostic line again.
func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}
