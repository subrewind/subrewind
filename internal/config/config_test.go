// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// configEnvNames lists every environment variable Load() reads.
var configEnvNames = []string{
	"SUBREWIND_ADDR",
	"SUBREWIND_AUTH",
	"SUBREWIND_BROWSABLE_ROOTS",
	"SUBREWIND_COOKIE_SECURE",
	"SUBREWIND_CORS_ORIGINS",
	"SUBREWIND_DATA_DIR",
	"SUBREWIND_EXTENSION_PATH",
	"SUBREWIND_FFMPEG",
	"SUBREWIND_FFPROBE",
	"SUBREWIND_HWACCEL",
	"SUBREWIND_HWACCEL_DEVICE",
	"SUBREWIND_LANGUAGESERVICE_PYTHON",
	"SUBREWIND_LOG_FILE",
	"SUBREWIND_LOG_LEVEL",
	"SUBREWIND_SCAN_CONCURRENCY",
	"SUBREWIND_STREAM_IDLE_TIMEOUT",
	"SUBREWIND_STREAM_MAX_SESSIONS",
	"SUBREWIND_STREAM_READAHEAD",
	"SUBREWIND_TOKEN_RENEW_AFTER",
	"SUBREWIND_TOKEN_TTL",
	"SUBREWIND_TRUSTED_PROXIES",
	"SUBREWIND_WEB_DIR",
	"SUBREWIND_TTS_URL",
	"SUBREWIND_LANGUAGE_URL",
}

// cleanConfigEnv blanks every config environment variable so that a real
// SUBREWIND_* setting on the dev machine cannot leak into a test. Load() treats
// the empty string as unset; t.Setenv serializes the tests and restores the
// environment afterwards.
func cleanConfigEnv(t *testing.T) {
	t.Helper()
	for _, k := range configEnvNames {
		t.Setenv(k, "")
	}
}

// Dev-time default listen address and data dir: kept apart from the predecessor
// project (39417) so both can run on the same machine.
func TestAddrAndDataDirDefaults(t *testing.T) {
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != "127.0.0.1:28744" {
		t.Errorf("Addr default = %q, want 127.0.0.1:28744", c.Addr)
	}
	if c.DataDir != "./data" {
		t.Errorf("DataDir default = %q, want ./data", c.DataDir)
	}
	if c.LanguageServicePython != "python3" {
		t.Errorf("LanguageServicePython default = %q, want python3", c.LanguageServicePython)
	}
}

// The extension package path. It used to be a "removed variable" (the browser
// extension was not part of this workspace); since contract 1.2.0 the server
// serves the package at GET /extension/download, so the variable is a real
// setting: an override is taken verbatim (the file is not checked at startup —
// the download is optional), and the default lives under the data directory and
// therefore follows SUBREWIND_DATA_DIR. Like every other variable, an empty
// value counts as unset and takes the default.
func TestExtensionPath(t *testing.T) {
	// Default: <DataDir>/extension/subrewind-extension.zip, with the dev data
	// dir (./data; filepath.Join drops the "./").
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("data", "extension", "subrewind-extension.zip"); c.ExtensionPath != want {
		t.Errorf("ExtensionPath default = %q, want %q", c.ExtensionPath, want)
	}
	// The default follows a relocated data dir.
	t.Setenv("SUBREWIND_DATA_DIR", "/srv/subrewind")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/srv/subrewind", "extension", "subrewind-extension.zip"); c.ExtensionPath != want {
		t.Errorf("ExtensionPath with relocated DataDir = %q, want %q", c.ExtensionPath, want)
	}
	// An override is taken verbatim; a file that does not exist is not an error.
	t.Setenv("SUBREWIND_EXTENSION_PATH", "/opt/packages/my-extension.zip")
	c, err = Load()
	if err != nil {
		t.Fatalf("EXTENSION_PATH override must not fail Load: %v", err)
	}
	if c.ExtensionPath != "/opt/packages/my-extension.zip" {
		t.Errorf("ExtensionPath override = %q", c.ExtensionPath)
	}
	// An empty value counts as unset: back to the default under the data dir.
	t.Setenv("SUBREWIND_EXTENSION_PATH", "")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/srv/subrewind", "extension", "subrewind-extension.zip"); c.ExtensionPath != want {
		t.Errorf("EXTENSION_PATH=\"\" → %q, want the default %q", c.ExtensionPath, want)
	}
}

