// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/settings"
	domaintts "github.com/subrewind/subrewind/internal/domain/tts"
	"github.com/subrewind/subrewind/internal/logutil"
)

// TTSService is the speech synthesis use case: read TTS settings → check the
// cache → on a miss proxy to the upstream OpenAI-compatible service → fill the
// cache.
//
// Every client's speak request passes through here first (the server is the
// only entry point): browsers never talk to the user's TTS service directly —
// that kills CORS, lets the browser extension and desktop client reuse the same
// entry point later, and keeps the cache in exactly one place on the server.
type TTSService struct {
	settings ttsSettings
	client   *http.Client
	cache    domaintts.Cache
	logger   *slog.Logger
}

// ttsSettings is the settings-reading capability the use case needs
// (production implementation: *SettingsService).
type ttsSettings interface {
	LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error)
}

// NewTTSService builds the service. A nil cache means no caching (every request
// hits upstream); used by tests.
func NewTTSService(settings ttsSettings, cache domaintts.Cache, logger *slog.Logger) *TTSService {
	return &TTSService{
		settings: settings,
		client:   &http.Client{Timeout: domaintts.UpstreamTimeout},
		cache:    cache,
		logger:   logger,
	}
}

// NewTTSServiceForTest is NewTTSService with an injectable http.Client (a
// shorter timeout to test the 504 path). Interfaces-layer tests only; production
// wiring goes through NewTTSService.
func NewTTSServiceForTest(settings ttsSettings, cache domaintts.Cache, client *http.Client) *TTSService {
	return &TTSService{settings: settings, client: client, cache: cache}
}

// SpeakInput is one speech request. A nil Speed means the default rate; an
// explicit value must fall within [0.5, 2]. Pointers instead of a 0 sentinel:
// 0 is an illegal value (contract minimum 0.5) and must not pass as "not
// provided". Voice is the same: nil = no voice, and the forwarded request body
// omits the voice field so the upstream service's default voice decides; a
// non-nil value must pass settings.ValidTTSVoice (the empty string is invalid).
type SpeakInput struct {
	Text  string
	Speed *float64
	Voice *string
}

// SpeakResult is one synthesis: the audio bytes and whether they came from the
// cache.
type SpeakResult struct {
	Audio  []byte
	Cached bool
}

// upstreamReq is the body of an OpenAI-compatible /v1/audio/speech request.
// Voice uses omitempty: with no voice specified the field is absent so the
// upstream service's default voice applies (Kokoro defaults to af_heart). The
// Raw field is for interfaces-layer tests only (asserting the absence of the
// voice field); json:"-" keeps it out of serialization.
type upstreamReq struct {
	Input          string         `json:"input"`
	Voice          string         `json:"voice,omitempty"`
	Speed          float64        `json:"speed"`
	ResponseFormat string         `json:"response_format"`
	Raw            map[string]any `json:"-"`
}

// ttsConfig holds the parameters read from settings for one synthesis.
type ttsConfig struct {
	URL        string
	CacheMaxMB int64
}

// cacheKey is the audio cache key: any difference in voice, speed, or text is a
// different audio. | separates the two fixed-length leading fields and the text
// goes last — a | inside the text cannot create ambiguity because the first two
// segments are located by the delimiters. An empty voice means the upstream
// default, a distinct key from explicitly naming the same voice (af_heart).
func cacheKey(voice string, text string, speed float64) string {
	h := sha256.Sum256([]byte(voice + "|" + strconv.FormatFloat(speed, 'f', -1, 64) + "|" + text))
	return hex.EncodeToString(h[:])
}

