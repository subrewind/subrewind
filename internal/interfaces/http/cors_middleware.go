// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import "net/http"

// corsMaxAge is how long browsers may cache a preflight result in seconds (the
// Fetch standard caps it at 24 hours). Every write is preceded by a preflight;
// caching it is what keeps cross-origin deployments from doubling every request.
const corsMaxAge = "86400"

// cors is the cross-origin middleware: it adds Access-Control-* headers by origin
// whitelist and answers preflights itself.
//
// It serves exactly one shape: the web client and the API deployed separately
// (same host different port, or different domains). An empty origin list disables
// it entirely: no headers, no preflight interception, behavior identical to not
// having the middleware at all.
type cors struct {
	// origins is the whitelist (exact, case-sensitive match — the Origin a browser
	// sends is the serialized canonical form: lowercase scheme, lowercase host,
	// default port omitted; configure entries in the same form). The map gives
	// O(1) lookup, and lookups on a nil map are always false, so a zero cors
	// behaves as disabled.
	origins map[string]bool
}

// newCORS builds a cors; an empty origin list returns nil (Register skips
// mounting on that).
func newCORS(origins []string) *cors {
	if len(origins) == 0 {
		return nil
	}
	c := &cors{origins: make(map[string]bool, len(origins))}
	for _, o := range origins {
		c.origins[o] = true
	}
	return c
}

// handle is the middleware body. It must be mounted before the auth middleware:
// preflights carry no cookie (browsers never send credentials for OPTIONS) and no
// Bearer, so the auth middleware would 401 them first, and a failed preflight
// means the whole cross-origin request never goes out.
func (c *cors) handle(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" || !c.origins[origin] {
			// No Origin (same-origin request / curl) or not whitelisted: pass through
			// untouched with no headers. Not a 403 — CORS enforcement is a browser-side
			// mechanism and the server only needs to withhold authorization; a 403 would
			// overwrite a semantic that is meaningful to same-origin clients (resource
			// forbidden) and make debugging unable to tell a CORS misconfiguration from
			// a real denial.
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		// Echo the concrete origin instead of *: in credentials mode
		// (credentials: include) browsers reject *, and the cookie channel needs
		// credentials. The whitelist matches entries exactly, so echoing is safe.
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Credentials", "true")
		// The renewed token comes back via the X-SubRewind-Token header and the
		// request id via X-Request-Id; without exposing them, page scripts cannot
		// read them cross-origin — and a user could not quote the id the server's
		// log is correlated by.
		h.Set("Access-Control-Expose-Headers", TokenRenewedHeader+", "+requestIDHeader)
		// The response varies with Origin; tell caches not to reuse one origin's
		// answer for another.
		h.Add("Vary", "Origin")

		// Preflight: OPTIONS plus Access-Control-Request-Method. Only true
		// preflights are intercepted, not every OPTIONS — the contract has no OPTIONS
		// routes today, but future ones must not be silently taken over here.
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", allowedMethods)
			h.Set("Access-Control-Allow-Headers", allowedHeaders(r))
			h.Set("Access-Control-Max-Age", corsMaxAge)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allowedMethods is every method the contract uses. Preflights answer with a
// fixed set, which is more robust than echoing the request's method (the browser
// only checks membership). PUT is the restore (PUT /backup replaces the whole
// data set).
const allowedMethods = "GET, POST, PATCH, PUT, DELETE, OPTIONS"

// allowedHeaders echoes the preflight's Access-Control-Request-Headers (only
// what the requester declared it needs); when nothing was declared, a default
// set applies — openapi-fetch sends Content-Type with JSON requests.
func allowedHeaders(r *http.Request) string {
	if v := r.Header.Get("Access-Control-Request-Headers"); v != "" {
		return v
	}
	return "Content-Type, Authorization"
}

// corsEnabled reports whether the whitelist is non-empty. A nil receiver returns
// false: contract_test enumerates routes on a zero Server, so Register must work
// on a Server with no CORS wired.
func (c *cors) enabled() bool {
	return c != nil && len(c.origins) > 0
}
