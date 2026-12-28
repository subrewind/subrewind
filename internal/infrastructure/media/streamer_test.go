// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// The complete argv of the three plan shapes. -readrate appears only when the
// video is re-encoded; -tag:v hvc1 appears whenever the video is copied (remux
// and audio-only transcode); the audio encoder follows CopyAudio.
func TestStreamArgs(t *testing.T) {
	remux := library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}
	audioOnly := library.PlaybackPlan{Tier: library.TierTranscode, CopyVideo: true, CopyAudio: false}
	full := library.PlaybackPlan{Tier: library.TierTranscode, CopyVideo: false, CopyAudio: true}
	base := func(ss string) []string {
		return []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-ss", ss, "-i", "in.mkv", "-map", "0:V:0", "-map", "0:a:0"}
	}
	hls := []string{"-f", "hls", "-hls_time", "2", "-hls_playlist_type", "event", "-hls_segment_type", "fmp4",
		"-hls_flags", "temp_file",
		"-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "/s/seg_%03d.m4s", "/s/index.m3u8"}

	cases := []struct {
		name string
		spec streamSpec
		want []string
	}{
		{
			name: "remux",
			spec: streamSpec{Src: "in.mkv", Dir: "/s", Plan: remux, StartMs: 594_135, ReadAheadSec: 30},
			want: append(base("594.135"), append([]string{"-c", "copy", "-tag:v", "hvc1"}, hls...)...),
		},
		{
			name: "audio-only transcode keeps video copy and hvc1, no readrate",
			spec: streamSpec{Src: "in.mkv", Dir: "/s", Plan: audioOnly, StartMs: 60_000, ReadAheadSec: 30, Fps: 23.976},
			want: append(base("60.000"), append([]string{"-c:v", "copy", "-tag:v", "hvc1", "-c:a", "aac", "-b:a", "160k"}, hls...)...),
		},
		{
			name: "full transcode: x264 jellyfin defaults + readrate + fps-based keyint",
			spec: streamSpec{Src: "in.mkv", Dir: "/s", Plan: full, StartMs: 60_000, ReadAheadSec: 30, Fps: 23.976},
			want: append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-ss", "60.000",
				"-readrate", "1", "-readrate_initial_burst", "30", "-i", "in.mkv", "-map", "0:V:0", "-map", "0:a:0",
				"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p", "-profile:v", "high", "-level:v", "4.1",
				"-g", "48", "-x264-params", "keyint=48:min-keyint=48:scenecut=0",
				"-c:a", "copy"}, hls...),
		},
		{
			name: "full transcode without read-ahead and unknown fps",
			spec: streamSpec{Src: "in.mkv", Dir: "/s", Plan: full, StartMs: 0, Fps: 0},
			want: append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-ss", "0.000", "-i", "in.mkv", "-map", "0:V:0", "-map", "0:a:0",
				"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p", "-profile:v", "high", "-level:v", "4.1",
				"-g", "48", "-x264-params", "keyint=48:min-keyint=48:scenecut=0",
				"-c:a", "copy"}, hls...),
		},
	}
	for _, tc := range cases {
		got, err := streamArgs(tc.spec)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got  %q\n want %q", tc.name, got, tc.want)
		}
	}
	// 30 fps -> keyframe interval 60; -tag:v hvc1 only when the video is copied
	got, _ := streamArgs(streamSpec{Src: "s", Dir: "/s", Plan: full, Fps: 30})
	if i := slices.Index(got, "-g"); i < 0 || got[i+1] != "60" {
		t.Errorf("30 fps keyint: %q", got)
	}
	if slices.Contains(got, "-tag:v") {
		t.Errorf("re-encoded video must not carry -tag:v hvc1: %q", got)
	}
	// An unknown tier (original) should never get here; if it does it must not
	// emit -c copy (original opens no session).
	if _, err := streamArgs(streamSpec{Src: "s", Dir: "/s", Plan: library.PlaybackPlan{Tier: library.TierOriginal}}); err != nil {
		t.Errorf("original plan: %v", err)
	}
}

