// SPDX-License-Identifier: AGPL-3.0-only

// Package config holds the server runtime configuration, taken entirely from
// SUBREWIND_* environment variables. There is no config file; Load is the only
// entry point.
package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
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
		TokenTTL:              336 * time.Hour, // 14 days
		TokenRenewAfter:       24 * time.Hour,
		LanguageServicePython: getenv("SUBREWIND_LANGUAGESERVICE_PYTHON", "python3"),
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