// The web client directory: unset (the dev default) means static hosting is
// off, a set value is taken verbatim. Whether the directory exists is not
// Load's concern — it does no IO; cmd validates it so a bad path fails startup
// instead of leaving a server that looks deployed but serves API only.
func TestWebDir(t *testing.T) {
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.WebDir != "" {
		t.Errorf("WebDir default = %q, want empty (static hosting off)", c.WebDir)
	}
	t.Setenv("SUBREWIND_WEB_DIR", "/app/web")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.WebDir != "/app/web" {
		t.Errorf("WebDir override = %q, want /app/web", c.WebDir)
	}
	// An empty value counts as unset: back to off.
	t.Setenv("SUBREWIND_WEB_DIR", "")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.WebDir != "" {
		t.Errorf("WEB_DIR=\"\" → %q, want empty", c.WebDir)
	}
}

// The two service URL fallbacks: unset (the dev default) means no fallback; a
// set value is taken verbatim (the trailing slash is the settings' concern, not
// Load's).
func TestServiceURLFallbacks(t *testing.T) {
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TTSURL != "" || c.LanguageURL != "" {
		t.Errorf("TTSURL/LanguageURL defaults = %q/%q, want empty", c.TTSURL, c.LanguageURL)
	}
	t.Setenv("SUBREWIND_TTS_URL", "http://kokoro:7100")
	t.Setenv("SUBREWIND_LANGUAGE_URL", "https://language.internal:7119/")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TTSURL != "http://kokoro:7100" || c.LanguageURL != "https://language.internal:7119/" {
		t.Errorf("TTSURL/LanguageURL overrides = %q/%q", c.TTSURL, c.LanguageURL)
	}
}

// A value that is not an http(s) URL fails Load and names the variable: the
// same rule the settings themselves enforce, so the stack can never start with
// a pre-set URL the settings page would refuse to save back.
func TestServiceURLFallbacksRejectInvalid(t *testing.T) {
	for _, tc := range []struct{ k, v string }{
		{"SUBREWIND_TTS_URL", "ftp://kokoro:7100"},
		{"SUBREWIND_TTS_URL", "kokoro:7100"},
		{"SUBREWIND_TTS_URL", "http://"},
		{"SUBREWIND_LANGUAGE_URL", "file:///tmp/parse"},
		{"SUBREWIND_LANGUAGE_URL", "localhost:7119"},
	} {
		cleanConfigEnv(t)
		t.Setenv(tc.k, tc.v)
		_, err := Load()
		if err == nil {
			t.Errorf("%s=%s: must be rejected", tc.k, tc.v)
			continue
		}
		if !strings.Contains(err.Error(), tc.k) {
			t.Errorf("%s=%s: error should name the variable, got: %v", tc.k, tc.v, err)
		}
	}
}

// The media and streaming defaults. The original playback tier needs neither
// ffmpeg nor ffprobe, so these only matter for scanning, embedded subtitle
// extraction and the windowed tiers.
func TestMediaDefaults(t *testing.T) {
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.FFmpeg != "ffmpeg" || c.FFprobe != "ffprobe" {
		t.Errorf("FFmpeg/FFprobe defaults = %q/%q, want ffmpeg/ffprobe", c.FFmpeg, c.FFprobe)
	}
	if c.ScanConcurrency != 4 {
		t.Errorf("ScanConcurrency default = %d, want 4", c.ScanConcurrency)
	}
	if c.StreamIdleTimeout != 30*time.Second {
		t.Errorf("StreamIdleTimeout default = %v, want 30s", c.StreamIdleTimeout)
	}
	if c.StreamMaxSessions != 2 {
		t.Errorf("StreamMaxSessions default = %d, want 2", c.StreamMaxSessions)
	}
	if c.StreamReadAheadSec != 30 {
		t.Errorf("StreamReadAheadSec default = %d, want 30", c.StreamReadAheadSec)
	}
	if c.HardwareAcceleration != "none" {
		t.Errorf("HardwareAcceleration default = %q, want none", c.HardwareAcceleration)
	}
	if c.HWAccelDevice != "/dev/dri/renderD128" {
		t.Errorf("HWAccelDevice default = %q, want /dev/dri/renderD128", c.HWAccelDevice)
	}
}

