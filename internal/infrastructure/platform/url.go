// SPDX-License-Identifier: AGPL-3.0-only

package platform

import (
	"net/url"
	"strings"
)

// parseHTTPURL parses a URL and requires http/https, a host and no userinfo.
// A protocol-relative URL (//host/…) is not a complete URL, and userinfo is a
// phishing technique — neither belongs in the database.
// When the query string contains an invalid escape (e.g. ?v=abc%zz),
// url.Values silently drops that key-value pair, giving the same result as an
// absent parameter, so RawQuery is not validated separately.
func parseHTTPURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, false
	}
	return u, true
}

// hostUnder reports whether the host is bareDomain itself or a subdomain of it.
// Hostname() is used instead of Host: Host carries the port
// (www.bilibili.com:443), and a plain suffix comparison would reject a
// legitimate URL with a port.
// A subdomain must be separated by ".": with a plain suffix check,
// evilbilibili.com would also end in bilibili.com.
// The host is lowercased for the comparison only: DNS names are
// case-insensitive (a user may paste https://WWW.BILIBILI.COM/…), and Go's
// url.Parse keeps the case. Only the compared copy is changed — the stored
// pageUrl is the raw input, and Ref carries no host, so nothing downstream
// depends on the original case.
func hostUnder(u *url.URL, bareDomain string) bool {
	host := strings.ToLower(u.Hostname())
	return host == bareDomain || strings.HasSuffix(host, "."+bareDomain)
}
