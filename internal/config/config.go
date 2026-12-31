// SPDX-License-Identifier: AGPL-3.0-only

// Package config holds the server runtime configuration, taken entirely from
// SUBREWIND_* environment variables. There is no config file; Load is the only
// entry point.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain/settings"
)

// Config is the server runtime configuration. Every field comes from an
// environment variable via Load.
type Config struct {
	Addr           string
	DataDir        string
	LogLevel       string
	LogFile        string
	CookieSecure   string // auto/true/false
	TrustedProxies []string
	// AuthEnabled is SUBREWIND_AUTH on/off, default off. When off the auth
	// middleware injects the built-in admin as the owner of every request, so the
	// server is usable the moment it starts: no account to create, no sign-in.
	// The authentication code (JWT, CSRF, renewal, reset-password) stays in
	// place but is never executed; switch it on with SUBREWIND_AUTH=on. The
	// other auth variables keep their validation regardless of this switch.
	AuthEnabled bool
	// FFmpeg / FFprobe are the executables used to probe media files, extract
	// embedded subtitle streams and run HLS window sessions
	// (SUBREWIND_FFMPEG / SUBREWIND_FFPROBE, default "ffmpeg" / "ffprobe").
	// The original playback tier needs neither: only scanning, embedded subtitle
	// extraction and the windowed tiers do.
	FFmpeg          string
	FFprobe         string
	ScanConcurrency int
	// StreamIdleTimeout ends an HLS window session after this long without any
	// request: the ffmpeg process is killed and the session directory removed
	// (SUBREWIND_STREAM_IDLE_TIMEOUT, default 30s).
	StreamIdleTimeout time.Duration
	// StreamMaxSessions caps the concurrently running HLS window sessions
	// (ffmpeg processes); further play requests are refused with 503
	// too_many_streams plus Retry-After, which is retryable
	// (SUBREWIND_STREAM_MAX_SESSIONS, default 2, 1–64).
	StreamMaxSessions int
	// StreamReadAheadSec bounds how far ahead a transcoding session may read
	// (seconds): past that point ffmpeg reads the source at real-time speed, so
	// an unattended session does not keep the CPU busy
	// (SUBREWIND_STREAM_READAHEAD, default 30, >= 1).
	StreamReadAheadSec int
	// HardwareAcceleration selects the transcoding tier's encoder
	// (none / qsv / vaapi / nvenc / videotoolbox), default none (software
	// libx264) (SUBREWIND_HWACCEL).
	HardwareAcceleration string
	// HWAccelDevice is the device node used by qsv / vaapi
	// (SUBREWIND_HWACCEL_DEVICE, default /dev/dri/renderD128).
	HWAccelDevice string
	// TokenTTL is the token lifetime; TokenRenewAfter is the renewal interval
	// (once a still-valid token is this old since issue, a new one is issued).
	// The difference is the remaining life of the token in hand when the last
	// use did not trigger a renewal: idle for up to TTL-RenewAfter and it still
	// renews on return; idle longer and a fresh login is required. Defaults of
	// 14 days / 24 hours give 13 days.
	TokenTTL        time.Duration
	TokenRenewAfter time.Duration
	// LanguageServicePython is the Python interpreter for the language service
	// (SUBREWIND_LANGUAGESERVICE_PYTHON, default "python3"). Point it at a venv
	// python with spaCy installed and grammar parsing works; if it is missing or
	// fails to start, the server still comes up and grammar endpoints answer 503.
	LanguageServicePython string
	// CORSOrigins is the whitelist of web client origins allowed to call the API
	// cross-origin (SUBREWIND_CORS_ORIGINS). Empty means CORS is off: the server
	// sends no Access-Control-* headers and only a same-origin web client works.
	// Each entry is a full origin (scheme + host + optional port, no path),
	// matched exactly; no wildcards. Only needed when the web client is deployed
	// separately from the server (different port or domain).
	CORSOrigins []string
	// BrowsableRoots confines the directory picker of the add-directory page
	// (GET /fs/roots, /fs/browse): absolute paths, comma-separated
	// (SUBREWIND_BROWSABLE_ROOTS). When set, the picker may reach only these
	// roots and what lies below them, and the well-known media locations are no
	// longer probed. When unset (the bare-metal default), the picker is not
	// confined: any absolute path the server process can read may be listed,
	// and the well-known locations (~/Movies, /Volumes/* …) serve as starting
	// points. The container image sets /media, the directory its compose files
	// bind-mount media into, because inside a container the host's home and
	// /Volumes do not exist and a bound path is the only thing worth showing.
	// Registered media directories never widen the boundary; they only get
	// flagged in listings. Load does no IO: a root that does not exist is not
	// an error here, it simply yields no starting point.
	BrowsableRoots []string
	// ExtensionPath is the browser extension package (zip) served by
	// GET /extension/download (SUBREWIND_EXTENSION_PATH; default
	// <DataDir>/extension/subrewind-extension.zip, resolved after DataDir).
	// The download is an optional capability: a missing file is not a startup
	// error, the endpoint simply answers 404.
	ExtensionPath string
	// WebDir is the directory holding the built web client (SUBREWIND_WEB_DIR;
	// empty = static hosting off, the dev default where the client runs under
	// Vite). It is a runtime directory rather than go:embed on purpose: the web
	// client is built by its own repository against this one's contract, so the
	// artifact must not have to exist for the server to compile — dev (go run)
	// never needs a web build. The container image sets it. Unlike the extension
	// package, a configured but unusable directory is a startup error (cmd
	// validates it): a typo here would leave an image that serves API only while
	// looking deployed.
	WebDir string
	// TTSURL and LanguageURL are the deployment's fallback values for the
	// tts.url / language.url user settings (SUBREWIND_TTS_URL /
	// SUBREWIND_LANGUAGE_URL; empty = no fallback, the user setting alone
	// decides). They are what lets a container stack point the server at its
	// sibling services without a visit to the settings page: the values apply
	// only while the user has set nothing, and a user who clears the field in
	// the web client stores "", which wins over them (see
	// settings.SetDeployDefaults). Validated with the same rule as the settings
	// themselves so a typo fails startup rather than pre-setting a URL the
	// settings page would refuse to save back.
	TTSURL      string
	LanguageURL string
	// BackupMaxBytes bounds the size of a backup archive accepted by
	// PUT /backup (SUBREWIND_BACKUP_MAX_BYTES, a byte count; default 2 GiB).
	// The upload is streamed to disk under the data directory, so the limit
	// protects the disk rather than memory; a value that does not parse or is
	// not positive is a startup error like every other variable.
	BackupMaxBytes int64
}

