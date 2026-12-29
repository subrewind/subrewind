// SPDX-License-Identifier: AGPL-3.0-only

package languageservice

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain/grammar"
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
}

// NewRemoteManager builds the manager with the upstream timeout shared with
// the subprocess client.
func NewRemoteManager() *RemoteManager {
	return &RemoteManager{httpClient: &http.Client{Timeout: grammar.UpstreamTimeout}}
}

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
func (m *RemoteManager) ParseRemote(ctx context.Context, baseURL, sentence string) (*grammar.ParseResult, error) {
	body, err := json.Marshal(parseReq{Sentence: sentence})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/parse", bytes.NewReader(body))
	if err != nil {
		// An unparsable baseURL (settings validation admits only http(s) with a
		// host, so this is a corrupted row): unreachable rather than internal —
		// the fix is in the settings, not the server.
		return nil, &grammar.UpstreamUnreachableError{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, &grammar.UpstreamUnreachableError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, upstreamDetailLimit))
		return nil, &grammar.UpstreamError{
			StatusCode: resp.StatusCode,
			Detail:     strings.TrimSpace(string(snippet)),
		}
	}
	var out grammar.ParseResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxParseResponseBytes)).Decode(&out); err != nil {
		// A 2xx that is not JSON is not "the service is down" (it answered), so
		// it is an upstream error carrying the status it claimed.
		return nil, &grammar.UpstreamError{StatusCode: resp.StatusCode, Detail: "response is not a JSON parse result"}
	}
	if err := validateParseResult(&out); err != nil {
		return nil, &grammar.UpstreamError{StatusCode: resp.StatusCode, Detail: err.Error()}
	}
	return &out, nil
}
