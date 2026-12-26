// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// configEnvNames lists every environment variable Load() reads.
var configEnvNames = []string{
	"SUBREWIND_ADDR",
	"SUBREWIND_COOKIE_SECURE",
	"SUBREWIND_CORS_ORIGINS",
	"SUBREWIND_DATA_DIR",
	"SUBREWIND_LANGUAGESERVICE_PYTHON",
	"SUBREWIND_LOG_FILE",
	"SUBREWIND_LOG_LEVEL",
	"SUBREWIND_TOKEN_RENEW_AFTER",
	"SUBREWIND_TOKEN_TTL",
	"SUBREWIND_TRUSTED_PROXIES",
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

// Media / streaming / plugin environment variables removed during the scope
// cut: setting them must have no effect, otherwise a corresponding field still
// lingers in Config.
func TestRemovedVariablesAreIgnored(t *testing.T) {
	cleanConfigEnv(t)
	for _, k := range []string{
		"SUBREWIND_FFMPEG", "SUBREWIND_FFPROBE", "SUBREWIND_SCAN_CONCURRENCY",
		"SUBREWIND_STREAM_IDLE_TIMEOUT", "SUBREWIND_STREAM_MAX_SESSIONS", "SUBREWIND_STREAM_READAHEAD",
		"SUBREWIND_HWACCEL", "SUBREWIND_HWACCEL_DEVICE", "SUBREWIND_EXTENSION_PATH",
	} {
		t.Setenv(k, "garbage")
	}
	if _, err := Load(); err != nil {
		t.Fatalf("removed variables must not affect Load: %v", err)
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
