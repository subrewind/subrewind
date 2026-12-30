// SPDX-License-Identifier: AGPL-3.0-only

// Package library defines the media library aggregates — MediaDirectory, Video,
// SubtitleCandidate, SubtitleSet — and the pure domain services around them:
// language normalization, subtitle pairing, file-change detection, and the
// playback tier decision.
package library

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
)

// MediaPath is an absolute path as seen from the server (normalized: no
// trailing /, symbolic links not resolved).
type MediaPath string

// Normalize returns the canonical form of p: the storage-side canonicalization
// (trailing / removed), applied identically on write and on read so lookups
// match. It is not input cleaning — user-pasted paths are cleaned by the web
// client before they are sent; the server never rewrites what a client sent,
// it only validates it.
func (p MediaPath) Normalize() MediaPath {
	s := strings.TrimRight(string(p), "/")
	if s == "" {
		s = "/"
	}
	return MediaPath(s)
}

// MediaDirectory is a root the user registered for scanning.
type MediaDirectory struct {
	ID           int64
	OwnerID      domain.OwnerID
	Path         MediaPath
	HostPathHint string // may be empty
	Alias        string
	Enabled      bool
	IndexScope   bool
	SortOrder    int
	CreatedAt    string
	UpdatedAt    string
	// ScanStartedAt / ScanCompletedAt are the only stored facts behind the
	// directory's scan state: when a scan was first requested for it, and when
	// one last finished successfully. Empty until the event happens.
	ScanStartedAt   string
	ScanCompletedAt string
	// Derived statistics, filled at query time.
	VideoCount int64
	CueCount   int64
	// PendingSets counts sets still waiting to be parsed into cues; NullLemmaCues
	// counts cues of imported sets that have no lemma data yet. Together they are
	// the directory's unfinished work.
	PendingSets   int64
	NullLemmaCues int64
}

// ScanState is a directory's progress through "scan + index" (ubiquitous
// language §4). It is never stored: a stored state goes stale exactly when a
// job is interrupted, and a stale "running" is indistinguishable from a real
// one — so the state is derived from the two timestamps and the unfinished-work
// counts instead.
type ScanState string

const (
	// ScanNotStarted means no scan was ever requested for the directory.
	ScanNotStarted ScanState = "not_started"
	// ScanUnfinished means a scan was requested but the work is not all done:
	// either no scan ever completed, or sets / lemmas are still missing.
	ScanUnfinished ScanState = "unfinished"
	// ScanFinished means a scan completed and nothing is left to do.
	ScanFinished ScanState = "finished"
)

// ScanState derives the directory's state. A failed set does not count as
// unfinished work: import_state='failed' is terminal and a resume must not
// retry it forever, so only pending sets and un-lemmatized cues are considered.
func (d MediaDirectory) ScanState() ScanState {
	if d.ScanStartedAt == "" {
		return ScanNotStarted
	}
	if d.ScanCompletedAt == "" || d.PendingSets > 0 || d.NullLemmaCues > 0 {
		return ScanUnfinished
	}
	return ScanFinished
}

// HasUnfinishedWork reports whether anything is left to do for this directory.
func (d MediaDirectory) HasUnfinishedWork() bool {
	return d.PendingSets > 0 || d.NullLemmaCues > 0
}

// MarkScanStarted records that a scan was requested for the directory. Only the
// first call writes: the field answers "was a scan ever requested", and a
// resume must not lose that.
func (d *MediaDirectory) MarkScanStarted(now string) {
	if d.ScanStartedAt != "" {
		return
	}
	d.ScanStartedAt = now
}

// MarkScanCompleted records that a scan finished successfully.
func (d *MediaDirectory) MarkScanCompleted(now string) {
	d.ScanCompletedAt = now
}

// VideoSource is where a video came from (ubiquitous language §3, video.source).
// A local video is a file on disk; an online video is a playback page captured
// by the extension (see the online package). Several paths guard with
// v.Source != SourceLocal before touching the file system — an online video has
// no file.
type VideoSource string