func TestMediaOverrides(t *testing.T) {
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_FFMPEG", "/opt/bin/ffmpeg")
	t.Setenv("SUBREWIND_FFPROBE", "/opt/bin/ffprobe")
	t.Setenv("SUBREWIND_SCAN_CONCURRENCY", "8")
	t.Setenv("SUBREWIND_STREAM_IDLE_TIMEOUT", "90s")
	t.Setenv("SUBREWIND_STREAM_MAX_SESSIONS", "4")
	t.Setenv("SUBREWIND_STREAM_READAHEAD", "120")
	t.Setenv("SUBREWIND_HWACCEL", "videotoolbox")
	t.Setenv("SUBREWIND_HWACCEL_DEVICE", "/dev/dri/renderD129")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.FFmpeg != "/opt/bin/ffmpeg" || c.FFprobe != "/opt/bin/ffprobe" {
		t.Errorf("FFmpeg/FFprobe = %q/%q", c.FFmpeg, c.FFprobe)
	}
	if c.ScanConcurrency != 8 || c.StreamMaxSessions != 4 || c.StreamReadAheadSec != 120 {
		t.Errorf("scan=%d sessions=%d readAhead=%d", c.ScanConcurrency, c.StreamMaxSessions, c.StreamReadAheadSec)
	}
	if c.StreamIdleTimeout != 90*time.Second {
		t.Errorf("StreamIdleTimeout = %v, want 90s", c.StreamIdleTimeout)
	}
	if c.HardwareAcceleration != "videotoolbox" || c.HWAccelDevice != "/dev/dri/renderD129" {
		t.Errorf("hwaccel = %q device = %q", c.HardwareAcceleration, c.HWAccelDevice)
	}
}

// The idle timeout is most naturally written as a bare number of seconds, which
// time.ParseDuration rejects; "45", "45s" and "1m" must all work.
func TestStreamIdleTimeoutAcceptsBareSeconds(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"45", 45 * time.Second},
		{"45s", 45 * time.Second},
		{"1m", time.Minute},
		{"1.5", 1500 * time.Millisecond},
	}
	for _, tc := range cases {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_STREAM_IDLE_TIMEOUT", tc.in)
		c, err := Load()
		if err != nil {
			t.Fatalf("IDLE_TIMEOUT=%s: %v", tc.in, err)
		}
		if c.StreamIdleTimeout != tc.want {
			t.Errorf("IDLE_TIMEOUT=%s → %v, want %v", tc.in, c.StreamIdleTimeout, tc.want)
		}
	}
}

// Hardware acceleration is matched case-insensitively and tolerates surrounding
// whitespace, but an unknown value is a configuration error: falling back to
// software encoding would let the user believe acceleration is in effect.
func TestHardwareAccelerationIsNormalized(t *testing.T) {
	for _, v := range []string{"none", "qsv", "vaapi", "nvenc", "videotoolbox", " NVENC ", "VideoToolbox"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_HWACCEL", v)
		c, err := Load()
		if err != nil {
			t.Fatalf("HWACCEL=%q: %v", v, err)
		}
		if want := strings.ToLower(strings.TrimSpace(v)); c.HardwareAcceleration != want {
			t.Errorf("HWACCEL=%q → %q, want %q", v, c.HardwareAcceleration, want)
		}
	}
}

