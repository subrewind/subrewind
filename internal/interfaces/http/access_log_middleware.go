// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/logutil"
)

// requestIDHeader carries the id the access log assigns to a request back to
// the caller, so a user reporting "this call failed" can quote it.
const requestIDHeader = "X-Request-Id"

// maxLoggedBodyBytes caps how much of a request / response body reaches the
// access log. The log is meant to answer "what was sent and what came back",
// which a 64 KiB prefix of a JSON body does; holding multi-megabyte payloads
// (a capture upload) in memory per request to copy them into the log does not.
// A truncated body is flagged, never silently shortened — and the handler still
// receives the whole body (see snapshotRequestBody).
const maxLoggedBodyBytes = 64 << 10

// redactedHeaders are the header names whose value never reaches the log. They
// carry credentials (bearer tokens, session cookies, CSRF tokens, the renewed
// token); every other header is logged in full, because in development the
// question is as often "which header was missing" as "what did the body say".
var redactedHeaders = map[string]bool{
	"authorization":       true,
	"cookie":              true,
	"proxy-authorization": true,
	"set-cookie":          true,
	"x-api-key":           true,
	"x-auth-token":        true,
	"x-csrf-token":        true,
	"x-subrewind-token":   true,
	"x-xsrf-token":        true,
}

// sensitiveBodyKeys are the JSON field names whose value is replaced before a
// body reaches the log. Bodies are logged in full otherwise, so without this
// every login would write the password and the issued JWT into a file that
// stays on disk for a week. The names stay visible — "the request carried no
// password field" is a different problem from "the password was wrong".
var sensitiveBodyKeys = map[string]bool{
	"accesstoken":     true,
	"api_key":         true,
	"apikey":          true,
	"currentpassword": true,
	"newpassword":     true,
	"password":        true,
	"refreshtoken":    true,
	"secret":          true,
	"token":           true,
}

// LogRequests wraps next with the access log; see logRequests for what is
// logged at which level. It is applied by the caller outside the chi router
// (cmd), so it covers the whole mux exactly as a net/http middleware would.
func (s *Server) LogRequests(next http.Handler) http.Handler { return s.logRequests(next) }

// logRequests is the access log: one Info line per business request, carrying
// the whole exchange — method, path, query, client address, request headers,
// request body, response status, response headers, response body and the
// elapsed time. Credentials are replaced, in headers and in bodies alike (see
// redactedHeaders, sensitiveBodyKeys).
//
// One line per request at every status, including 2xx: the line is the only
// record of what the server answered, and a 2xx at Debug would make every
// successful call invisible at the default level — which is exactly the call an
// operator is asked about. The cause of a failure is not repeated here;
// writeError / recoverPanics log it with the request id that ties the lines
// together.
//
// Media data endpoints (the original file stream, the HLS session files, the
// extension package, the web client's hashed static assets) are not logged at
// all and are not wrapped: an HLS player fetches a segment every few seconds
// and a page load dozens of chunks, so their volume would bury the business
// calls, and their bodies are video / binary. The speech endpoint is a business
// call whose body is audio — it is logged, without the body. A failure inside
// any of them still reaches writeError / recoverPanics.
//
// The line is written from a defer, so a request whose handler gave up on the
// connection (http.ErrAbortHandler, re-panicked by recoverPanics) is still
// recorded — flagged aborted, since no status was ever sent.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		r = r.WithContext(withRequestID(r.Context(), id))
		w.Header().Set(requestIDHeader, id)

		if isMediaPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// A binary upload body is handed to the handler untouched: the
		// snapshot would read up to the cap into memory for a prefix no one
		// can read, and the handler streams the body to disk itself.
		var reqBody []byte
		var reqTruncated, reqFailed, reqOmitted bool
		if isBinaryRequestBodyPath(r.Method, r.URL.Path) {
			reqOmitted = true
		} else {
			reqBody, reqTruncated, reqFailed = snapshotRequestBody(r)
		}
		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
			capture:        !isBinaryResponsePath(r.Method, r.URL.Path),
		}
		start := time.Now()
		served := false
		defer func() {
			s.logAccess(r, rec, id, reqBody, reqTruncated, reqFailed, reqOmitted, start, served)
		}()
		next.ServeHTTP(rec, r)
		served = true
	})
}

