// SPDX-License-Identifier: AGPL-3.0-only

// Package settings defines the cross-client settings (UserSetting) and the key
// whitelist.
package settings

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// SettingsRepository is the repository port for cross-client settings.
type SettingsRepository interface {
	// LoadMap loads every setting (falling back to defaults) as a flat
	// key → value map.
	LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error)
	// Put writes one key; now is the write time (RFC3339).
	Put(ctx domain.Context, owner domain.OwnerID, key Key, value string, now string) error
}

// Key is a cross-client settings key.
type Key string

// The whitelist (including the read-only key lemmaProcessor).
const (
	KeyTargetLanguage Key = "targetLanguage"
	KeyScanAutoNext   Key = "scan.autoNext"
	KeyScanQuickFP    Key = "scan.quickFingerprint"
	KeyScanEmbedded   Key = "scan.indexEmbedded"
	KeyScanRescan     Key = "scan.rescanInterval"
	// KeyScanImportLanguages decides which languages' candidates are imported
	// automatically on scan: target / all / a comma-separated list of language tags.
	KeyScanImportLanguages Key = "scan.importLanguages"
	KeySearchMode          Key = "search.defaultMode"
	// KeyTTSURL is the base URL of the user's own Kokoro TTS service (without
	// /v1/audio/speech); empty = not configured. The server ships no TTS of its
	// own: Kokoro's torch dependency would grow the image by over 1 GB, so users
	// deploy it as needed. The voice is not a setting: when a speech request
	// carries no voice, the forwarded request carries none either and the
	// upstream service's default voice decides.
	KeyTTSURL Key = "tts.url"
	// KeyTTSCacheMaxMB is the audio cache cap (MB); 0 = no cache. Past the cap
	// the least recently used files are evicted.
	KeyTTSCacheMaxMB Key = "tts.cacheMaxMB"
	// KeyLanguageURL is the base URL of an external language service (same
	// /parse contract as the built-in spaCy subprocess); empty = not configured,
	// which is the normal state, not an error: grammar parsing then goes through
	// the built-in subprocess. Only the grammar parse path honours it — the
	// lemma processor stays on the subprocess, because its identity is recorded
	// per index and a per-user service would break that handshake.
	KeyLanguageURL Key = "language.url"
	// KeyLemmaProcessor identifies the language processor build that produced
	// the lemma index. It is read-only: only the rebuild-lemma job writes it,
	// and the handshake compares it against the running processor's Identity to
	// decide whether the index is stale.
	KeyLemmaProcessor Key = "lemmaProcessor"
)

// MaxTTSCacheMB is the cap on tts.cacheMaxMB (10 GB): the cache exists to speed
// things up, and past this size the user should add disk rather than cache.
const MaxTTSCacheMB = 10240

// UserSetting is one cross-client setting.
type UserSetting struct {
	OwnerID   domain.OwnerID
	Key       Key
	Value     string
	UpdatedAt string
}

// Defaults holds every key's default value.
var Defaults = map[Key]string{
	KeyTargetLanguage:      "en",
	KeyScanAutoNext:        "true",
	KeyScanQuickFP:         "false",
	KeyScanEmbedded:        "false",
	KeyScanRescan:          "off",
	KeyScanImportLanguages: "target",
	KeySearchMode:          "lemma",
	KeyTTSURL:              "",
	KeyTTSCacheMaxMB:       "1024",
	KeyLanguageURL:         "",
}

// deployTTSURL and deployLanguageURL are the operator-provided fallbacks for
// the two upstream service URLs, injected once by cmd from
// SUBREWIND_TTS_URL / SUBREWIND_LANGUAGE_URL (see SetDeployDefaults). They are
// kept apart from Defaults: Defaults is the factory state every key must have,
// while these are per-deployment and usually empty.
var (
	deployTTSURL      string
	deployLanguageURL string
)

// SetDeployDefaults injects the deployment's fallback URLs for tts.url and
// language.url (wiring time, before any request). It is the container
// stack's way of pointing the server at its sibling services without a visit
// to the settings page: the values apply only where the user has set nothing,
// because LoadMap overlays the stored rows on top of the defaults — and a
// user who clears the field in the web client stores "", which wins over the
// deployment value and turns the service off. An empty argument leaves the
// factory default (not configured) in place for that key.
func SetDeployDefaults(ttsURL, languageURL string) {
	deployTTSURL = ttsURL
	deployLanguageURL = languageURL
}

// DefaultsFor returns the value LoadMap falls back to for k when the user has
// no row for it: the deployment's URL for the two service keys when one was
// injected, otherwise the factory default. Keys other than the two service
// URLs always get the factory default.
func DefaultsFor(k Key) string {
	switch k {
	case KeyTTSURL:
		if deployTTSURL != "" {
			return deployTTSURL
		}
	case KeyLanguageURL:
		if deployLanguageURL != "" {
			return deployLanguageURL
		}
	}
	return Defaults[k]
}