// Load reads the configuration from the environment. A variable set to the
// empty string counts as unset: it takes the default, or stays at its zero
// value for fields that default to empty (LogFile and the like).
func Load() (*Config, error) {
	c := &Config{
		Addr:                  getenv("SUBREWIND_ADDR", "127.0.0.1:28744"),
		DataDir:               getenv("SUBREWIND_DATA_DIR", "./data"),
		LogLevel:              getenv("SUBREWIND_LOG_LEVEL", "info"),
		LogFile:               os.Getenv("SUBREWIND_LOG_FILE"),
		CookieSecure:          getenv("SUBREWIND_COOKIE_SECURE", "auto"),
		FFmpeg:                getenv("SUBREWIND_FFMPEG", "ffmpeg"),
		FFprobe:               getenv("SUBREWIND_FFPROBE", "ffprobe"),
		ScanConcurrency:       4,
		StreamIdleTimeout:     30 * time.Second,
		StreamMaxSessions:     2,
		StreamReadAheadSec:    30,
		HWAccelDevice:         getenv("SUBREWIND_HWACCEL_DEVICE", "/dev/dri/renderD128"),
		TokenTTL:              336 * time.Hour, // 14 days
		TokenRenewAfter:       24 * time.Hour,
		LanguageServicePython: getenv("SUBREWIND_LANGUAGESERVICE_PYTHON", "python3"),
	}
	if v := os.Getenv("SUBREWIND_STREAM_IDLE_TIMEOUT"); v != "" {
		d, err := parseSecondsOrDuration(v)
		if err != nil || d < time.Second {
			return nil, fmt.Errorf("SUBREWIND_STREAM_IDLE_TIMEOUT: %q", v)
		}
		c.StreamIdleTimeout = d
	}
	if v := os.Getenv("SUBREWIND_STREAM_MAX_SESSIONS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 64 {
			return nil, fmt.Errorf("SUBREWIND_STREAM_MAX_SESSIONS: %q", v)
		}
		c.StreamMaxSessions = n
	}
	if v := os.Getenv("SUBREWIND_STREAM_READAHEAD"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("SUBREWIND_STREAM_READAHEAD: %q", v)
		}
		c.StreamReadAheadSec = n
	}
	// Hardware acceleration defaults to none. A misspelling is a configuration
	// error rather than a silent fallback to software encoding, which would let
	// the user believe acceleration is in effect.
	switch h := strings.ToLower(strings.TrimSpace(getenv("SUBREWIND_HWACCEL", "none"))); h {
	case "none", "qsv", "vaapi", "nvenc", "videotoolbox":
		c.HardwareAcceleration = h
	default:
		return nil, fmt.Errorf("SUBREWIND_HWACCEL: %q", h)
	}
	// Auth is off by default: a misspelling is a startup error, never a silent
	// fallback to either state — "on" misread as "off" would leave the server
	// wide open while the operator believes it is protected.
	switch v := strings.ToLower(strings.TrimSpace(getenv("SUBREWIND_AUTH", "off"))); v {
	case "off":
		c.AuthEnabled = false
	case "on":
		c.AuthEnabled = true
	default:
		return nil, fmt.Errorf("SUBREWIND_AUTH: %q (want on or off)", v)
	}
	if v := os.Getenv("SUBREWIND_SCAN_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 64 {
			return nil, fmt.Errorf("SUBREWIND_SCAN_CONCURRENCY: %q", v)
		}
		c.ScanConcurrency = n
	}
	if v := os.Getenv("SUBREWIND_TOKEN_TTL"); v != "" {
		d, err := parseDaysOrDuration(v)
		if err != nil || d < time.Minute {
			return nil, fmt.Errorf("SUBREWIND_TOKEN_TTL: %q", v)
		}
		c.TokenTTL = d
	}
	if v := os.Getenv("SUBREWIND_TOKEN_RENEW_AFTER"); v != "" {
		d, err := parseDaysOrDuration(v)
		if err != nil || d < time.Minute {
			return nil, fmt.Errorf("SUBREWIND_TOKEN_RENEW_AFTER: %q", v)
		}
		c.TokenRenewAfter = d
	}
	// A renewal interval at or above the TTL means a token can never renew before
	// it expires — the config silently disables renewal with no visible intent,
	// so treat it as a configuration error.
	if c.TokenRenewAfter >= c.TokenTTL {
		return nil, fmt.Errorf("SUBREWIND_TOKEN_RENEW_AFTER (%s) must be less than SUBREWIND_TOKEN_TTL (%s)", c.TokenRenewAfter, c.TokenTTL)
	}
	switch c.CookieSecure {
	case "auto", "true", "false":
	default:
		return nil, fmt.Errorf("SUBREWIND_COOKIE_SECURE: %q", c.CookieSecure)
	}
	// A misspelled level is a configuration error rather than a silent fallback
	// to info: whoever asked for "warning" and got info would read a log that is
	// not the one they configured, and would not know it.
	switch l := strings.ToLower(strings.TrimSpace(c.LogLevel)); l {
	case "debug", "info", "warn", "error":
		c.LogLevel = l
	default:
		return nil, fmt.Errorf("SUBREWIND_LOG_LEVEL: %q (want debug, info, warn or error)", c.LogLevel)
	}
	if v := os.Getenv("SUBREWIND_TRUSTED_PROXIES"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.TrustedProxies = append(c.TrustedProxies, s)
			}
		}
	}
	origins, err := parseCORSOrigins(os.Getenv("SUBREWIND_CORS_ORIGINS"))
	if err != nil {
		return nil, err
	}
	c.CORSOrigins = origins
	roots, err := parseBrowsableRoots(os.Getenv("SUBREWIND_BROWSABLE_ROOTS"))
	if err != nil {
		return nil, err
	}
	c.BrowsableRoots = roots
	// The extension package default lives under the data directory, so it must
	// be resolved after DataDir is final (hence here, not in the literal
	// above). Like every other variable, an empty value counts as unset and
	// takes the default.
	c.ExtensionPath = getenv("SUBREWIND_EXTENSION_PATH", filepath.Join(c.DataDir, "extension", "subrewind-extension.zip"))
	// Read straight from the environment rather than through getenv: there is
	// no default, and the empty string (unset) is the "off" value itself. The
	// directory is not checked here — Load does no IO; cmd validates it.
	c.WebDir = os.Getenv("SUBREWIND_WEB_DIR")
	// The two service URL fallbacks: read raw (empty = unset = no fallback) and
	// validated with the settings' own rule. A misspelling is a startup error
	// naming the variable, like every other variable here — silently ignoring it
	// would leave the stack running with the service unconfigured while the
	// operator believes it is wired up.
	c.TTSURL = os.Getenv("SUBREWIND_TTS_URL")
	if !settings.ValidServiceURL(c.TTSURL) {
		return nil, fmt.Errorf("SUBREWIND_TTS_URL: %q is not an http(s) URL (expected scheme://host[:port], or empty)", c.TTSURL)
	}
	c.LanguageURL = os.Getenv("SUBREWIND_LANGUAGE_URL")
	if !settings.ValidServiceURL(c.LanguageURL) {
		return nil, fmt.Errorf("SUBREWIND_LANGUAGE_URL: %q is not an http(s) URL (expected scheme://host[:port], or empty)", c.LanguageURL)
	}
	c.BackupMaxBytes = 2 << 30
	if v := os.Getenv("SUBREWIND_BACKUP_MAX_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1<<20 {
			return nil, fmt.Errorf("SUBREWIND_BACKUP_MAX_BYTES: %q (want a byte count of at least 1 MiB)", v)
		}
		c.BackupMaxBytes = n
	}
	return c, nil
}