// logAccess writes the access line. It runs in a defer, so it must not panic:
// every value it touches was captured before the handler ran or is guarded by
// the recorder itself.
func (s *Server) logAccess(r *http.Request, rec *statusRecorder, id string, reqBody []byte, reqTruncated, reqFailed, reqOmitted bool, start time.Time, served bool) {
	attrs := []any{
		"requestId", id,
		"method", r.Method,
		"path", r.URL.Path,
		"query", logutil.RedactQuery(r.URL.RawQuery),
		"remote", s.clientIP(r),
		"reqHeaders", logHeaders(r.Header),
		"reqBody", redactBody(reqBody),
		"status", rec.status,
		"respHeaders", logHeaders(rec.sentHeader()),
		"respBody", redactBody(rec.body.Bytes()),
		"elapsedMs", logutil.Millis(time.Since(start)),
	}
	if reqTruncated {
		attrs = append(attrs, "reqBodyTruncated", true)
	}
	if reqFailed {
		attrs = append(attrs, "reqBodyError", true)
	}
	if reqOmitted {
		attrs = append(attrs, "reqBodyOmitted", true)
	}
	if rec.truncated {
		attrs = append(attrs, "respBodyTruncated", true)
	}
	if !served {
		attrs = append(attrs, "aborted", true)
	}
	s.errorLogger().InfoContext(r.Context(), "http", attrs...)
}

// isMediaPath reports whether p addresses media data rather than a business
// operation: the original file stream, the three HLS session files, the
// extension package (a zip, like the others a binary body no log line can
// describe — both the API download and the copy the web client ships under
// /downloads) and the web client's hashed static assets (one page load fetches
// dozens; their volume would bury the business calls, and a file server's
// failures are not diagnosable from a log line anyway). POST /videos/{id}/play
// is a business call — it issues a ticket and answers JSON — and stays in the
// log, as does the page document itself (one line per navigation).
func isMediaPath(p string) bool {
	if p == "/api/v1/extension/download" {
		return true
	}
	if strings.HasPrefix(p, "/assets/") {
		return true
	}
	if strings.HasPrefix(p, "/downloads/") {
		return true
	}
	if !strings.HasPrefix(p, "/api/v1/videos/") {
		return false
	}
	if strings.HasSuffix(p, "/stream") {
		return true
	}
	if !strings.Contains(p, "/play/") {
		return false
	}
	return strings.HasSuffix(p, "/index.m3u8") ||
		strings.HasSuffix(p, "/init.mp4") ||
		strings.HasSuffix(p, ".m4s")
}

// isBinaryResponsePath reports whether a request answers with a body no log
// line can describe although the call itself is a business operation. The
// speech endpoint's answer is WAV audio and the backup export's is a zip;
// their status, headers and timing belong in the log, 64 KiB of PCM or
// archive bytes do not. The restore's answer is JSON and stays in the log
// whole, so the backup path is only binary on GET.
func isBinaryResponsePath(method, p string) bool {
	return p == "/api/v1/tts/speech" || (p == backupPath && method == http.MethodGet)
}

// backupPath is the export / restore endpoint.
const backupPath = "/api/v1/backup"

// isBinaryRequestBodyPath reports whether a request carries a body the log
// must not even snapshot: the restore upload is a zip of the whole database,
// binary and possibly gigabytes. The line is still written — a restore is
// exactly the operation an operator wants on record — with the body omitted
// and flagged so.
func isBinaryRequestBodyPath(method, p string) bool {
	return p == backupPath && method == http.MethodPut
}

// snapshotRequestBody reads the request body for the access log and hands it
// back to the handler intact: every byte that was read is replayed ahead of
// whatever is left of the original body, so a handler still sees the complete
// stream — including the byte past the limit, which is what makes a truncated
// log prefix different from a truncated request.
//
// Returns the logged prefix, whether it was cut short, and whether reading the
// body failed (the client went away mid-body; the handler's own read then sees
// the bytes that did arrive and a clean EOF, which is why the line says so).
func snapshotRequestBody(r *http.Request) (logged []byte, truncated, failed bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, false, false
	}
	read, err := io.ReadAll(io.LimitReader(r.Body, maxLoggedBodyBytes+1))
	logged = read
	truncated = len(read) > maxLoggedBodyBytes
	if truncated {
		logged = read[:maxLoggedBodyBytes]
	}
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(read), r.Body))
	return logged, truncated, err != nil
}

