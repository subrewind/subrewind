// SPDX-License-Identifier: AGPL-3.0-only

// Package logutil holds the helpers shared by the layers that write log
// records (application, infrastructure, interfaces). It imports nothing from
// the project, so every layer may depend on it without breaking the inward
// dependency rule.
package logutil

import (
	"net/url"
	"strings"
	"time"
)

// sensitiveQueryKeys are the query parameter names whose value never reaches a
// log record. A user may point tts.url / language.url at a service that
// authenticates through the query string; the URL travels into log lines
// verbatim, so the value is replaced while the parameter name stays visible.
// The spellings cover the common variants of the same three ideas (token, key,
// secret), hyphen included — an upstream that wants `api-key` will not accept
// `api_key`.
var sensitiveQueryKeys = map[string]bool{
	"access-key":   true,
	"access_token": true,
	"api-key":      true,
	"api_key":      true,
	"apikey":       true,
	"auth":         true,
	"key":          true,
	"password":     true,
	"passwd":       true,
	"pwd":          true,
	"secret":       true,
	"sig":          true,
	"signature":    true,
	"token":        true,
}

// RedactURL returns raw with every credential removed: userinfo (user:password@
// in the authority), the fragment and the value of each sensitive query
// parameter become "redacted". The scheme, host, port, path and the remaining
// query are kept, so the record still says which service was addressed.
//
// The fragment is dropped rather than inspected: it is never sent to the
// server, so it cannot affect what was addressed, and an implicit-flow URL
// (`#access_token=…`) puts a credential exactly there.
//
// An unparsable URL is replaced entirely: whatever made it unparsable could
// also hide a credential, and a log line is not the place to guess.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "redacted (unparsable url)"
	}
	if u.User != nil {
		u.User = url.User("redacted")
	}
	u.Fragment, u.RawFragment = "", ""
	if u.RawQuery == "" {
		return u.String()
	}
	redacted := RedactQuery(u.RawQuery)
	if redacted != u.RawQuery {
		u.RawQuery = redacted
	}
	return u.String()
}

// RedactQuery returns a raw query string with the value of every sensitive
// parameter replaced. A query that cannot be parsed is returned unchanged: it
// is what the client sent, and guessing at its structure is how a credential
// slips through.
func RedactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	redacted := false
	for k := range q {
		if sensitiveQueryKeys[strings.ToLower(k)] {
			q.Set(k, "redacted")
			redacted = true
		}
	}
	if !redacted {
		return raw
	}
	return q.Encode()
}

// Millis returns d as milliseconds. Log records carry durations as this number
// rather than time.Duration's "1.234ms" string: a number aggregates (p95 over
// a day of lines) without parsing, and a unit suffix is not part of the field
// name when the name already says ms.
func Millis(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}
