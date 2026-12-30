// SPDX-License-Identifier: AGPL-3.0-only

package languageservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain/grammar"
	"github.com/subrewind/subrewind/internal/logutil"
)

// maxParseResponseBytes caps a decoded /parse body for both the subprocess and
// the remote path, so the two can never drift apart: a 500-character sentence
// is a few KB of JSON, so anything larger means the responder is not the
// language service.
const maxParseResponseBytes = 8 << 20

// upstreamDetailLimit caps the upstream body snippet kept for an error message,
// so an HTML error page does not inflate the error.
const upstreamDetailLimit = 512

// RemoteManager talks to an external language service (settings key
// language.url) over HTTP. It holds no process and no state: the base URL is a
// per-user setting, so it is a parameter of every call rather than a field, and
// one instance serves every user.
//
// It deliberately does NOT implement en.LemmaService (no Identity, no
// Lemmatize): the lemma index records which processor built it and compares
// that against the process-wide processor, which a per-user service could never
// satisfy. Leaving the methods out makes that misuse a compile error instead of
// a stale index.
type RemoteManager struct {
	httpClient *http.Client
	logger     *slog.Logger
}

// NewRemoteManager builds the manager with the upstream timeout shared with
// the subprocess client. The logger is left nil (no request log) until
// SetLogger; a nil logger is the test default.
func NewRemoteManager() *RemoteManager {
	return &RemoteManager{httpClient: &http.Client{Timeout: grammar.UpstreamTimeout}}
}

// SetLogger injects the logger for the per-request upstream record; nil disables it.
func (m *RemoteManager) SetLogger(l *slog.Logger) { m.logger = l }

// SetClientTimeoutForTest shortens the upstream deadline (60s in production),
// so tests can exercise the timeout path without waiting a minute. The timeout
// still comes from http.Client.Timeout, which is the production shape; tests
// only.
func (m *RemoteManager) SetClientTimeoutForTest(d time.Duration) {
	m.httpClient.Timeout = d
}

// ParseRemote asks the external service at baseURL to parse one English
// sentence. baseURL is the normalized language.url (no trailing slash, see
// settings.NormalizeLanguageURL); the request goes to <baseURL>/parse with the
// same body and the same response contract as the built-in subprocess.
// sentence must already have passed grammar.ValidSentence.
//
// Error classification, which the interface layer turns into 502 / 504:
//   - *grammar.UpstreamError: non-2xx (with a bounded body snippet), or a 2xx
//     whose body is not a parse result or violates the contract
//     (validateParseResult, shared with the subprocess path)
//   - *grammar.UpstreamUnreachableError: the service could not be reached or
//     the response broke off; a timeout inside it is distinguishable through
//     net.Error.Timeout() or context.DeadlineExceeded
//
// Errors are returned, never swallowed into a fallback: a misconfigured
// language.url must surface, not silently parse with the subprocess.
//
// Every call emits one Info record of the exchange with the external service:
// the target URL (credentials redacted), the status (0 when nothing answered),
// the elapsed time and the token count, or the error class — timeout /
// unreachable / upstream status — with the cause. The request body is not
// logged here (the access log carries it); what this line adds is the network
// fact of the exchange, which no other record has.
func (m *RemoteManager) ParseRemote(ctx context.Context, baseURL, sentence string) (*grammar.ParseResult, error) {
	body, err := json.Marshal(parseReq{Sentence: sentence})
	if err != nil {
		return nil, err
	}
	url := baseURL + "/parse"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		// An unparsable baseURL (settings validation admits only http(s) with a
		// host, so this is a corrupted row): unreachable rather than internal —
		// the fix is in the settings, not the server.
		err = &grammar.UpstreamUnreachableError{Err: err}
		m.logExchange(ctx, url, 0, 0, 0, err)
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := m.httpClient.Do(req)
	if err != nil {
		err = &grammar.UpstreamUnreachableError{Err: err}
		m.logExchange(ctx, url, 0, time.Since(start), 0, err)
		return nil, err
	}
	// The elapsed time is read at the moment the record is written, not when
	// the response head arrived: what an operator asks is how long the exchange
	// took, and a language service that answers in 100 ms and then streams its
	// body for two seconds took two seconds.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, upstreamDetailLimit))
		err = &grammar.UpstreamError{
			StatusCode: resp.StatusCode,
			Detail:     strings.TrimSpace(string(snippet)),
		}
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, err)
		return nil, err
	}
	var out grammar.ParseResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxParseResponseBytes)).Decode(&out); err != nil {
		// A 2xx that is not JSON is not "the service is down" (it answered), so
		// it is an upstream error carrying the status it claimed.
		err = &grammar.UpstreamError{StatusCode: resp.StatusCode, Detail: "response is not a JSON parse result"}
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, err)
		return nil, err
	}
	if err := validateParseResult(&out); err != nil {
		err = &grammar.UpstreamError{StatusCode: resp.StatusCode, Detail: err.Error()}
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, err)
		return nil, err
	}
	m.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(out.Tokens), nil)
	return &out, nil
}

// logExchange records one request to the external language service at Info.
// A failure stays Info rather than Warn: writeError carries the severity of the
// answer (Warn for a 502/504) and this line is the exchange itself — a 502 the
// user can act on is a normal outcome of a wrong language.url, not a server
// fault. The error class is what an operator greps for: "timeout" and
// "unreachable" both answer 502/504 but point at different fixes (the service
// is slow vs the URL is wrong).
func (m *RemoteManager) logExchange(ctx context.Context, url string, status int, elapsed time.Duration, count int, err error) {
	if m.logger == nil {
		return
	}
	attrs := []any{
		"url", logutil.RedactURL(url),
		"status", status,
		"elapsedMs", logutil.Millis(elapsed),
		"count", count,
	}
	if err != nil {
		attrs = append(attrs, "outcome", classifyUpstreamError(err), "err", err)
		m.logger.InfoContext(ctx, "language service exchange failed", attrs...)
		return
	}
	m.logger.InfoContext(ctx, "language service exchange", attrs...)
}

// classifyUpstreamError names the failure class of a ParseRemote error for the
// log: timeout (the service did not answer in time; 504), unreachable (nothing
// answered: refused, DNS, broken response; 502) or upstream status (it answered
// something it should not have; 502). It must agree with the interface layer's
// mapping in isLanguageUpstreamTimeout, which applies the same timeout test.
//
// The spellings match the subprocess's (see Manager.logExchange): a value with
// a space in it would be quoted in a text log and miss a plain grep.
func classifyUpstreamError(err error) string {
	var ue *grammar.UpstreamError
	if errors.As(err, &ue) {
		return outcomeUpstreamStatus
	}
	var uu *grammar.UpstreamUnreachableError
	if errors.As(err, &uu) {
		var ne net.Error
		if (errors.As(uu.Err, &ne) && ne.Timeout()) || errors.Is(uu.Err, context.DeadlineExceeded) {
			return outcomeTimeout
		}
		return outcomeUnreachable
	}
	return "error"
}