// Writable reports whether a key may be written through PATCH. lemmaProcessor
// is not: it is written by the rebuild-lemma job, and a hand-edited value would
// make the handshake compare against a processor that never built the index.
func Writable(k Key) bool {
	switch k {
	case KeyTargetLanguage, KeyScanAutoNext, KeyScanQuickFP, KeyScanEmbedded, KeyScanRescan,
		KeyScanImportLanguages, KeySearchMode, KeyTTSURL, KeyTTSCacheMaxMB, KeyLanguageURL:
		return true
	}
	return false
}

// Validate reports whether v is a legal value for k. A key outside the
// whitelist never validates.
func Validate(k Key, v string) bool {
	switch k {
	case KeyTargetLanguage:
		return v == "en"
	case KeyScanAutoNext, KeyScanQuickFP, KeyScanEmbedded:
		return v == "true" || v == "false"
	case KeyScanRescan:
		return validRescanInterval(v)
	case KeyScanImportLanguages:
		return validImportLanguages(v)
	case KeySearchMode:
		return v == "exact" || v == "lemma"
	case KeyTTSURL, KeyLanguageURL:
		return ValidServiceURL(v)
	case KeyTTSCacheMaxMB:
		return validTTSCacheMaxMB(v)
	}
	return false
}

// validRescanInterval validates scan.rescanInterval: one of the named
// intervals, or custom:<seconds> where the seconds are a positive integer (the
// scheduler parses exactly that value into its trigger interval).
func validRescanInterval(v string) bool {
	switch v {
	case "off", "hourly", "daily", "weekly":
		return true
	}
	rest, ok := strings.CutPrefix(v, "custom:")
	if !ok {
		return false
	}
	secs, err := strconv.Atoi(rest)
	return err == nil && secs > 0
}

// ValidServiceURL reports whether v is a legal upstream service URL
// (tts.url, language.url, and the SUBREWIND_*_URL variables that pre-set them):
// empty (not configured — the normal state, the server then uses what it has
// built in or answers "not configured"), or an http(s) URL with a non-empty
// host.
//
// The server uses this value to build the upstream address it sends requests
// to, so only http / https are allowed: schemes like file:// or gopher:// are
// never requested through http.Client, but allowing them would blur what a
// "legal URL" means elsewhere. The trailing slash is removed at normalization
// time (NormalizeTTSURL / NormalizeLanguageURL); validation only decides
// legality.
func ValidServiceURL(v string) bool {
	if v == "" {
		return true
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// NormalizeTTSURL strips the trailing slash so the upstream path is always
// spelled <url>/v1/audio/speech.
func NormalizeTTSURL(v string) string {
	return trimServiceURL(v)
}

// NormalizeLanguageURL strips the trailing slash so the upstream path is always
// spelled <url>/parse. The empty string stays empty: that is the "fall back to
// the built-in subprocess" marker and must not be turned into anything else.
func NormalizeLanguageURL(v string) string {
	return trimServiceURL(v)
}

// trimServiceURL is the shared body of the two URL normalizers: strip the
// surrounding whitespace, then every trailing slash.
func trimServiceURL(v string) string {
	return strings.TrimRight(strings.TrimSpace(v), "/")
}

// ValidTTSVoice validates a voice name: 1–64 characters, only letters, digits,
// underscore and hyphen. The voice goes verbatim into the JSON body sent
// upstream and into the cache key (the sha256 input), so whitespace and control
// characters are out. It is only used for the voice field of a speech request
// body (the default voice is no longer a setting; the upstream decides).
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

// validTTSCacheMaxMB validates the cache cap: an integer 0–10240 (0 = no cache).
func validTTSCacheMaxMB(v string) bool {
	n, err := strconv.Atoi(v)
	return err == nil && n >= 0 && n <= MaxTTSCacheMB
}

// validImportLanguages validates scan.importLanguages: target / all / a
// comma-separated list of language tags.
//
// The directives are matched exactly (case-sensitive, like every other enum
// key): "TARGET" is not a directive and falls through to the list branch — as
// a "language tag" it is non-empty and passes, but at runtime nobody matches a
// candidate against the language "target", so the result is a silent
// import-nothing. A list item that normalizes to a directive's name is
// therefore rejected too, keeping that ambiguity out of the database.
// Every item must be non-empty after NormalizeLang (blank items and ones with
// no primary tag like "-x" are rejected); otherwise an empty lang would match
// the "language unrecognized" candidates and pull them into the import scope.
func validImportLanguages(v string) bool {
	if v == "target" || v == "all" {
		return true
	}
	if strings.TrimSpace(v) == "" {
		return false
	}
	for _, item := range strings.Split(v, ",") {
		lang := library.NormalizeLang(item)
		if lang == "" || lang == "target" || lang == "all" {
			return false
		}
	}
	return true
}