const (
	SourceLocal  VideoSource = "local"
	SourceOnline VideoSource = "online"
)

// VideoState is the file state of a video (ubiquitous language §3, state).
// Decided by the scan and persisted; "unchanged" neither re-parses nor resets
// the index state.
type VideoState string

const (
	VideoAdded       VideoState = "added"
	VideoUnchanged   VideoState = "unchanged"
	VideoChanged     VideoState = "changed"
	VideoMoved       VideoState = "moved"
	VideoRemoved     VideoState = "removed"
	VideoUnsupported VideoState = "unsupported"
)

// Video is the library's smallest file unit.
type Video struct {
	ID          int64
	OwnerID     domain.OwnerID
	DirectoryID *int64
	Source      VideoSource
	Path        MediaPath
	Filename    string
	Size        *int64
	MtimeMs     *int64
	Fingerprint string
	DurationMs  *int64
	Container   string
	VideoCodec  string
	AudioCodec  string
	State       VideoState
	ProbeError  string
	CreatedAt   string
	UpdatedAt   string
}

// TrackKind is the origin of a subtitle candidate.
type TrackKind string

const (
	TrackKindExternal TrackKind = "external"
	TrackKindEmbedded TrackKind = "embedded"
	// TrackKindUploaded has no write path in this scope; it is kept as a
	// reserved value because the candidate ranking and the skip logic in the
	// runner branch on it, and removing it would ripple through both.
	TrackKindUploaded TrackKind = "uploaded"
)

// SubtitleCandidate is one subtitle source discovered by a scan or an upload:
// a read-only record that carries no user calibration. A (video, language) pair
// may have several candidates, but only the one imported as a subtitle set
// produces cues.
type SubtitleCandidate struct {
	ID      int64
	OwnerID domain.OwnerID
	VideoID int64
	Lang    string // normalized primary tag (NormalizeLang); empty when unrecognized
	Kind    TrackKind
	Path    MediaPath
	// StreamIndex is the stream number of an embedded track; nil for external
	// and uploaded candidates. An embedded track has no file of its own, so
	// Size/MtimeMs stay nil.
	StreamIndex *int
	Format      string // srt/vtt/ass/ssa
	Title       string
	Size        *int64
	MtimeMs     *int64
	// SourceChanged means the source file's size/mtime no longer match what was
	// recorded. It is a hint only and never triggers a re-import — re-importing
	// is the user's explicit action.
	SourceChanged bool
	CreatedAt     string
	UpdatedAt     string
}

// ImportState is the import state of a subtitle set (import_state in the
// ubiquitous language).
type ImportState string

const (
	ImportPending  ImportState = "pending"  // set created, not yet parsed into cues
	ImportImported ImportState = "imported" // source parsed into cues
	ImportFailed   ImportState = "failed"   // parse failed; reason in SubtitleSet.ImportError
)

// SubtitleSet is the single subtitle source for one video in one language: a
// container of cues plus the import origin and the user's calibration. In the
// earlier design a "subtitle track" played both the origin and the container;
// the origin now belongs to SubtitleCandidate and this aggregate is only the
// container.
type SubtitleSet struct {
	ID      int64
	OwnerID domain.OwnerID
	VideoID int64
	Lang    string // normalized primary tag; "und" when unknown (the column is NOT NULL, see NormalizeLangOrUndetermined)
	// Label / AutoGenerated / SourceLang are display attributes of the subtitle
	// track (schema v3): tracks found by a local scan have none of them, only
	// an online capture (tracks the extension reads from the playback page) fills
	// them in. Lang decides the processor and dedup; SourceLang is only the
	// trace of the platform's raw tag (Bilibili ai-zh, YouTube en-US) — the two
	// are never derived from each other.
	Label         string
	AutoGenerated bool
	SourceLang    string
	// SourceCandidateID is the import origin; set to nil by the foreign key
	// when the candidate is deleted — the set and its cues stay.
	SourceCandidateID *int64
	// OffsetMs is a read-time playback offset; it never changes the cues' original
	// timings. Excluded affects search and auto-import only, never the import
	// itself.
	OffsetMs    int
	IsDefault   bool
	Excluded    bool
	ImportState ImportState
	ImportError string
	ImportedAt  string
	CreatedAt   string
	UpdatedAt   string
}