// parseCORSOrigins parses SUBREWIND_CORS_ORIGINS: a comma-separated origin
// whitelist tolerant of surrounding whitespace, with empty entries dropped.
// Empty (unset, or all empty entries) means CORS is off and nil is returned.
//
// An invalid entry fails Load instead of being silently ignored the way
// TRUSTED_PROXIES entries are: a missing CORS whitelist entry means the browser
// refuses to read the response — the web client is unusable while the server
// log shows nothing. Speak up at startup rather than misconfigure silently.
// Only full http/https origins are accepted (scheme + non-empty host + optional
// port, no path/query/fragment/userinfo): that is exactly the shape of the
// Origin header browsers send. Anything else (a path, a trailing slash, a bare
// host without scheme) can never match, so the entry would be useless.
func parseCORSOrigins(v string) ([]string, error) {
	var out []string
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		u, err := url.Parse(s)
		if err != nil || !validOrigin(u) {
			return nil, fmt.Errorf("SUBREWIND_CORS_ORIGINS: %q is not an http(s) origin (expected scheme://host[:port], no path)", s)
		}
		out = append(out, s)
	}
	return out, nil
}

// parseBrowsableRoots parses SUBREWIND_BROWSABLE_ROOTS: a comma-separated list
// of absolute directory paths, tolerant of surrounding whitespace, with empty
// entries dropped. Empty (unset, or all empty entries) means "not confined" and
// nil is returned. Paths are normalised through filepath.Clean so that a
// trailing slash or a doubled separator cannot make two spellings of one
// directory into two roots.
//
// A relative entry fails Load: the picker compares paths byte-wise against the
// roots, and a relative root would match nothing while looking configured —
// the user would see "outside the browsable roots" for every directory and no
// hint why. A "~" entry is rejected for the same reason: the shell would expand
// it interactively, but the env of a launchd service or a container does not.
func parseBrowsableRoots(v string) ([]string, error) {
	var out []string
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "~") {
			return nil, fmt.Errorf("SUBREWIND_BROWSABLE_ROOTS: %q starts with ~; give the expanded absolute path", s)
		}
		if !filepath.IsAbs(s) {
			return nil, fmt.Errorf("SUBREWIND_BROWSABLE_ROOTS: %q is not an absolute path", s)
		}
		out = append(out, filepath.Clean(s))
	}
	return out, nil
}

