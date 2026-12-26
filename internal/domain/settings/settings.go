// SPDX-License-Identifier: AGPL-3.0-only

// Package settings defines cross-device settings (UserSetting) and the key
// whitelist.
package settings

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
)

// SettingsRepository is the persistence port for cross-device settings.
type SettingsRepository interface {
	// LoadMap returns every setting for the owner (with Defaults as the
	// fallback) as a flat key→value map.
	LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error)
	// Put writes one key; now is the write time (RFC3339).
	Put(ctx domain.Context, owner domain.OwnerID, key Key, value string, now string) error
}

// Key is a cross-device settings key.
type Key string

// The key whitelist.
const (
	KeyTargetLanguage Key = "targetLanguage"
	// KeyTTSURL is the base URL of the user's own Kokoro TTS service (without
	// /v1/audio/speech); empty means not configured. The server ships no TTS:
	// Kokoro's torch dependency would bloat the image by 1 GB or more, so users
	// deploy it themselves as needed. The voice is not stored as a setting: a
	// speak request without a voice forwards without one, letting the upstream
	// service's default decide.
	KeyTTSURL Key = "tts.url"
	// KeyTTSCacheMaxMB is the audio cache capacity cap in MB; 0 disables the
	// cache. Beyond the cap the least recently used files are evicted.
	KeyTTSCacheMaxMB Key = "tts.cacheMaxMB"
)

// MaxTTSCacheMB is the upper bound for tts.cacheMaxMB (10 GB): the cache exists
// to speed things up, and past this size the answer is a bigger disk, not a
// bigger cache.
const MaxTTSCacheMB = 10240

// UserSetting is one cross-device setting.
type UserSetting struct {
	OwnerID   domain.OwnerID
	Key       Key
	Value     string
	UpdatedAt string
}

// Defaults holds each key's default value.
var Defaults = map[Key]string{
	KeyTargetLanguage: "en",
	KeyTTSURL:         "",
	KeyTTSCacheMaxMB:  "1024",
}

// Writable reports whether k may be written through PATCH.
func Writable(k Key) bool {
	switch k {
	case KeyTargetLanguage, KeyTTSURL, KeyTTSCacheMaxMB:
		return true
	}
	return false
}

// Validate reports whether v is a legal value for k.
func Validate(k Key, v string) bool {
	switch k {
	case KeyTargetLanguage:
		return v == "en"
	case KeyTTSURL:
		return validTTSURL(v)
	case KeyTTSCacheMaxMB:
		return validTTSCacheMaxMB(v)
	}
	return false
}

// validTTSURL validates tts.url: empty (not configured), or an http(s) URL with
// a non-empty host.
//
// The server uses this value to build an upstream request URL, so only
// http/https pass. file://, gopher:// and friends would not be fetched by
// http.Client anyway, but keeping them would make "is this a legal URL"
// ambiguous elsewhere. Trailing slashes are stripped at normalization time
// (NormalizeTTSURL); validation only decides legality.
func validTTSURL(v string) bool {
	if v == "" {
		return true
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// NormalizeTTSURL strips a trailing slash so upstream paths are always built as
// <url>/v1/audio/speech.
func NormalizeTTSURL(v string) string {
	return strings.TrimRight(strings.TrimSpace(v), "/")
}

// ValidTTSVoice validates a voice name: 1–64 characters, only letters, digits,
// underscore, and hyphen. The name goes verbatim into the JSON body sent
// upstream and into the cache key (the sha256 input), so it must not contain
// whitespace or control characters. It applies only to the voice field of a
// speak request (the default voice is not a setting; the upstream service
// decides it).
func ValidTTSVoice(v string) bool {
	if len(v) < 1 || len(v) > 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// validTTSCacheMaxMB validates the cache cap: an integer 0–10240 (0 disables
// the cache).
func validTTSCacheMaxMB(v string) bool {
	n, err := strconv.Atoi(v)
	return err == nil && n >= 0 && n <= MaxTTSCacheMB
}