// The methods below hold the "at most one default set per video" invariant on
// SubtitleSet. The default set is a per-user fact.
//
// The fields stay exported, so this is a convention rather than compiler-enforced
// (see the domain package comment): assigning s.IsDefault directly compiles
// fine. To make a set the default go through MakeSoleDefault; to unset it, go
// through ClearDefault.

// ClearDefault unsets the default flag and reports whether anything changed
// (false when the set was not the default, so the caller need not write it
// back). now is supplied by the caller (RFC3339, the column's shape).
func (s *SubtitleSet) ClearDefault(now string) bool {
	if !s.IsDefault {
		return false
	}
	s.IsDefault = false
	s.UpdatedAt = now
	return true
}

// MakeSoleDefault makes this set the video's default and returns the other
// default sets that have to yield (copies already flagged non-default and
// re-stamped) — the caller persists each of them.
//
// siblings is every set of the same video, this one included (matched by ID;
// this set and any not-yet-persisted set with ID 0 are never treated as
// yielding). The method only computes in memory and touches no repository; for
// "sole" to actually hold, the caller must write the returned sets and this
// one in the same transaction.
//
// A nil return means no other default set had to yield.
func (s *SubtitleSet) MakeSoleDefault(siblings []SubtitleSet, now string) []SubtitleSet {
	var demoted []SubtitleSet
	for i := range siblings {
		if !siblings[i].IsDefault || siblings[i].ID == s.ID {
			continue
		}
		other := siblings[i]
		if other.ClearDefault(now) {
			demoted = append(demoted, other)
		}
	}
	s.IsDefault = true
	s.UpdatedAt = now
	return demoted
}

// VideoExtensions lists the video extensions the scan recognizes.
var VideoExtensions = map[string]bool{
	".mp4": true, ".mkv": true, ".mov": true, ".avi": true, ".webm": true, ".m4v": true,
}

// SubtitleExtensions lists the subtitle extensions the scan recognizes.
var SubtitleExtensions = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true,
}

// SubtitleFormatByExt maps a subtitle extension to its format name.
func SubtitleFormatByExt(ext string) (string, bool) {
	switch ext {
	case ".srt":
		return "srt", true
	case ".vtt":
		return "vtt", true
	case ".ass", ".ssa":
		return "ass", true
	}
	return "", false
}

// ChangeVerdict is the outcome of a file-change check.
type ChangeVerdict string

const (
	VerdictNew       ChangeVerdict = "new"
	VerdictUnchanged ChangeVerdict = "unchanged"
	VerdictChanged   ChangeVerdict = "changed"
)

// CompareFile compares a file on disk with the stored record: size + mtime, plus
// the fingerprint when fingerprinting is on.
//
// The fingerprint's job is to recognize a moved file (see findMovedCandidate),
// not to verify content on every rescan: the caller passes a freshly computed
// fingerprint only when size/mtime already match but the record has none (old
// data from before the switch was turned on — one backfill self-heals it); for
// every other unchanged file the file is not read and fingerprint is empty.
// Trade-off: content replaced while deliberately preserving size/mtime goes
// undetected — re-reading the whole NAS for that is not worth it (170 videos is
// 340 MB of network reads). A non-empty fingerprint argument is still compared.
func CompareFile(existing *Video, size int64, mtimeMs int64, fingerprint string, useFingerprint bool) ChangeVerdict {
	if existing.Size == nil || *existing.Size != size ||
		existing.MtimeMs == nil || *existing.MtimeMs != mtimeMs {
		return VerdictChanged
	}
	if useFingerprint && fingerprint != "" && existing.Fingerprint != fingerprint {
		return VerdictChanged
	}
	return VerdictUnchanged
}