// Out-of-range and unparsable values fail Load and name the offending variable,
// so a typo in a deployment does not silently degrade to a default.
func TestMediaVariablesRejectInvalid(t *testing.T) {
	for _, tc := range []struct{ k, v string }{
		{"SUBREWIND_SCAN_CONCURRENCY", "0"},
		{"SUBREWIND_SCAN_CONCURRENCY", "65"},
		{"SUBREWIND_SCAN_CONCURRENCY", "abc"},
		{"SUBREWIND_STREAM_MAX_SESSIONS", "0"},
		{"SUBREWIND_STREAM_MAX_SESSIONS", "65"},
		{"SUBREWIND_STREAM_MAX_SESSIONS", "many"},
		{"SUBREWIND_STREAM_READAHEAD", "0"},
		{"SUBREWIND_STREAM_READAHEAD", "-5"},
		{"SUBREWIND_STREAM_IDLE_TIMEOUT", "500ms"}, // below the 1s floor
		{"SUBREWIND_STREAM_IDLE_TIMEOUT", "abc"},
		{"SUBREWIND_HWACCEL", "cuda"},
	} {
		cleanConfigEnv(t)
		t.Setenv(tc.k, tc.v)
		_, err := Load()
		if err == nil {
			t.Errorf("%s=%s: must be rejected", tc.k, tc.v)
			continue
		}
		if !strings.Contains(err.Error(), tc.k) {
			t.Errorf("%s=%s: error should name the variable, got: %v", tc.k, tc.v, err)
		}
	}
}

func TestTokenDefaults(t *testing.T) {
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	// Defaults of 14 days TTL and 24h renewal mean 13 days of inactivity forces a
	// fresh login. "Away for a week and the session still works" depends on the
	// relation between the two; if you change either, recheck that the time math
	// still holds (see the comment on identity.ShouldRenewToken).
	if c.TokenTTL != 336*time.Hour {
		t.Fatalf("TokenTTL default = %v, want 336h", c.TokenTTL)
	}
	if c.TokenRenewAfter != 24*time.Hour {
		t.Fatalf("TokenRenewAfter default = %v, want 24h", c.TokenRenewAfter)
	}
}

func TestTokenPolicyOverrides(t *testing.T) {
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_TOKEN_TTL", "48h")
	t.Setenv("SUBREWIND_TOKEN_RENEW_AFTER", "6h")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenTTL != 48*time.Hour || c.TokenRenewAfter != 6*time.Hour {
		t.Fatalf("overrides not applied: ttl=%v renew=%v", c.TokenTTL, c.TokenRenewAfter)
	}
}

// A renewal interval at or above the TTL means a token can never renew before
// it expires — the config silently disables renewal. Treated as an error.
func TestRenewAfterMustBeLessThanTTL(t *testing.T) {
	cases := []struct{ ttl, renew string }{
		{"24h", "24h"}, // equal
		{"12h", "24h"}, // greater
	}
	for _, tc := range cases {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_TOKEN_TTL", tc.ttl)
		t.Setenv("SUBREWIND_TOKEN_RENEW_AFTER", tc.renew)
		_, err := Load()
		if err == nil {
			t.Fatalf("ttl=%s renew=%s: must be rejected", tc.ttl, tc.renew)
		}
		if !strings.Contains(err.Error(), "SUBREWIND_TOKEN_RENEW_AFTER") {
			t.Fatalf("ttl=%s renew=%s: error should name the offending variable, got: %v", tc.ttl, tc.renew, err)
		}
	}
}

// Setting only the TTL while leaving the renewal interval at its default must
// also be rejected when the new TTL does not exceed 24h — rather than letting
// the user believe renewal is still working.
func TestShortTTLWithDefaultRenewAfterIsRejected(t *testing.T) {
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_TOKEN_TTL", "1h")
	if _, err := Load(); err == nil {
		t.Fatal("ttl=1h with default renew-after=24h must be rejected")
	}
}

func TestInvalidTokenDurationsAreRejected(t *testing.T) {
	for _, tc := range []struct{ k, v string }{
		{"SUBREWIND_TOKEN_TTL", "abc"},
		{"SUBREWIND_TOKEN_TTL", "30s"}, // below the floor
		{"SUBREWIND_TOKEN_TTL", "-1h"},
		{"SUBREWIND_TOKEN_RENEW_AFTER", "abc"},
		{"SUBREWIND_TOKEN_RENEW_AFTER", "0"},
	} {
		cleanConfigEnv(t)
		t.Setenv(tc.k, tc.v)
		_, err := Load()
		if err == nil {
			t.Fatalf("%s=%s: must be rejected", tc.k, tc.v)
		}
		if !strings.Contains(err.Error(), tc.k) {
			t.Fatalf("%s=%s: error should name the variable, got: %v", tc.k, tc.v, err)
		}
	}
}

