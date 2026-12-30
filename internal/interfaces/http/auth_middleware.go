// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
)

type ctxKey string

const ownerKey ctxKey = "owner"

// Authenticator is the authentication + CSRF middleware. Tokens arrive over two
// channels, Bearer header and cookie; cookie-channel writes are additionally
// checked against Sec-Fetch-Site / Origin.
type Authenticator struct {
	app            *application.App
	cookieSecure   string
	trustedProxies []*net.IPNet
	logger         *slog.Logger
	// ownerID is the built-in admin every request is attributed to when auth is
	// off. 0 means auth is on and the token flow below runs unchanged. User IDs
	// start at 1, so 0 can never be a real owner — the same sentinel
	// currentOwner returns for an unauthenticated request.
	ownerID int64

	// beforeRenewHook exists only for tests and is always nil in production (one
	// nil check of overhead). Its reason for existing: "a logout-everywhere runs
	// between the token passing verification and the renewal" is a race window
	// that cannot otherwise be reproduced deterministically, and renewal inside
	// that window must be a rejection — see
	// TestLogoutBetweenVerifyAndRenewBlocksRenewal. Never assign it during wiring.
	beforeRenewHook func(userID int64)

	// writeError answers a rejected request in the contract Error body. It is
	// Server.writeError, injected by Server.Register: the middleware rejects on
	// its own (before any handler runs) and has no Server at hand, while the
	// error→status mapping must stay single-sourced. A nil writeError (the
	// Authenticator mounted without a Server) falls back to the shared mapping
	// with no request context to log.
	writeError func(w http.ResponseWriter, r *http.Request, err error)
}

// NewAuthenticator takes cookieSecure as auto/true/false and trustedProxies as a
// CIDR list (invalid CIDRs are silently ignored), and ownerID: 0 turns the
// token flow on, a non-zero ID is the built-in admin every request runs as.
func NewAuthenticator(app *application.App, cookieSecure string, trustedProxies []string, ownerID int64) *Authenticator {
	a := &Authenticator{app: app, cookieSecure: cookieSecure, ownerID: ownerID}
	for _, cidr := range trustedProxies {
		if _, ipnet, err := net.ParseCIDR(cidr); err == nil {
			a.trustedProxies = append(a.trustedProxies, ipnet)
		}
	}
	return a
}

// setLogger is called by Server.SetLogger; the middleware itself never logs (its
// rejections are all 4xx), so this only exists to keep the fallback writeError
// in step with the Server's logger.
func (a *Authenticator) setLogger(l *slog.Logger) {
	a.logger = l
}

// reject writes err for r. With a Server-injected writeError that is the
// single-sourced mapping; without one (Authenticator used standalone) the same
// mapping runs with no logger.
func (a *Authenticator) reject(w http.ResponseWriter, r *http.Request, err error) {
	if a.writeError != nil {
		a.writeError(w, r, err)
		return
	}
	(&Server{logger: a.logger}).writeError(w, r, err)
}

// Public returns optional-auth middleware: requests without a token pass with
// owner=0, requests with one resolve the owner. Used by endpoints such as
// system-info whose owner-scoped fields degrade based on authentication. With
// auth off it is equivalent to Required: both inject the built-in admin.
func (a *Authenticator) Public() func(http.Handler) http.Handler {
	return a.middleware(true)
}

// Required returns mandatory-auth middleware: a missing token is a 401. With
// auth off it is equivalent to Public: both inject the built-in admin.
func (a *Authenticator) Required() func(http.Handler) http.Handler {
	return a.middleware(false)
}