// CompareSubtitleFile compares an external subtitle file on disk with the
// candidate record: size + mtime. A NULL column in the record (legacy data that
// never recorded it) counts as "unknown" and returns changed — the caller sets
// source_changed and backfills size/mtime, so one rescan self-heals it. Not
// applicable to embedded candidates, which have no file of their own (size/mtime
// stay NULL and follow the containing video's verdict).
func CompareSubtitleFile(existing *SubtitleCandidate, size int64, mtimeMs int64) ChangeVerdict {
	if existing.Size == nil || existing.MtimeMs == nil ||
		*existing.Size != size || *existing.MtimeMs != mtimeMs {
		return VerdictChanged
	}
	return VerdictUnchanged
}

// Candidate describes one subtitle file awaiting pairing.
type Candidate struct {
	Filename string
	Lang     string // language hint extracted from the file name; may be empty
}

// PairingInput is the input of one pairing computation.
type PairingInput struct {
	VideoFilename string
	Candidates    []Candidate
	TargetLang    string // the user's target language (e.g. en)
}

// PairingScore is one candidate's score and the reason for it.
type PairingScore struct {
	Index  int
	Score  int
	Reason string // name/prefix/episode/subdir/language
}

var episodeRe = regexp.MustCompile(`(?i)[sS](\d{1,2})[eE](\d{1,3})`)

// ExtractEpisode pulls the episode number out of a file name, as "S1E2" (no
// zero padding); empty when there is none.
func ExtractEpisode(name string) string {
	m := episodeRe.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	return "S" + stripLeadingZeros(m[1]) + "E" + stripLeadingZeros(m[2])
}

func stripLeadingZeros(s string) string {
	n, _ := strconv.Atoi(s)
	return strconv.FormatInt(int64(n), 10)
}

// stripLangSuffix removes a trailing language-tag segment (.en / .eng / .zh)
// from a base name.
func stripLangSuffix(base string) string {
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		if isLangHint(base[i+1:]) {
			return base[:i]
		}
	}
	if i := strings.LastIndexByte(base, '-'); i > 0 {
		if isLangHint(base[i+1:]) {
			return base[:i]
		}
	}
	return base
}

func isLangHint(s string) bool {
	switch strings.ToLower(s) {
	case "en", "eng", "english", "zh", "chs", "cht", "zho", "chi", "chinese", "ja", "jpn", "japanese", "ko", "kor", "korean":
		return true
	}
	return false
}

func baseName(name string) string {
	base := filepath.Base(name)
	if i := strings.LastIndex(base, "."); i > 0 {
		return base[:i]
	}
	return base
}

// iso6392to1 maps ISO 639-2 three-letter codes to 639-1 two-letter codes.
// It must match the subtitle_candidates CASE expression in migration v3
// (schema.go) item for item: if the migration SQL and the runtime normalizer
// disagree on the same legacy row, one language ends up split across two
// subtitle sets. Only the codes that migration lists are here — this is not the
// full 639-2 table.
var iso6392to1 = map[string]string{
	"eng": "en",
	"zho": "zh", "chi": "zh",
	"jpn": "ja",
	"kor": "ko",
	"fra": "fr", "fre": "fr",
	"deu": "de", "ger": "de",
	"spa": "es",
	"rus": "ru",
	"ita": "it",
	"por": "pt",
	"nld": "nl", "dut": "nl",
}

// NormalizeLang returns the lowercased BCP-47 primary tag, mapping ISO 639-2
// three-letter codes to 639-1; blank input returns "". It agrees with the CASE
// expression in migration v3 (see iso6392to1):
//   - trims and lowercases: "zh-Hans" → "zh", "EN_us" → "en";
//   - a primary tag in the map becomes its two-letter code: "eng" → "en",
//     "zho" → "zh";
//   - anything else is returned as the primary tag ("pt-BR" → "pt", "klingon"
//     → "klingon").
func NormalizeLang(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	// The primary tag is everything before the first '-'; a leading '-' leaves
	// it empty (matching SQL's substr(…, 1, instr-1)).
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s = s[:i]
	}
	if two, ok := iso6392to1[s]; ok {
		return two
	}
	return s
}