// The day unit: token lifetimes are most naturally written in days, and "d" is
// supported by this package on top of ParseDuration. Only parsing is tested:
// each TTL is paired with a renewal interval far below it, so the
// "renew-after must be less than TTL" combination check never fires.
func TestDaysUnitIsAccepted(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"14d", 336 * time.Hour},
		{"1.5d", 36 * time.Hour},
		{"0.5d", 12 * time.Hour},
		{"336h", 336 * time.Hour}, // the pre-existing unit still works
		{"90s", 90 * time.Second},
		{"2m", 2 * time.Minute},
	}
	for _, tc := range cases {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_TOKEN_TTL", tc.in)
		t.Setenv("SUBREWIND_TOKEN_RENEW_AFTER", "1m")
		c, err := Load()
		if err != nil {
			t.Fatalf("TTL=%s: %v", tc.in, err)
		}
		if c.TokenTTL != tc.want {
			t.Fatalf("TTL=%s → %v, want %v", tc.in, c.TokenTTL, tc.want)
		}
	}
	// The renewal interval accepts days too.
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_TOKEN_TTL", "14d")
	t.Setenv("SUBREWIND_TOKEN_RENEW_AFTER", "1.5d")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenRenewAfter != 36*time.Hour {
		t.Fatalf("RENEW_AFTER=1.5d → %v, want 36h", c.TokenRenewAfter)
	}
}

// A trailing "d" only counts as days, and what precedes it must be numeric:
// anything else stays a configuration error. The renewal interval is set to its
// minimum so a rejection can only come from TTL parsing, not the combination check.
func TestDaysUnitRejectsMalformed(t *testing.T) {
	for _, v := range []string{"d", "dd", "1dd", "1d2", "d1", "1x", "-2d", "0d", "1.2.3d"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_TOKEN_TTL", v)
		t.Setenv("SUBREWIND_TOKEN_RENEW_AFTER", "1m")
		_, err := Load()
		if err == nil {
			t.Fatalf("TTL=%s: must be rejected", v)
		}
		if !strings.Contains(err.Error(), "SUBREWIND_TOKEN_TTL") {
			t.Fatalf("TTL=%s: must be rejected as a TTL problem, got: %v", v, err)
		}
	}
}

// The documented spellings of the production defaults: "14d" / "24h" written
// out must land exactly on the built-in defaults.
func TestDocumentedValuesMatchDefaults(t *testing.T) {
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_TOKEN_TTL", "14d")
	t.Setenv("SUBREWIND_TOKEN_RENEW_AFTER", "24h")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenTTL != 336*time.Hour || c.TokenRenewAfter != 24*time.Hour {
		t.Fatalf("14d/24h → %v/%v", c.TokenTTL, c.TokenRenewAfter)
	}
}

// COOKIE_SECURE accepts only auto / true / false; a misspelling is an error
// rather than a guess at which one the user meant.
func TestCookieSecureEnum(t *testing.T) {
	for _, v := range []string{"auto", "true", "false"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_COOKIE_SECURE", v)
		c, err := Load()
		if err != nil || c.CookieSecure != v {
			t.Errorf("COOKIE_SECURE=%s: c=%v err=%v", v, c.CookieSecure, err)
		}
	}
	for _, v := range []string{"True", "1", "yes", ""} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_COOKIE_SECURE", v)
		if v == "" {
			continue // empty counts as unset → default auto, legal
		}
		if _, err := Load(); err == nil {
			t.Errorf("COOKIE_SECURE=%s must be rejected", v)
		}
	}
}