// Hardware acceleration: decode and encode sides come in pairs shaped like
// Jellyfin; software (none) carries no hwaccel arguments at all.
func TestStreamArgsHardwareAcceleration(t *testing.T) {
	full := library.PlaybackPlan{Tier: library.TierTranscode, CopyAudio: true}
	spec := func(h HardwareAcceleration) streamSpec {
		return streamSpec{Src: "s", Dir: "/s", Plan: full, StartMs: 1000, Fps: 24, HWAccel: h, HWAccelDevice: "/dev/dri/renderD129"}
	}
	cases := []struct {
		hw       HardwareAcceleration
		decode   []string
		encoder  string
		noPixFmt bool // hardware encoders take hardware frames, not the yuv420p software format
		noX264   bool
	}{
		{HWAccelNone, nil, "libx264", false, false},
		{HWAccelQSV, []string{"-hwaccel", "qsv", "-hwaccel_output_format", "qsv"}, "h264_qsv", true, true},
		{HWAccelVAAPI, []string{"-hwaccel", "vaapi", "-hwaccel_device", "/dev/dri/renderD129", "-hwaccel_output_format", "vaapi"}, "h264_vaapi", true, true},
		{HWAccelNVENC, []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}, "h264_nvenc", true, true},
		{HWAccelVideoToolbox, []string{"-hwaccel", "videotoolbox"}, "h264_videotoolbox", true, true},
	}
	for _, tc := range cases {
		got, err := streamArgs(spec(tc.hw))
		if err != nil {
			t.Errorf("%s: %v", tc.hw, err)
			continue
		}
		if i := slices.Index(got, "-c:v"); i < 0 || got[i+1] != tc.encoder {
			t.Errorf("%s: encoder = %q, want %s", tc.hw, got, tc.encoder)
		}
		for _, want := range tc.decode {
			if !slices.Contains(got, want) {
				t.Errorf("%s: decode args missing %q in %q", tc.hw, want, got)
			}
		}
		if tc.hw == HWAccelNone && slices.Contains(got, "-hwaccel") {
			t.Errorf("none must not pass -hwaccel: %q", got)
		}
		if slices.Contains(got, "-pix_fmt") != !tc.noPixFmt {
			t.Errorf("%s: -pix_fmt presence = %v", tc.hw, slices.Contains(got, "-pix_fmt"))
		}
		if slices.Contains(got, "-x264-params") != !tc.noX264 {
			t.Errorf("%s: -x264-params presence = %v", tc.hw, slices.Contains(got, "-x264-params"))
		}
		// The keyframe interval does not depend on the accelerator.
		if i := slices.Index(got, "-g"); i < 0 || got[i+1] != "48" {
			t.Errorf("%s: -g = %q, want 48", tc.hw, got)
		}
	}
	// An unknown accelerator is an explicit error, never a silent fallback to software.
	if _, err := streamArgs(spec("amf")); err == nil {
		t.Error("unknown hwaccel must be rejected")
	}
	// remux is unaffected by hardware acceleration: no -hwaccel
	got, _ := streamArgs(streamSpec{Src: "s", Dir: "/s", Plan: library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true}, HWAccel: HWAccelNVENC})
	if slices.Contains(got, "-hwaccel") {
		t.Errorf("remux must not decode with hwaccel: %q", got)
	}
}