// Speak synthesizes one utterance. Error mapping:
//   - ErrInvalid: empty text after trimming, text over 500 characters, out-of-range
//     speed, or an invalid voice
//   - domaintts.ErrNotConfigured: tts.url is empty
//   - *domaintts.UpstreamError: upstream non-2xx, or 2xx with a non-WAV body
//   - upstream timeout / connection failure: returned as-is (the interfaces layer
//     maps it to 504)
//
// Every synthesis emits one Info record of the exchange with the user's TTS
// service: the upstream URL (base URL + /v1/audio/speech, nothing from the
// request), the status (0 when nothing answered), the elapsed time and the audio
// size — or the error with its class. A cache hit emits a record too, marked
// cached=true with no URL: the point of the line is to answer "did this speak
// go upstream and how long did it take", and a hit is the answer "no". The text
// is not logged: it is spoken content and can be long, and the cache key already
// identifies it.
func (s *TTSService) Speak(ctx domain.Context, owner domain.OwnerID, in SpeakInput) (*SpeakResult, error) {
	text := strings.TrimSpace(in.Text)
	if n := len([]rune(text)); n == 0 || n > domaintts.MaxTextChars {
		return nil, domain.ErrInvalid
	}
	speed := domaintts.DefaultSpeed
	if in.Speed != nil {
		speed = *in.Speed
		if speed < domaintts.MinSpeed || speed > domaintts.MaxSpeed {
			return nil, domain.ErrInvalid
		}
	}
	if in.Voice != nil && !settings.ValidTTSVoice(*in.Voice) {
		return nil, domain.ErrInvalid
	}

	cfg, err := s.loadConfig(ctx, owner)
	if err != nil {
		return nil, err
	}
	if cfg.URL == "" {
		return nil, domaintts.ErrNotConfigured
	}
	// The voice has one source: taken from the request when present (a temporary
	// switch on the client), otherwise the empty string — the forwarded body
	// omits the voice field and the upstream service's default voice decides;
	// the cache key uses the same value.
	voice := ""
	if in.Voice != nil {
		voice = *in.Voice
	}
	// The cache limit follows the settings, re-synced on every synthesis (the
	// read is negligible), so a change made from another client takes effect
	// immediately.
	if lim, ok := s.cache.(domaintts.CacheLimits); ok {
		lim.SetLimitMB(cfg.CacheMaxMB)
	}

	key := cacheKey(voice, text, speed)
	if s.cache != nil {
		if f, err := s.cache.Get(ctx, key); err == nil {
			audio, rerr := io.ReadAll(io.LimitReader(f, domaintts.MaxAudioBytes+1))
			_ = f.Close()
			if rerr == nil && len(audio) <= domaintts.MaxAudioBytes && looksLikeWAV(audio) {
				s.infoContext(ctx, "tts cache hit", "cached", true, "bytes", len(audio))
				return &SpeakResult{Audio: audio, Cached: true}, nil
			}
			// Corrupt cache entry (truncated / not WAV): treat as a miss and let
			// the synthesis below overwrite it.
			s.warn("tts cache entry corrupt; re-synthesizing", "key", key, "readErr", rerr, "bytes", len(audio))
		} else if !errors.Is(err, fs.ErrNotExist) {
			s.warn("tts cache read failed", "key", key, "err", err)
		}
	}

	audio, err := s.synthesize(ctx, cfg, voice, text, speed)
	if err != nil {
		return nil, err
	}
	if s.cache != nil {
		_ = s.cache.Put(ctx, key, audio)
	}
	return &SpeakResult{Audio: audio, Cached: false}, nil
}

// loadConfig reads the two TTS settings keys and normalizes them. LoadMap
// already returns settings.Defaults for unset keys, so no fallback is needed
// here.
func (s *TTSService) loadConfig(ctx domain.Context, owner domain.OwnerID) (ttsConfig, error) {
	m, err := s.settings.LoadMap(ctx, owner)
	if err != nil {
		return ttsConfig{}, err
	}
	cacheMax, _ := strconv.ParseInt(m[string(settings.KeyTTSCacheMaxMB)], 10, 64)
	return ttsConfig{
		URL:        settings.NormalizeTTSURL(m[string(settings.KeyTTSURL)]),
		CacheMaxMB: cacheMax,
	}, nil
}