// AUTH accepts only on / off, case and surrounding whitespace aside, and
// defaults to off (an empty value counts as unset). Anything else is an error
// naming the variable: "1" or "yes" read as "off" would leave the server
// unauthenticated while the operator believes auth is on.
func TestAuthEnum(t *testing.T) {
	// Default: off.
	cleanConfigEnv(t)
	c, err := Load()
	if err != nil || c.AuthEnabled {
		t.Errorf("AUTH default: enabled=%v err=%v, want false", c.AuthEnabled, err)
	}
	for v, want := range map[string]bool{"on": true, "ON": true, " on ": true, "off": false, "Off": false} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_AUTH", v)
		c, err := Load()
		if err != nil || c.AuthEnabled != want {
			t.Errorf("AUTH=%q: enabled=%v err=%v, want %v", v, c.AuthEnabled, err, want)
		}
	}
	// Empty counts as unset and takes the default.
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_AUTH", "")
	if c, err := Load(); err != nil || c.AuthEnabled {
		t.Errorf("AUTH=\"\": enabled=%v err=%v, want the default false", c.AuthEnabled, err)
	}
	for _, v := range []string{"1", "yes", "true", "of"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_AUTH", v)
		_, err := Load()
		if err == nil {
			t.Errorf("AUTH=%q must be rejected", v)
			continue
		}
		if !strings.Contains(err.Error(), "SUBREWIND_AUTH") {
			t.Errorf("AUTH=%q: error should name the variable, got: %v", v, err)
		}
	}
}

// LOG_LEVEL accepts only the four level names, case and surrounding whitespace
// aside; a misspelling is an error rather than a silent fallback to info, which
// would have the operator reading a log they did not configure.
func TestLogLevelEnum(t *testing.T) {
	for v, want := range map[string]string{
		"debug":   "debug",
		"info":    "info",
		"warn":    "warn",
		"error":   "error",
		"INFO":    "info",
		"  Warn ": "warn",
	} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_LOG_LEVEL", v)
		c, err := Load()
		if err != nil || c.LogLevel != want {
			t.Errorf("LOG_LEVEL=%q: level=%v err=%v, want %q", v, c, err, want)
		}
	}
	for _, v := range []string{"warning", "trace", "verbose", "0", "info2"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_LOG_LEVEL", v)
		if _, err := Load(); err == nil {
			t.Errorf("LOG_LEVEL=%q must be rejected", v)
		}
	}
}

// The trusted proxy list: comma-separated, tolerant of surrounding whitespace,
// empty entries dropped.
func TestTrustedProxies(t *testing.T) {
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_TRUSTED_PROXIES", " 10.0.0.1/32 , 192.168.0.0/16 ,, ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.TrustedProxies) != 2 || c.TrustedProxies[0] != "10.0.0.1/32" || c.TrustedProxies[1] != "192.168.0.0/16" {
		t.Errorf("TrustedProxies = %v", c.TrustedProxies)
	}
}

// CORS whitelist unset or empty: CORS is off (nil rather than an empty slice —
// downstream checks len, so they are equivalent, but nil makes "not configured"
// obvious in test output). This is the default shape and must match the original
// behavior exactly.
func TestCORSOriginsEmptyByDefault(t *testing.T) {
	for _, v := range []string{"", "   ", " , ,"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_CORS_ORIGINS", v)
		c, err := Load()
		if err != nil {
			t.Fatalf("CORS_ORIGINS=%q: %v", v, err)
		}
		if len(c.CORSOrigins) != 0 {
			t.Errorf("CORS_ORIGINS=%q → %v, want no origins", v, c.CORSOrigins)
		}
	}
}

// The CORS whitelist with one and several origins: surrounding whitespace
// tolerated, empty entries dropped, original spelling preserved (exact matching
// uses it verbatim).
func TestCORSOriginsList(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"http://localhost:35307", []string{"http://localhost:35307"}},
		{"http://localhost:35307,https://subrewind.example.com", []string{"http://localhost:35307", "https://subrewind.example.com"}},
		{" http://localhost:35307 , https://[::1]:35307 ,, ", []string{"http://localhost:35307", "https://[::1]:35307"}},
	}
	for _, tc := range cases {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_CORS_ORIGINS", tc.in)
		c, err := Load()
		if err != nil {
			t.Fatalf("CORS_ORIGINS=%q: %v", tc.in, err)
		}
		if strings.Join(c.CORSOrigins, "|") != strings.Join(tc.want, "|") {
			t.Errorf("CORS_ORIGINS=%q → %v, want %v", tc.in, c.CORSOrigins, tc.want)
		}
	}
}