// NormalizeLangOrUndetermined is NormalizeLang, but blank input returns "und"
// (BCP-47 "undetermined"). The subtitle set's lang column is NOT NULL: sets
// whose source language could not be recognized still have to fit the
// (video_id, lang) unique key.
func NormalizeLangOrUndetermined(raw string) string {
	if s := NormalizeLang(raw); s != "" {
		return s
	}
	return "und"
}

// LangPriority returns a language priority score: the target language highest,
// Chinese next.
func LangPriority(lang, targetLang string) int {
	if lang == "" {
		return 0
	}
	if lang == targetLang {
		return 40
	}
	if strings.HasPrefix(lang, "zh") {
		return 20
	}
	return 10
}

// ScoreCandidates scores every candidate. All candidates are stored; the score
// only decides which one becomes the set when several share a language.
func ScoreCandidates(in PairingInput) []PairingScore {
	videoBase := baseName(in.VideoFilename)
	videoEp := ExtractEpisode(in.VideoFilename)
	scores := make([]PairingScore, len(in.Candidates))
	for i, c := range in.Candidates {
		subBase := baseName(c.Filename)
		// Compare base names only after stripping the language segment (.en / -en).
		stripped := stripLangSuffix(subBase)
		kind := 0 // 0: subdir candidate, 1: episode, 2: prefix, 3: same name
		if stripped == videoBase {
			kind = 3
		} else if videoBase != "" && (strings.HasPrefix(stripped, videoBase) || strings.HasPrefix(videoBase, stripped)) {
			kind = 2
		} else if videoEp != "" && (strings.Contains(strings.ToUpper(subBase), strings.ToUpper(videoEp)) || strings.Contains(strings.ToUpper(stripped), strings.ToUpper(videoEp))) {
			kind = 1
		}
		scores[i] = PairingScore{
			Index:  i,
			Score:  kind*100 + LangPriority(c.Lang, in.TargetLang),
			Reason: []string{"subdir", "episode", "prefix", "name"}[kind],
		}
	}
	return scores
}

// Playback tier decision (pure function). It runs when playback is requested and
// depends on the capabilities the client declares; there is no server-side
// "browser whitelist" — the same mkv is original for a desktop client that
// declares nothing, remux for Safari declaring hevc, and transcode for Chromium
// not declaring hevc.

// PlaybackTier is the tier needed for a given client to play a given video.
type PlaybackTier string

const (
	// TierOriginal serves the file as-is: container and every codec are within
	// the client's capabilities.
	TierOriginal PlaybackTier = "original"
	// TierRemux copies the streams unchanged and only changes the container
	// (HLS/fMP4 window): every codec is fine, only the container is not.
	TierRemux PlaybackTier = "remux"
	// TierTranscode re-encodes at least one stream (HLS/fMP4 window): the video
	// stream when its codec is out of range, otherwise only the audio stream.
	TierTranscode PlaybackTier = "transcode"
)

// Capabilities is what the client declares it can decode: three sets of names
// (containers / video codecs / audio codecs), in the server's ffprobe-normalized
// form (mp4/mkv/webm/mov, h264/hevc/vp8/vp9/av1, aac/mp3/opus/vorbis…).
//
// All three sets empty means "nothing declared": no decision is made and the
// answer is always original (desktop players like mpv that decode anything go
// here).
type Capabilities struct {
	Containers  map[string]bool
	VideoCodecs map[string]bool
	AudioCodecs map[string]bool
}

// Declared reports whether the client declared any capability.
func (c Capabilities) Declared() bool {
	return len(c.Containers)+len(c.VideoCodecs)+len(c.AudioCodecs) > 0
}