// validOrigin reports whether u is a usable origin: http/https, a non-empty
// host, and nothing beyond the authority. A non-numeric port ("http://host:abc")
// needs no check here — url.Parse itself rejects it.
func validOrigin(u *url.URL) bool {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	// Browsers never serialize an origin with a path, so u.Path can only be empty
	// or "/" (parsing "http://a/" yields "/"); the latter is rejected too.
	if u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil {
		return false
	}
	// url.Parse accepts "http://host:" (colon, no port), but browsers omit a
	// default port entirely, so the Origin header never carries a trailing colon
	// and such an entry can never match. The colon can only sit at the end of the
	// host: an IPv6 literal ends with "]".
	return !strings.HasSuffix(u.Host, ":")
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parseSecondsOrDuration extends time.ParseDuration with a bare number meaning
// seconds: "45", "45s" and "1m" all work. Timeouts are most naturally written
// in seconds, and requiring "45s" would offload the implementation's limitation
// onto the user.
func parseSecondsOrDuration(s string) (time.Duration, error) {
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Duration(n * float64(time.Second)), nil
	}
	return time.ParseDuration(s)
}

// parseDaysOrDuration extends time.ParseDuration with a day unit: "14d", "1.5d".
// Token lifetimes are most naturally written in days, and ParseDuration rejects
// "d" (unknown unit "d") — making users convert to "336h" offloads the
// implementation's limitation onto them. Only a trailing "d" is treated as days;
// everything else goes to ParseDuration unchanged, so "ms", "m", "h" and friends
// keep their usual behavior.
func parseDaysOrDuration(s string) (time.Duration, error) {
	if num, ok := strings.CutSuffix(s, "d"); ok {
		if days, err := strconv.ParseFloat(num, 64); err == nil {
			return time.Duration(days * float64(24*time.Hour)), nil
		}
	}
	return time.ParseDuration(s)
}