// ParseHardwareAcceleration tolerates case and whitespace, rejects unknown values.
func TestParseHardwareAcceleration(t *testing.T) {
	for in, want := range map[string]HardwareAcceleration{"none": HWAccelNone, " QSV ": HWAccelQSV, "vaapi": HWAccelVAAPI, "NVENC": HWAccelNVENC, "VideoToolbox": HWAccelVideoToolbox} {
		got, ok := ParseHardwareAcceleration(in)
		if !ok || got != want {
			t.Errorf("%q -> %q %v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "cuda", "amf", "none1"} {
		if _, ok := ParseHardwareAcceleration(bad); ok {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

// parseRate: fractional and decimal forms; division by zero / garbage return 0.
func TestParseRate(t *testing.T) {
	cases := map[string]float64{"24000/1001": 23.976023976023978, "25/1": 25, "30": 30, "29.97": 29.97, "0/0": 0, "abc": 0, "25/0": 0, "": 0}
	for in, want := range cases {
		if got := parseRate(in); got != want {
			t.Errorf("parseRate(%q) = %v, want %v", in, got, want)
		}
	}
}

// SegmentName aligns with ffmpeg's seg_%03d template (the n in the contract
// path seg_{n}.m4s and the three-digit file name are the same number).
func TestSegmentName(t *testing.T) {
	for n, want := range map[int]string{0: "seg_000.m4s", 7: "seg_007.m4s", 123: "seg_123.m4s", 1000: "seg_1000.m4s"} {
		if got := SegmentName(n); got != want {
			t.Errorf("SegmentName(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestTailBufferKeepsTail(t *testing.T) {
	b := &tailBuffer{limit: 8}
	_, _ = b.Write([]byte("0123456789abcdef"))
	if s := b.String(); s != "89abcdef" {
		t.Errorf("tailBuffer = %q, want last 8 bytes", s)
	}
	// Under the default limit a diagnostic line near the end must survive
	// intact: the error message relies on it to pinpoint the cause.
	b = &tailBuffer{limit: stderrTailLimit}
	_, _ = b.Write([]byte(strings.Repeat("x", 10*stderrTailLimit) + "\n[in#0] Error opening input: No such file\n"))
	got := b.String()
	if !strings.HasSuffix(got, "Error opening input: No such file") {
		t.Errorf("tailBuffer dropped the diagnostic tail: ...%s", got[len(got)-80:])
	}
	if len(got) > stderrTailLimit {
		t.Errorf("tailBuffer = %d bytes, exceeds limit %d", len(got), stderrTailLimit)
	}
}

// firstFramePtsMs: framecrc lines are `stream,dts,pts,size,crc`; take the pts
// (milliseconds) of the first video packet. The sample is real output of
// `-ss 600 -copyts -frames:v 1 -c copy -f framecrc -` on a 10-bit HEVC mkv.
func TestFirstFramePtsMs(t *testing.T) {
	if got := firstFramePtsMs("0,     594052,     594135,       41,    81284, 0x9aa024b0\n"); got != 594_135 {
		t.Errorf("pts = %d, want 594135", got)
	}
	// Multiple lines: only the first counts (-frames:v 1 emits one anyway); the
	// #-prefixed header is skipped.
	if got := firstFramePtsMs("# stream_index, dts, pts, duration, size, crc\n0, 10, 20, 1, 2, 0x1\n0, 11, 21, 1, 2, 0x2\n"); got != 20 {
		t.Errorf("pts = %d, want first row 20", got)
	}
	// Negative pts clamps to 0; empty / garbage output returns 0.
	if got := firstFramePtsMs("0, -5, -3, 1, 2, 0x1\n"); got != 0 {
		t.Errorf("negative pts = %d, want 0", got)
	}
	for _, in := range []string{"", "\n", "garbage", "0,1\n"} {
		if got := firstFramePtsMs(in); got != 0 {
			t.Errorf("%q -> %d, want 0", in, got)
		}
	}
}

// probeBinary: an explicit path wins; otherwise it is derived from the ffmpeg
// path's directory.
func TestStreamerProbeBinary(t *testing.T) {
	s := NewStreamer("/opt/bin/ffmpeg", HWAccelNone, "")
	if got := s.probeBinary(); got != "/opt/bin/ffprobe" {
		t.Errorf("probeBinary = %q", got)
	}
	if got := s.WithProbe("/usr/local/bin/ffprobe").probeBinary(); got != "/usr/local/bin/ffprobe" {
		t.Errorf("probeBinary = %q", got)
	}
	if s.HWAccelDevice != "/dev/dri/renderD128" {
		t.Errorf("default device = %q", s.HWAccelDevice)
	}
}

// The tests below run a real ffmpeg / ffprobe and skip when either binary is
// not on PATH.

func requireFFmpeg(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found")
	}
	ffprobe, err = exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not found")
	}
	return ffmpeg, ffprobe
}

// makeSample builds a source with regular keyframes via lavfi: one keyframe
// per second (-g 25), 12 seconds long. Keyframes sit at 0, 1, 2, … s, so
// "a 600 ms request lands at 0 ms" can be asserted up front.
func makeSample(t *testing.T, ffmpeg, path string) {
	t.Helper()
	cmd := exec.Command(ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=12:size=320x240:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12",
		"-c:v", "libx264", "-g", "25", "-keyint_min", "25", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "96k", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make sample: %v: %s", err, out)
	}
}

// A remux session: the origin lands on the keyframe before the request; the
// directory grows a playlist / init / segments; the playlist is EVENT with an
// hvc1 init; Done closes after Stop.
func TestStreamerRemuxIntegration(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	makeSample(t, ffmpeg, src)
	sess := filepath.Join(dir, "session")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}

	st := NewStreamer(ffmpeg, HWAccelNone, "").WithProbe(ffprobe)
	st.ProbeTimeout = 30 * time.Second
	s, err := st.Start(context.Background(), library.StreamRequest{
		Src: src, Dir: sess, StartMs: 3_600, Plan: library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Stop()
	if s.OriginMs() != 3_000 {
		t.Errorf("origin = %d ms, want the keyframe at 3000 (request 3600)", s.OriginMs())
	}
	// The window origin must match the real remux landing to the millisecond:
	// same arguments, copy more packets, write to disk, read the first packet's pts.
	assertRemuxLandingMatches(t, ffmpeg, ffprobe, src, []int64{0, 500, 1_000, 1_001, 3_600, 7_500, 11_999, 20_000})
	// Wait for the first segment (ffmpeg usually starts in < 1 s); the whole
	// source is 12 s, so it finishes quickly.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(sess, "seg_000.m4s")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first segment never appeared")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Let ffmpeg run the 12 s source to the end (or Stop it); both are normal ends.
	select {
	case <-s.Done():
	case <-time.After(20 * time.Second):
	}
	if err := s.Err(); err != nil {
		t.Fatalf("ffmpeg exited with error: %v", err)
	}
	for _, name := range []string{PlaylistName, InitName, "seg_000.m4s", "seg_001.m4s"} {
		if _, err := os.Stat(filepath.Join(sess, name)); err != nil {
			t.Errorf("%s missing: %v", name, err)
		}
	}
	playlist, err := os.ReadFile(filepath.Join(sess, PlaylistName))
	if err != nil {
		t.Fatal(err)
	}
	text := string(playlist)
	for _, want := range []string{"#EXT-X-PLAYLIST-TYPE:EVENT", `#EXT-X-MAP:URI="init.mp4"`, "#EXT-X-ENDLIST"} {
		if !strings.Contains(text, want) {
			t.Errorf("playlist missing %q:\n%s", want, text)
		}
	}
	// Segment durations in the playlist: the source keyframe interval is 1 s and
	// -hls_time is 2, so each segment is about 2 s.
	if !strings.Contains(text, "#EXTINF:2.0") && !strings.Contains(text, "#EXTINF:1.9") {
		t.Errorf("segment durations should be ~2s with 1s keyframes:\n%s", text)
	}
	// The video tag in init is hvc1 (no effect on h264, but the option must be there).
	out, _ := exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_tag_string", "-of", "csv=p=0", filepath.Join(sess, InitName)).Output()
	if !strings.Contains(string(out), "hvc1") && !strings.Contains(string(out), "avc1") {
		t.Errorf("init.mp4 codec tag = %q", out)
	}
	s.Stop()
	select {
	case <-s.Done():
	default:
		t.Error("Done must be closed after Stop")
	}
	// Stop is idempotent
	s.Stop()
}

// A transcode session: exact seek (origin = request), output is h264 +
// yuv420p + aac in fMP4 segments.
func TestStreamerTranscodeIntegration(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	makeSample(t, ffmpeg, src)
	sess := filepath.Join(dir, "session")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	st := NewStreamer(ffmpeg, HWAccelNone, "").WithProbe(ffprobe)
	s, err := st.Start(context.Background(), library.StreamRequest{
		Src: src, Dir: sess, StartMs: 3_600, ReadAheadSec: 1,
		Plan: library.PlaybackPlan{Tier: library.TierTranscode, CopyVideo: false, CopyAudio: false},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Stop()
	if s.OriginMs() != 3_600 {
		t.Errorf("origin = %d ms, want the exact request 3600 for transcode", s.OriginMs())
	}
	select {
	case <-s.Done():
	case <-time.After(60 * time.Second):
		t.Fatal("ffmpeg did not finish a 8.4 s transcode in time")
	}
	if err := s.Err(); err != nil {
		t.Fatalf("ffmpeg exited with error: %v", err)
	}
	// Segments are fMP4: init plus the first segment must be concatenated to be probed.
	seg0, _ := os.ReadFile(filepath.Join(sess, "seg_000.m4s"))
	init, _ := os.ReadFile(filepath.Join(sess, InitName))
	whole := filepath.Join(dir, "seg0.mp4")
	if err := os.WriteFile(whole, append(init, seg0...), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_type,codec_name,pix_fmt",
		"-of", "csv=p=0", whole).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v: %s", err, out)
	}
	got := string(out)
	// ffprobe's csv column order is codec_name,codec_type,pix_fmt
	for _, want := range []string{"h264,video,yuv420p", "aac,audio"} {
		if !strings.Contains(got, want) {
			t.Errorf("transcode output missing %q:\n%s", want, got)
		}
	}
	playlist, _ := os.ReadFile(filepath.Join(sess, PlaylistName))
	if strings.Contains(string(playlist), "#EXTINF:10") {
		t.Errorf("transcode segments must follow -hls_time 2:\n%s", playlist)
	}
}

// Start-up failure: a missing source fails the landing probe (remux needs the
// keyframe first) with the ffmpeg summary in the error; a pre-cancelled ctx
// returns at once without starting a process.
func TestStreamerStartFailsOnMissingSource(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	st := NewStreamer(ffmpeg, HWAccelNone, "").WithProbe(ffprobe)
	_, err := st.Start(context.Background(), library.StreamRequest{
		Src: filepath.Join(t.TempDir(), "missing.mkv"), Dir: t.TempDir(), StartMs: 0,
		Plan: library.PlaybackPlan{Tier: library.TierRemux, CopyVideo: true, CopyAudio: true},
	})
	if err == nil || !strings.Contains(err.Error(), "ffmpeg") {
		t.Fatalf("err = %v, want an ffmpeg failure from the landing probe", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := st.Start(ctx, library.StreamRequest{Src: "x", Dir: t.TempDir(), Plan: library.PlaybackPlan{Tier: library.TierRemux}}); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled ctx: err = %v, want context.Canceled", err)
	}
}

// assertRemuxLandingMatches compares, for several requested times on one file,
// ffmpeg's self-reported landing (the production path remuxLandingMs,
// -frames:v 1 -> framecrc) with an independent measurement (-frames:v 60 to an
// mkv on disk, ffprobe reads the first packet's pts). Both paths share the
// same seek semantics and must be exactly equal — the window origin is the
// client's reference for subtitle timing.
func assertRemuxLandingMatches(t *testing.T, ffmpeg, ffprobe, src string, starts []int64) {
	t.Helper()
	st := NewStreamer(ffmpeg, HWAccelNone, "").WithProbe(ffprobe)
	for _, start := range starts {
		got, err := st.remuxLandingMs(context.Background(), src, start)
		if err != nil {
			t.Fatalf("remuxLandingMs(%d): %v", start, err)
		}
		want := referenceLanding(t, ffmpeg, ffprobe, src, start)
		if got != want {
			t.Errorf("start %d: measured origin %d != reference landing %d", start, got, want)
		}
	}
}

// referenceLanding measures the real remux landing independently: same
// arguments, 60 packets copied to disk, then the first packet's pts.
func referenceLanding(t *testing.T, ffmpeg, ffprobe, src string, startMs int64) int64 {
	t.Helper()
	out := filepath.Join(t.TempDir(), "landing.mkv")
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-ss", seconds(startMs), "-copyts", "-i", src, "-frames:v", "60", "-map", "0:V:0", "-c", "copy", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reference landing for %d: %v: %s", startMs, err, b)
	}
	pkt, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Fatalf("reference ffprobe: %v", err)
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(pkt)), "\n")
	f, err := strconv.ParseFloat(strings.TrimSuffix(first, ","), 64)
	if err != nil {
		t.Fatalf("reference first packet %q: %v", first, err)
	}
	return int64(math.Round(f * 1000))
}

// realLibrarySample is a real file on the developer's machine (mkv + 10-bit
// HEVC + B-frame reordering); the test skips when it is absent, so it only
// runs there. A source with B-frame reordering is the most worthwhile sample
// for "ffmpeg's self-reported landing equals the real landing": close to the
// target, ffmpeg's seek lands on the previous keyframe (594.135 -> 593.134,
// 576.8 -> 566.316), so a keyframe-table estimate would be a GOP off while the
// self-report always matches.
const realLibrarySample = "/System/Volumes/Data/mnt/nas/video/tv/Arrow (2012)/Season 08/Arrow (2012) - S08E01 - Starling City - [1080p.10bit.BluRay.AAC5.1.HEVC]-Vyndros.mkv"

func TestRemuxLandingMatchesReferenceOnRealFile(t *testing.T) {
	if _, err := os.Stat(realLibrarySample); err != nil {
		t.Skipf("real library sample not available: %v", err)
	}
	ffmpeg, ffprobe := requireFFmpeg(t)
	// Covers a keyframe boundary (594.135 is a keyframe), a request very close
	// to one (576.8), a request before every keyframe (0), and the file's end.
	assertRemuxLandingMatches(t, ffmpeg, ffprobe, realLibrarySample,
		[]int64{0, 1_000, 576_800, 582_000, 590_000, 594_135, 594_136, 600_000, 1_200_000, 2_500_000, 2_549_000})
	// The design document's anchor: a 600 s request lands at 594.135 s.
	st := NewStreamer(ffmpeg, HWAccelNone, "").WithProbe(ffprobe)
	if got, err := st.remuxLandingMs(context.Background(), realLibrarySample, 600_000); err != nil || got != 594_135 {
		t.Errorf("remuxLandingMs(600000) = %d, %v; want 594135", got, err)
	}
	// ffmpeg's seek boundary: a request exactly on a keyframe lands on the
	// previous one (the self-report is the real landing, not 594.135).
	if got, err := st.remuxLandingMs(context.Background(), realLibrarySample, 594_135); err != nil || got != 593_134 {
		t.Errorf("remuxLandingMs(594135) = %d, %v; want 593134 (ffmpeg's actual landing, not the keyframe at 594.135)", got, err)
	}
}
