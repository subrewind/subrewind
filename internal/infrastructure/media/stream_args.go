// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"fmt"
	"math"
	"strconv"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// streamSpec is every input needed to build one HLS window session's argv.
type streamSpec struct {
	Src  string
	Dir  string
	Plan library.PlaybackPlan
	// StartMs is ffmpeg's input seek target (seconds). The remux tier passes
	// the **requested time**, not the measured landing — seeking is not
	// idempotent, and seeking again from the landing drops one more GOP (see
	// Streamer.Start). The window origin is reported separately by the session.
	StartMs int64
	// Fps is the source video frame rate, used only for the transcode tier's
	// keyframe interval; 0 falls back to defaultKeyint.
	Fps float64
	// ReadAheadSec caps the read-ahead (seconds): read freely for this long,
	// then only at real-time speed. <= 0 means no throttle.
	ReadAheadSec  int
	HWAccel       HardwareAcceleration
	HWAccelDevice string
}

// Segment and keyframe parameters (aligned with Jellyfin's defaults: 2 s
// segments, ~2 s keyframe interval, EVENT playlist, fMP4).
const (
	hlsSegmentSeconds = 2
	// defaultKeyint is the keyframe interval when the frame rate is unknown
	// (24 fps × 2 s).
	defaultKeyint = 48
	// x264CRF / x264Preset follow Jellyfin's defaults: crf 23, veryfast.
	x264CRF    = "23"
	x264Preset = "veryfast"
	// audioBitrate is the re-encoded audio bitrate (Jellyfin default 160k).
	audioBitrate = "160k"
	// h264Profile / h264Level take Jellyfin's compatibility baseline: High@4.1.
	h264Profile = "high"
	h264Level   = "4.1"
)

// streamArgs builds the full argv of an HLS window session (without the
// executable name).
//
//	-ss <start> -i <src>               input seek: remux lands on a keyframe, transcode is exact
//	-map 0:V:0 -map 0:a:0              first video and audio stream only; embedded subtitles stay out of the
//	                                    window (subtitles are served as VTT per cue by the server)
//	-c copy -tag:v hvc1                remux: stream copy. hvc1 is required for Safari to play HEVC
//	                                    (it rejects hev1; no side effect for h264)
//	-c:v libx264 … -c:a aac            transcode: video re-encoded H.264 High@4.1 crf23 veryfast yuv420p,
//	                                    keyframe interval = 2 s × fps (aligned with segments); audio only
//	                                    re-encoded when not in the client's capabilities
//	-readrate 1 -readrate_initial_burst <N>   read-ahead throttle (transcode only): read freely for N seconds,
//	                                    then at real-time speed, so CPU does not stay pegged with nobody watching
//	-f hls -hls_time 2 -hls_playlist_type event -hls_segment_type fmp4
//	-hls_fmp4_init_filename init.mp4 -hls_segment_filename seg_%03d.m4s index.m3u8
//
// Hardware acceleration (transcode tier with video re-encoding): the decoder
// side and an encoder of the same family are picked per HWAccel, shaped like
// Jellyfin — qsv / vaapi decoded frames feed their encoders directly (one
// less download), nvenc decodes with CUDA, VideoToolbox decodes to system
// memory frames.
func streamArgs(sp streamSpec) ([]string, error) {
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-ss", seconds(sp.StartMs),
	}
	if sp.Plan.Tier == library.TierTranscode && !sp.Plan.CopyVideo {
		args = append(args, decodeArgs(sp.HWAccel, sp.HWAccelDevice)...)
		if sp.ReadAheadSec > 0 {
			args = append(args, "-readrate", "1", "-readrate_initial_burst", strconv.Itoa(sp.ReadAheadSec))
		}
	}
	args = append(args, "-i", sp.Src, "-map", "0:V:0", "-map", "0:a:0")
	if sp.Plan.Tier == library.TierRemux {
		args = append(args, "-c", "copy", "-tag:v", "hvc1")
	} else {
		if sp.Plan.CopyVideo {
			// Video decodes, only audio needs re-encoding: video is still
			// copied (and still needs hvc1, see above).
			args = append(args, "-c:v", "copy", "-tag:v", "hvc1")
		} else {
			video, err := encodeVideoArgs(sp)
			if err != nil {
				return nil, err
			}
			args = append(args, video...)
		}
		if sp.Plan.CopyAudio {
			args = append(args, "-c:a", "copy")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", audioBitrate)
		}
	}
	args = append(args,
		"-f", "hls",
		"-hls_time", strconv.Itoa(hlsSegmentSeconds),
		"-hls_playlist_type", "event",
		"-hls_segment_type", "fmp4",
		// temp_file: segments are written as .tmp and atomically renamed once
		// complete. The server treats "file exists = fully written"; without
		// this the first playback requests would read half-written segments.
		// The playlist and init are not governed by this option and are
		// guarded separately by the interface layer.
		"-hls_flags", "temp_file",
		"-hls_fmp4_init_filename", InitName,
		"-hls_segment_filename", sp.Dir+"/seg_%03d.m4s",
		sp.Dir+"/"+PlaylistName,
	)
	return args, nil
}

// decodeArgs is the hardware decode acceleration on the input side (placed
// before -i).
func decodeArgs(hw HardwareAcceleration, device string) []string {
	switch hw {
	case HWAccelQSV:
		return []string{"-hwaccel", "qsv", "-hwaccel_output_format", "qsv"}
	case HWAccelVAAPI:
		return []string{"-hwaccel", "vaapi", "-hwaccel_device", device, "-hwaccel_output_format", "vaapi"}
	case HWAccelNVENC:
		return []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}
	case HWAccelVideoToolbox:
		return []string{"-hwaccel", "videotoolbox"}
	}
	return nil
}

// encodeVideoArgs is the video re-encoding output side.
func encodeVideoArgs(sp streamSpec) ([]string, error) {
	if sp.HWAccel == "" {
		sp.HWAccel = HWAccelNone
	}
	keyint := defaultKeyint
	if sp.Fps > 0 {
		keyint = max(1, int(math.Round(hlsSegmentSeconds*sp.Fps)))
	}
	switch sp.HWAccel {
	case HWAccelNone:
		return []string{
			"-c:v", "libx264", "-preset", x264Preset, "-crf", x264CRF,
			"-pix_fmt", "yuv420p", "-profile:v", h264Profile, "-level:v", h264Level,
			"-g", strconv.Itoa(keyint),
			"-x264-params", fmt.Sprintf("keyint=%d:min-keyint=%d:scenecut=0", keyint, keyint),
		}, nil
	case HWAccelQSV:
		return []string{"-c:v", "h264_qsv", "-preset", "veryfast", "-global_quality", "23",
			"-profile:v", h264Profile, "-level", h264Level, "-g", strconv.Itoa(keyint)}, nil
	case HWAccelVAAPI:
		return []string{"-c:v", "h264_vaapi", "-qp", "23",
			"-profile:v", h264Profile, "-level", h264Level, "-g", strconv.Itoa(keyint)}, nil
	case HWAccelNVENC:
		return []string{"-c:v", "h264_nvenc", "-preset", "p4", "-rc", "vbr", "-cq", "23",
			"-profile:v", h264Profile, "-level", h264Level, "-g", strconv.Itoa(keyint)}, nil
	case HWAccelVideoToolbox:
		return []string{"-c:v", "h264_videotoolbox", "-q:v", "65",
			"-profile:v", h264Profile, "-level", h264Level, "-g", strconv.Itoa(keyint)}, nil
	}
	return nil, fmt.Errorf("unsupported hardware acceleration %q", sp.HWAccel)
}
