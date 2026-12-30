// SPDX-License-Identifier: AGPL-3.0-only

package logutil

import (
	"testing"
	"time"
)

func TestRedactURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "http://host:8880/v1/audio/speech", "http://host:8880/v1/audio/speech"},
		{"userinfo", "http://user:secret@host/parse", "http://redacted@host/parse"},
		{"token query", "http://host/parse?token=abc123", "http://host/parse?token=redacted"},
		{"mixed query", "http://host/parse?lang=en&api_key=abc", "http://host/parse?api_key=redacted&lang=en"},
		{"hyphenated key", "http://host/parse?api-key=abc", "http://host/parse?api-key=redacted"},
		{"upper case key", "http://host/parse?Token=abc", "http://host/parse?Token=redacted"},
		{"fragment", "http://host/parse#access_token=abc", "http://host/parse"},
		{"unparsable", "http://[::1", "redacted (unparsable url)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactURL(tc.in); got != tc.want {
				t.Errorf("RedactURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRedactURLKeepsNonSensitiveQuery guards the other direction: a query
// parameter that merely looks unusual must survive, or the record stops
// answering "which service was asked".
func TestRedactURLKeepsNonSensitiveQuery(t *testing.T) {
	if got := RedactURL("http://host/parse?model=en_core_web_sm"); got != "http://host/parse?model=en_core_web_sm" {
		t.Errorf("non-sensitive query was altered: %q", got)
	}
}

// TestRedactQuery: the inbound query of a request goes into the access log as
// it is, so a client that authenticates through it must not have its credential
// written to a file that stays on disk for a week.
func TestRedactQuery(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"harmless", "q=hello&limit=20", "q=hello&limit=20"},
		{"token", "q=hello&token=abc", "q=hello&token=redacted"},
		{"hyphenated", "api-key=abc", "api-key=redacted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactQuery(tc.in); got != tc.want {
				t.Errorf("RedactQuery(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestMillis(t *testing.T) {
	if got := Millis(1500 * time.Microsecond); got != 1.5 {
		t.Errorf("Millis(1.5ms) = %v, want 1.5", got)
	}
	if got := Millis(0); got != 0 {
		t.Errorf("Millis(0) = %v, want 0", got)
	}
}