// redactBody renders a body for a log record with the value of every sensitive
// JSON field replaced. A body that is not JSON (subtitle text, an upload) is
// logged as it is — the point of the line is to show what was sent, and the
// fields worth hiding are the ones a JSON body carries.
//
// The re-encoded JSON has its keys sorted, which is the price of walking it;
// the record is for reading, not for replaying.
func redactBody(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return string(b)
	}
	redactJSONValue(v)
	out, err := json.Marshal(v)
	if err != nil {
		return string(b)
	}
	return string(out)
}

// redactJSONValue replaces the value of every sensitive key in v, in place, at
// any depth.
func redactJSONValue(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if sensitiveBodyKeys[strings.ToLower(k)] {
				t[k] = "[redacted]"
				continue
			}
			redactJSONValue(val)
		}
	case []any:
		for _, item := range t {
			redactJSONValue(item)
		}
	}
}

// logHeaders renders headers for a log record: multi-valued headers are joined
// with ", " (the same form http.Header.Write uses) and the value of a
// credential header becomes "[redacted]" — the name stays, so "the request had
// no Authorization header at all" remains distinguishable from "it had one".
func logHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for name, values := range h {
		if redactedHeaders[strings.ToLower(name)] {
			out[name] = "[redacted]"
			continue
		}
		out[name] = strings.Join(values, ", ")
	}
	return out
}

// requestIDKey is the context key of the access log's request id.
type requestIDKey struct{}

// newRequestID returns a 16 hex character id. crypto/rand.Read documents no
// error path on the platforms this runs on; the clock stands in rather than
// dropping the id the whole log is correlated by.
func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

func withRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// requestIDOf returns the id the access log assigned to the request behind
// ctx, or "" when ctx did not come through logRequests (unit tests calling
// writeError directly).
func requestIDOf(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// clientIP is the caller's address for the log. Only a request arriving from a
// configured trusted proxy has its X-Forwarded-For believed, and even then only
// the part of the chain that proxy did not write itself: the list is walked
// from the right, every trusted hop is skipped, and the first address that is
// not a trusted proxy is the client. Reading the leftmost entry instead would
// log whatever the client put in the header.
func (s *Server) clientIP(r *http.Request) string {
	remote := stripPort(r.RemoteAddr)
	if s.auth == nil || !s.auth.isTrustedProxy(remote) {
		return remote
	}
	for _, line := range r.Header.Values("X-Forwarded-For") {
		parts := strings.Split(line, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ip := strings.TrimSpace(parts[i])
			if net.ParseIP(ip) == nil || s.auth.isTrustedProxy(ip) {
				continue
			}
			return ip
		}
	}
	return remote
}

// statusRecorder captures what a handler answered — the status, the headers as
// they were sent and a bounded prefix of the body — so the access log can
// report the response. Everything is passed through untouched.
type statusRecorder struct {
	http.ResponseWriter
	status    int
	capture   bool // false = record status and headers only (a binary response body)
	body      bytes.Buffer
	truncated bool
	sent      http.Header
}

// WriteHeader records the first status a handler writes: a second
// WriteHeader is a no-op for net/http ("superfluous response.WriteHeader"), so
// the first one is the status the client actually got. The header map is
// snapshotted here, because what the client received is the map as it was at
// this moment, not as it looks when the log line is written.
func (r *statusRecorder) WriteHeader(status int) {
	if r.sent == nil {
		r.status = status
		r.sent = r.ResponseWriter.Header().Clone()
	}
	r.ResponseWriter.WriteHeader(status)
}

// Write captures the body prefix and passes the bytes through. A handler that
// writes a body without calling WriteHeader has answered 200, which is what
// net/http sends — the header snapshot is taken here for that case.
func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.sent == nil {
		r.sent = r.ResponseWriter.Header().Clone()
	}
	if r.capture && !r.truncated {
		if room := maxLoggedBodyBytes - r.body.Len(); len(b) > room {
			r.body.Write(b[:room])
			r.truncated = true
		} else {
			r.body.Write(b)
		}
	}
	return r.ResponseWriter.Write(b)
}

// sentHeader returns the headers as they were sent; nil when the handler wrote
// nothing at all, which logHeaders renders as an empty map.
func (r *statusRecorder) sentHeader() http.Header { return r.sent }

// Flush and Unwrap keep the optional interfaces net/http and chi look for: a
// streaming handler's Flush must reach the real writer, and ResponseController
// needs Unwrap to find Hijacker / FlushError / CloseNotify beneath.
func (r *statusRecorder) Flush() {
	if r.sent == nil {
		r.sent = r.ResponseWriter.Header().Clone()
	}
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