// synthesize calls upstream and records the exchange at Info: the URL (base
// URL + /v1/audio/speech), the status as answered (0 when nothing answered),
// the elapsed time around the HTTP call, and the audio size or the error with
// its class. Non-2xx becomes *UpstreamError (carrying the upstream status and a
// body snippet); a 2xx with a non-WAV or oversized body is an upstream error
// too — returning those as success would make browsers play noise or an error
// page. A failure is Info, not Warn: writeError already warns with the 502/504
// status, and this line is the exchange itself.
func (s *TTSService) synthesize(ctx domain.Context, cfg ttsConfig, voice string, text string, speed float64) ([]byte, error) {
	body, err := json.Marshal(upstreamReq{Input: text, Voice: voice, Speed: speed, ResponseFormat: "wav"})
	if err != nil {
		return nil, err
	}
	url := cfg.URL + "/v1/audio/speech"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		err = &domaintts.UpstreamUnreachableError{Err: err}
		s.logExchange(ctx, url, 0, time.Since(start), 0, err)
		return nil, err
	}
	// The elapsed time is read at the moment the record is written, not when
	// the response head arrived: synthesis is "the whole body has arrived", and
	// a service that sends headers at once and the audio for seconds after took
	// seconds.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err = &domaintts.UpstreamError{StatusCode: resp.StatusCode, Detail: strings.TrimSpace(string(snippet))}
		s.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, err)
		return nil, err
	}
	audio, err := io.ReadAll(io.LimitReader(resp.Body, domaintts.MaxAudioBytes+1))
	if err != nil {
		err = &domaintts.UpstreamUnreachableError{Err: err}
		s.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, err)
		return nil, err
	}
	if len(audio) > domaintts.MaxAudioBytes {
		err = &domaintts.UpstreamError{StatusCode: resp.StatusCode, Detail: "audio exceeds size limit"}
		s.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(audio), err)
		return nil, err
	}
	if !looksLikeWAV(audio) {
		err = &domaintts.UpstreamError{StatusCode: resp.StatusCode, Detail: "upstream did not return WAV audio"}
		s.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(audio), err)
		return nil, err
	}
	s.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(audio), nil)
	return audio, nil
}

// logExchange records one request to the TTS service. The error class is what
// tells a slow service (timeout, 504) from a wrong URL (unreachable, 502) from
// a service that answered with an error (upstream status, 502) — three outcomes
// with different fixes that share a status code in the access log.
func (s *TTSService) logExchange(ctx domain.Context, url string, status int, elapsed time.Duration, size int, err error) {
	if s.logger == nil {
		return
	}
	attrs := []any{
		"url", logutil.RedactURL(url),
		"cached", false,
		"status", status,
		"elapsedMs", logutil.Millis(elapsed),
		"bytes", size,
	}
	if err != nil {
		attrs = append(attrs, "outcome", classifyTTSUpstreamError(err), "err", err)
		s.logger.InfoContext(ctx, "tts upstream exchange failed", attrs...)
		return
	}
	s.logger.InfoContext(ctx, "tts upstream exchange", attrs...)
}

// classifyTTSUpstreamError names the failure class of a synthesis error for the
// log, with the same timeout test the interface layer applies in
// isTTSUpstreamTimeout so the two never disagree on timeout vs unreachable.
// The spellings match the language service client's, underscore included: a
// value with a space in it would be quoted in a text log and miss a plain grep.
func classifyTTSUpstreamError(err error) string {
	var ue *domaintts.UpstreamError
	if errors.As(err, &ue) {
		return "upstream_status"
	}
	var uu *domaintts.UpstreamUnreachableError
	if errors.As(err, &uu) {
		var ne net.Error
		if (errors.As(uu.Err, &ne) && ne.Timeout()) || errors.Is(uu.Err, context.DeadlineExceeded) {
			return "timeout"
		}
		return "unreachable"
	}
	return "error"
}

// looksLikeWAV checks the RIFF/WAVE header; both cached entries and upstream
// responses pass through it, so a JSON error body is never stored as audio.
func looksLikeWAV(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

func (s *TTSService) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

func (s *TTSService) infoContext(ctx domain.Context, msg string, args ...any) {
	if s.logger != nil {
		s.logger.InfoContext(ctx, msg, args...)
	}
}