// Satisfied reports whether the client can decode a given (container, video
// codec, audio codec) combination directly.
//
// Matching is by exact name with no alias normalization: a name the server does
// not know (or a misspelled one from the client) simply fails to match and
// lands on the more conservative tier. An empty set means "no restriction on
// that dimension" — a client declaring only video codecs leaves container and
// audio out of the decision, so a video whose audio could not be probed (empty
// AudioCodec) is not misjudged either.
func (c Capabilities) Satisfied(container, videoCodec, audioCodec string) bool {
	if len(c.Containers) > 0 && !c.Containers[container] {
		return false
	}
	if len(c.VideoCodecs) > 0 && !c.VideoCodecs[videoCodec] {
		return false
	}
	if audioCodec != "" && len(c.AudioCodecs) > 0 && !c.AudioCodecs[audioCodec] {
		return false
	}
	return true
}

// PlaybackPlan is the outcome of one playback decision: the tier, and within
// the transcode tier whether each stream can be copied unchanged.
type PlaybackPlan struct {
	Tier PlaybackTier
	// CopyVideo / CopyAudio only mean something for TierTranscode: when the
	// video decodes only the container changes (CopyVideo=true, which implies
	// the audio is what gets re-encoded); the audio is copied when it decodes
	// or there is no audio track (CopyAudio=true). remux always copies both;
	// original involves neither.
	CopyVideo bool
	CopyAudio bool
}

// ChoosePlaybackPlan picks the playback tier for the client's capabilities.
// Pure function.
//
//   - nothing declared → original;
//   - container and every codec satisfied → original;
//   - codecs satisfied, only the container not → remux;
//   - otherwise → transcode (re-encode the video when it is not satisfied;
//     when the video is satisfied but the audio is not, re-encode only audio).
//
// A video whose probe failed (container and codecs all empty) goes through the
// same rules: the empty string matches no declared set, so a client that
// declared containers lands on remux at least; with no video codecs declared
// the video dimension is unrestricted and ffmpeg gets a stream copy — if it
// truly cannot decode, the session fails to start, rather than being rejected
// here up front.
func ChoosePlaybackPlan(container, videoCodec, audioCodec string, caps Capabilities) PlaybackPlan {
	if !caps.Declared() || caps.Satisfied(container, videoCodec, audioCodec) {
		return PlaybackPlan{Tier: TierOriginal}
	}
	videoOK := len(caps.VideoCodecs) == 0 || caps.VideoCodecs[videoCodec]
	audioOK := audioCodec == "" || len(caps.AudioCodecs) == 0 || caps.AudioCodecs[audioCodec]
	if videoOK && audioOK {
		return PlaybackPlan{Tier: TierRemux, CopyVideo: true, CopyAudio: true}
	}
	return PlaybackPlan{Tier: TierTranscode, CopyVideo: videoOK, CopyAudio: audioOK}
}

// MediaProbe is the result of an ffprobe scan.
type MediaProbe struct {
	Container       string
	DurationMs      *int64
	VideoCodec      string
	AudioCodec      string
	SubtitleStreams []ProbeSubtitleStream
	StreamsTotal    int
	ProbeError      string
}

// ProbeSubtitleStream is an embedded subtitle stream reported by ffprobe.
type ProbeSubtitleStream struct {
	Index int
	Codec string
	Lang  string
	Title string
}

// Prober is the media probing port; the implementation lives in infrastructure.
type Prober interface {
	Probe(ctx domain.Context, path string) (*MediaProbe, error)
}

// StreamRequest is the complete input for opening an HLS window session.
type StreamRequest struct {
	VideoID int64
	Src     string // source file path
	Dir     string // session directory (already exists): ffmpeg writes index.m3u8 / init.mp4 / seg_NNN.m4s into it
	Plan    PlaybackPlan
	// StartMs is the window origin (original timeline, milliseconds): ffmpeg
	// seeks the input to it; the remux tier actually lands on the nearest
	// keyframe before it (see StreamSession.OriginMs).
	StartMs int64
	// ReadAheadSec caps how far ahead ffmpeg may read (seconds): once it has
	// produced more than that, it reads the source at real-time speed only;
	// <= 0 means no throttle. Only re-encoding sessions need it (remux is
	// faster than real time and has no CPU to save).
	ReadAheadSec int
}