// middleware builds the auth middleware; for the meaning of public see Public.
func (a *Authenticator) middleware(public bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Auth off: every request runs as the built-in admin, no matter
			// what token or cookie it carries. The pass-through sits before
			// token parsing on purpose: a browser still holding an expired
			// sr_token cookie or a stale Bearer must not be locked out by it.
			// CSRF, token verification, renewal and cookie writes are all
			// skipped. The cookie is deliberately left in place: clearing it
			// is the logout endpoint's job, not a side effect of a pass-through.
			if a.ownerID != 0 {
				next.ServeHTTP(w, r.WithContext(withOwner(r.Context(), a.ownerID)))
				return
			}
			var token string
			var viaCookie bool
			if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
				token = strings.TrimPrefix(h, "Bearer ")
			} else if c, err := r.Cookie("sr_token"); err == nil {
				token = c.Value
				viaCookie = true
			}
			if token == "" {
				if public {
					next.ServeHTTP(w, r)
					return
				}
				a.reject(w, r, domain.ErrUnauthorized)
				return
			}
			userID, issuedAt, err := a.resolveUser(r, token)
			if err != nil {
				// A public endpoint carrying an invalid or revoked token is treated as
				// having no token (owner=0), not as 401. Browsers keep sending the old
				// cookie to auth-free endpoints such as system-info (the login page needs
				// its userBootstrapped flag to decide signup vs login); blocking those
				// endpoints once the token expires would lock the login page shut — a lockout
				// the user cannot fix from where they are.
				if public {
					next.ServeHTTP(w, r)
					return
				}
				a.reject(w, r, err)
				return
			}
			// Cookie-channel writes get a CSRF check.
			// It must run before renewal: otherwise a rejected request would still have
			// caused the response to carry a fresh token.
			if viaCookie && !public && isWriteMethod(r.Method) {
				if !a.csrfOK(r) {
					a.reject(w, r, domain.ErrForbidden)
					return
				}
			}
			if hook := a.beforeRenewHook; hook != nil { // tests only; see the field comment
				hook(userID)
			}
			// Renewal: once the token is old enough for the renewal interval and still
			// valid, the replacement is returned via a response header. On the cookie
			// channel page scripts cannot read the token, so the server swaps the cookie
			// as well. A renewal failure does not affect this request: the old token is
			// still valid and the next request retries.
			if renewed, _, rerr := a.app.Users.RenewToken(r.Context(), userID, issuedAt); rerr == nil && renewed != "" {
				w.Header().Set(TokenRenewedHeader, renewed)
				if viaCookie {
					a.SetTokenCookie(w, r, renewed)
				}
			}
			ctx := r.Context()
			next.ServeHTTP(w, r.WithContext(withOwner(ctx, userID)))
		})
	}
}

func isWriteMethod(m string) bool {
	switch m {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// csrfOK checks Sec-Fetch-Site: same-origin (falling back to comparing Origin
// with Host).
func (a *Authenticator) csrfOK(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
		return sfs == "same-origin" || sfs == "same-site" || sfs == "none"
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	host := r.Host
	originHost := extractHost(origin)
	return originHost != "" && strings.EqualFold(originHost, host)
}

func extractHost(origin string) string {
	_, host, _ := strings.Cut(origin, "://")
	if h, _, ok := strings.Cut(host, "/"); ok {
		return h
	}
	return host
}

// TokenRenewedHeader carries the renewed token; clients receiving it must
// replace the token they stored. Same-origin deployments read it with no extra
// configuration; a future cross-origin setup must add it to
// Access-Control-Expose-Headers.
const TokenRenewedHeader = "X-SubRewind-Token"

// resolveUser exchanges the token for a user ID (checking the revocation
// watermark) and also returns the token's issue time so renewal can decide
// whether to rotate. Only the ID escapes: renewal re-reads the user by ID and the
// interfaces layer needs no full user object.
func (a *Authenticator) resolveUser(r *http.Request, token string) (userID int64, issuedAt time.Time, err error) {
	u, iat, realErr := a.app.Users.VerifyToken(r.Context(), token)
	if realErr != nil {
		return 0, time.Time{}, realErr
	}
	return u.ID, iat, nil
}

// SetTokenCookie writes the token cookie: HttpOnly + SameSite=Strict, Secure per
// configuration. ClearTokenCookie reuses the same attribute set.
func (a *Authenticator) SetTokenCookie(w http.ResponseWriter, r *http.Request, token string) {
	secure := a.cookieSecure == "true"
	if a.cookieSecure == "auto" {
		secure = a.isTLS(r)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "sr_token",
		Value:    token,
		Path:     "/api",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearTokenCookie invalidates the token cookie (logout).
func (a *Authenticator) ClearTokenCookie(w http.ResponseWriter, r *http.Request) {
	secure := a.cookieSecure == "true"
	if a.cookieSecure == "auto" {
		secure = a.isTLS(r)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "sr_token",
		Value:    "",
		Path:     "/api",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

// isTLS reports whether the request arrived over TLS. Behind a trusted proxy it
// reads X-Forwarded-Proto.
func (a *Authenticator) isTLS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !a.isTrustedProxy(stripPort(r.RemoteAddr)) {
		return false
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// isTrustedProxy reports whether addr (an IP without port) is one of the
// configured trusted proxies, i.e. whether the forwarding headers on a request
// it sent may be believed. An unparsable address is never trusted.
func (a *Authenticator) isTrustedProxy(addr string) bool {
	ip := net.ParseIP(addr)
	if ip == nil {
		return false
	}
	for _, ipnet := range a.trustedProxies {
		if ipnet.Contains(ip) {
			return true
		}
	}
	return false
}

func stripPort(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

func withOwner(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, ownerKey, id)
}

// currentOwner reads the owner from the request context, 0 when unauthenticated.
func currentOwner(r *http.Request) int64 {
	if v, ok := r.Context().Value(ownerKey).(int64); ok {
		return v
	}
	return 0
}