// An invalid origin must fail Load and name the offending entry: silently
// ignoring it would let a cross-origin deployment quietly stop working, with no
// trace in the server log (the symptom — the browser refusing to read the
// response — never reaches it). Every case below looks like an origin but can
// never equal an Origin header the browser sends.
func TestCORSOriginsRejectsInvalid(t *testing.T) {
	cases := []struct{ value, bad string }{
		{"localhost:35307", "localhost:35307"},                 // missing scheme
		{"ftp://example.com", "ftp://example.com"},             // not http(s)
		{"http://", "http://"},                                 // missing host
		{"http://example.com/", "http://example.com/"},         // trailing slash (the browser sends http://example.com)
		{"http://example.com/api", "http://example.com/api"},   // with path
		{"http://example.com?x=1", "http://example.com?x=1"},   // with query
		{"http://example.com#frag", "http://example.com#frag"}, // with fragment
		{"http://user@example.com", "http://user@example.com"}, // with userinfo
		{"http://example.com:abc", "http://example.com:abc"},   // non-numeric port
		{"http://example.com:", "http://example.com:"},         // colon without a port: browsers omit a default port, so this can never match
		{"http://localhost:35307, bad", "bad"},                 // one bad entry among good ones
		{"http://localhost:35307,bogus,", "bogus"},             // bad entry at the end
	}
	for _, tc := range cases {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_CORS_ORIGINS", tc.value)
		_, err := Load()
		if err == nil {
			t.Errorf("CORS_ORIGINS=%q: must be rejected", tc.value)
			continue
		}
		if !strings.Contains(err.Error(), "SUBREWIND_CORS_ORIGINS") {
			t.Errorf("CORS_ORIGINS=%q: error should name the variable, got: %v", tc.value, err)
		}
		// The error must quote the offending entry verbatim, so that with several
		// entries the user knows which one to fix.
		if !strings.Contains(err.Error(), strconv.Quote(tc.bad)) {
			t.Errorf("CORS_ORIGINS=%q: error should quote the offending item %q, got: %v", tc.value, tc.bad, err)
		}
	}
}

// The directory picker is unconfined by default (bare metal): no roots means
// every readable absolute path may be listed.
func TestBrowsableRootsEmptyByDefault(t *testing.T) {
	for _, v := range []string{"", "   ", " , ,"} {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_BROWSABLE_ROOTS", v)
		c, err := Load()
		if err != nil {
			t.Fatalf("BROWSABLE_ROOTS=%q: %v", v, err)
		}
		if len(c.BrowsableRoots) != 0 {
			t.Errorf("BROWSABLE_ROOTS=%q → %v, want no roots", v, c.BrowsableRoots)
		}
	}
}

// Several roots: whitespace tolerated, empty entries dropped, each path
// cleaned so that a trailing slash or a doubled separator cannot turn two
// spellings of one directory into two roots.
func TestBrowsableRootsList(t *testing.T) {
	cleanConfigEnv(t)
	t.Setenv("SUBREWIND_BROWSABLE_ROOTS", " /media/series , /media/films//, ,/mnt/nas ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/media/series", "/media/films", "/mnt/nas"}
	if strings.Join(c.BrowsableRoots, "|") != strings.Join(want, "|") {
		t.Errorf("BrowsableRoots = %v, want %v", c.BrowsableRoots, want)
	}
}

// A relative or "~" root would match nothing at browse time while looking
// configured — every directory would answer "outside the browsable roots" with
// no hint why — so Load refuses it and names the entry.
func TestBrowsableRootsRejectsRelativeAndTilde(t *testing.T) {
	cases := []struct{ value, bad string }{
		{"media/series", "media/series"},
		{"~/Movies", "~/Movies"},
		{"/media/series, ./relative", "./relative"},
	}
	for _, tc := range cases {
		cleanConfigEnv(t)
		t.Setenv("SUBREWIND_BROWSABLE_ROOTS", tc.value)
		_, err := Load()
		if err == nil {
			t.Errorf("BROWSABLE_ROOTS=%q: must be rejected", tc.value)
			continue
		}
		if !strings.Contains(err.Error(), "SUBREWIND_BROWSABLE_ROOTS") || !strings.Contains(err.Error(), strconv.Quote(tc.bad)) {
			t.Errorf("BROWSABLE_ROOTS=%q: error should name the variable and quote %q, got: %v", tc.value, tc.bad, err)
		}
	}
}