// StreamSession is one running HLS window session (one ffmpeg process plus one
// directory).
type StreamSession interface {
	// OriginMs is the window origin (original timeline, milliseconds): for the
	// remux tier, the nearest keyframe before the requested time; for the other
	// tiers, exactly the requested value. The client uses it to map window time
	// back to original time.
	OriginMs() int64
	// Done closes when ffmpeg exits (source exhausted or error); Err gives the
	// reason for an abnormal exit.
	Done() <-chan struct{}
	Err() error
	// Stop ends the process and blocks until it has exited. Safe to call repeatedly.
	Stop()
}

// Streamer opens an ffmpeg HLS window session per request (implementation in
// infrastructure).
type Streamer interface {
	Start(ctx domain.Context, req StreamRequest) (StreamSession, error)
}

// VideoRepository is the repository port for videos.
type VideoRepository interface {
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*Video, error)
	FindByPath(ctx domain.Context, owner domain.OwnerID, path MediaPath) (*Video, error)
	FindByFingerprint(ctx domain.Context, owner domain.OwnerID, fp string) (*Video, error)
	List(ctx domain.Context, owner domain.OwnerID, q VideoQuery, cur Cursor) ([]Video, Cursor, error)
	Save(ctx domain.Context, v *Video) error
	DeleteByDirectory(ctx domain.Context, owner domain.OwnerID, directoryID int64) (int64, error)
	DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) (int64, error)
}

// VideoQuery filters the video list.
type VideoQuery struct {
	DirectoryID *int64
	Path        MediaPath
	Source      VideoSource
}

// Cursor is the list pagination cursor (opaque to the content layer; the
// storage layer uses an integer).
type Cursor struct{ Value int64 }

// MediaDirectoryRepository is the repository port for directories.
type MediaDirectoryRepository interface {
	List(ctx domain.Context, owner domain.OwnerID) ([]MediaDirectory, error)
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*MediaDirectory, error)
	FindByPath(ctx domain.Context, owner domain.OwnerID, path MediaPath) (*MediaDirectory, error)
	Create(ctx domain.Context, d *MediaDirectory) error
	Update(ctx domain.Context, d *MediaDirectory) error
	Delete(ctx domain.Context, owner domain.OwnerID, id int64) error
}

// SubtitleCandidateRepository is the repository port for subtitle candidates.
// Candidates are synchronized by the scan (new ones inserted, vanished ones
// deleted); they are read-only records and have no column-update methods.
type SubtitleCandidateRepository interface {
	ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]SubtitleCandidate, error)
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*SubtitleCandidate, error)
	Save(ctx domain.Context, c *SubtitleCandidate) error
	Delete(ctx domain.Context, owner domain.OwnerID, id int64) error
	DeleteByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) error
}

// SubtitleSetRepository is the repository port for subtitle sets.
type SubtitleSetRepository interface {
	ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]SubtitleSet, error)
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*SubtitleSet, error)
	// FindByVideoLang fetches the set by its (video_id, lang) unique key (one
	// set per video per language); ErrNotFound when absent. Use cases use it
	// to decide "this track is already in the library" — a lookup by unique
	// key rather than a ListByVideo plus an in-memory search.
	FindByVideoLang(ctx domain.Context, owner domain.OwnerID, videoID int64, lang string) (*SubtitleSet, error)
	Save(ctx domain.Context, s *SubtitleSet) error
	Delete(ctx domain.Context, owner domain.OwnerID, id int64) error
	DeleteByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) error
	// ListPendingImport lists the sets whose import_state='pending', for the
	// reindex job to import in batches.
	ListPendingImport(ctx domain.Context, owner domain.OwnerID) ([]SubtitleSet, error)
}
