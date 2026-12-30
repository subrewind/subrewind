// SPDX-License-Identifier: AGPL-3.0-only

// Package languageservice manages the English language service (a Python
// subprocess driven over HTTP) used for lemmatization and grammar parsing.
// Failure to start the subprocess does not block server startup: the processor
// falls back to pass-through lemmatization and the parse endpoint degrades to
// 503.
package languageservice

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/subrewind/subrewind/internal/domain/grammar"
	"github.com/subrewind/subrewind/internal/logutil"
)

// DefaultStartTimeout bounds how long Start waits for the subprocess to become
// ready, including model loading.
const DefaultStartTimeout = 30 * time.Second

// maxRestarts caps relaunches after runtime crashes so a broken setup cannot
// spin forever.
const maxRestarts = 3

// restartBackoff is the base interval for crash relaunch backoff; attempt n
// sleeps base × 2^(n-1). Tests may shorten it.
var restartBackoff = 2 * time.Second

// startTimeout bounds the wait for the ready line; tests may shorten it
// (defaults to DefaultStartTimeout).
var startTimeout = DefaultStartTimeout

// Health is the service's self-reported language, model and instance identity,
// taken from the ready line the subprocess writes to stdout.
type Health struct {
	Language string `json:"language"`
	Model    string `json:"model"`
	Identity string `json:"identity"`
}

// readyLine mirrors the JSON readiness event the subprocess writes to stdout.
type readyLine struct {
	Event    string `json:"event"`
	Port     int    `json:"port"`
	Language string `json:"language"`
	Model    string `json:"model"`
	Identity string `json:"identity"`
}

// Manager owns the language service subprocess, one instance per server process.
type Manager struct {
	python     string // interpreter path (SUBREWIND_LANGUAGESERVICE_PYTHON, default python3)
	scriptPath string // absolute path to server.py
	httpClient *http.Client
	logger     *slog.Logger

	mu          sync.Mutex
	cmd         *exec.Cmd
	port        int
	health      Health
	available   bool
	startErr    error         // first-start failure; idempotence gate, never retried
	restarts    int           // crash relaunch count; drives both backoff and the budget
	processDone chan struct{} // closed when the subprocess exits (crash detection)
	stopped     bool
}

// NewManager takes the interpreter path and the path to
// internal/languageservice/server.py.
func NewManager(python, scriptPath string, logger *slog.Logger) *Manager {
	return &Manager{
		python:     python,
		scriptPath: scriptPath,
		httpClient: &http.Client{Timeout: 60 * time.Second},
		logger:     logger,
	}
}

// Start launches the language service and waits synchronously for the ready
// line or the timeout (default 30s, including model loading). A nil return means
// the service is available. Errors are for logging only: the caller logs a
// warning and must not block server startup, since lemmatization degrades to
// pass-through and the parse endpoint to 503. Once a start attempt has failed,
// Start keeps returning that error without retrying; recovery requires a
// server restart. Runtime crashes are handled by watchProcess, which relaunches
// with exponential backoff up to maxRestarts times and stays degraded afterwards.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.available {
		return nil
	}
	if m.stopped {
		return errors.New("manager stopped")
	}
	if m.startErr != nil {
		return m.startErr
	}
	if err := m.launchLocked(ctx); err != nil {
		m.startErr = err
		m.available = false
		return err
	}
	m.available = true
	m.restarts = 0
	return nil
}

// launchLocked spawns the subprocess and waits for its ready line.
// The caller must hold m.mu.
func (m *Manager) launchLocked(ctx context.Context) error {
	cmd := exec.Command(m.python, m.scriptPath)
	cmd.Env = append(cmd.Environ(), "PYTHONUNBUFFERED=1")
	// stderr is captured into a bounded buffer instead of being inherited: logs
	// usually go to a file (SUBREWIND_LOG_FILE), so output inherited to the
	// terminal would never be seen. On start failure the tail is folded into the
	// error message.
	stderr := newTailBuffer(stderrTailLimit)
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", m.python, err)
	}

	type readyResult struct {
		line readyLine
		err  error
	}
	readyCh := make(chan readyResult, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 64*1024)
		for sc.Scan() {
			var line readyLine
			if err := json.Unmarshal(sc.Bytes(), &line); err == nil && line.Event == "ready" {
				readyCh <- readyResult{line: line}
				// Drain stdout so the pipe cannot fill and block the subprocess
				// (no further output is expected in practice).
				go func() {
					for sc.Scan() {
					}
				}()
				return
			}
		}
		// The subprocess exited before writing the ready line (typically a
		// missing spaCy install or model). At EOF sc.Err() is nil because a
		// normal close is not a read error, so err must not be wrapped blindly.
		if err := sc.Err(); err != nil {
			readyCh <- readyResult{err: fmt.Errorf("read stdout before ready line: %w", err)}
			return
		}
		readyCh <- readyResult{err: errors.New("stdout closed before ready line")}
	}()

	// ctx may be nil on the internal relaunch path; then it takes no part in the select.
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case res := <-readyCh:
		if res.err != nil {
			// Wait for the process first so the error carries its real exit status.
			state, _ := cmd.Process.Wait()
			return m.startFailure(res.err, state, stderr)
		}
		m.cmd = cmd
		m.port = res.line.Port
		m.health = Health{Language: res.line.Language, Model: res.line.Model, Identity: res.line.Identity}
		m.processDone = make(chan struct{})
		go func() {
			_, _ = cmd.Process.Wait()
			close(m.processDone)
		}()
		// Crash watch: on process exit mark unavailable and relaunch with backoff.
		go m.watchProcess()
		return nil
	case <-time.After(startTimeout):
		_ = cmd.Process.Kill()
		state, _ := cmd.Process.Wait()
		return m.startFailure(fmt.Errorf("languageservice start timed out after %s", startTimeout), state, stderr)
	case <-ctxDone:
		_ = cmd.Process.Kill()
		state, _ := cmd.Process.Wait()
		return m.startFailure(fmt.Errorf("languageservice start cancelled: %w", ctx.Err()), state, stderr)
	}
}

// startFailure merges the cause, the process exit status and the tail of
// stderr into one error. Missing dependencies (exit 1), signal kills (OOM or
// crash) and timeout kills are told apart by that status and the stderr tail.
func (m *Manager) startFailure(cause error, state *os.ProcessState, stderr *tailBuffer) error {
	msg := cause.Error()
	if state != nil {
		msg += " (" + state.String() + ")"
	}
	if tail := strings.TrimSpace(stderr.String()); tail != "" {
		msg += "; stderr: " + tail
	}
	return errors.New(msg)
}

// stderrTailLimit caps how many trailing stderr bytes are kept for start
// failure messages, so a chatty subprocess cannot exhaust memory.
const stderrTailLimit = 4 * 1024

// tailBuffer is a concurrency-safe io.Writer that retains only the last n bytes.
type tailBuffer struct {
	mu   sync.Mutex
	n    int
	data []byte
}

func newTailBuffer(n int) *tailBuffer { return &tailBuffer{n: n} }

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.n {
		b.data = append(b.data[:0], b.data[len(b.data)-b.n:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

// watchProcess detects subprocess exit, marks the service unavailable and
// relaunches with exponential backoff, at most maxRestarts times.
func (m *Manager) watchProcess() {
	done := func() chan struct{} {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.processDone
	}()
	if done == nil {
		return
	}
	<-done

	m.mu.Lock()
	if m.stopped || !m.available {
		m.mu.Unlock()
		return
	}
	m.available = false
	m.restarts++
	n := m.restarts
	m.mu.Unlock()

	if n > maxRestarts {
		m.logWarn("languageservice crashed, restart budget exhausted; staying degraded",
			"restarts", n-1)
		return
	}
	m.logWarn("languageservice crashed; restarting", "attempt", n)
	time.Sleep(time.Duration(1<<(n-1)) * restartBackoff)

	// Relaunch clears startErr, which only gates the very first start.
	m.mu.Lock()
	m.startErr = nil
	err := m.launchLocked(context.Background())
	if err != nil {
		m.startErr = err
		m.available = false
		m.mu.Unlock()
		m.logWarn("languageservice restart failed", "err", err)
		return
	}
	m.available = true
	m.mu.Unlock()
	m.logInfo("languageservice restarted", "identity", m.Identity())
}

// Identity returns the identity of the running language service, for example
// "en/spacy-x.y.z", or an empty string while the service is unavailable.
func (m *Manager) Identity() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available {
		return ""
	}
	return m.health.Identity
}

// Available reports whether the service is currently usable.
func (m *Manager) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.available
}

// lemmatizeReq is the JSON body sent to the /lemmatize endpoint.
type lemmatizeReq struct {
	Tokens []string `json:"tokens"`
}

// lemmatizeResp mirrors the /lemmatize response: one entry per request token,
// each holding that token's lemmas (one-to-many).
type lemmatizeResp struct {
	Lemmas [][]string `json:"lemmas"`
}

// Lemmatize lemmatizes a batch of tokens; the result is index-aligned with
// tokens. An unavailable service or a failed request yields an error, and the
// caller degrades (returns the tokens as-is). The exchange with the subprocess
// is logged at Info like the external one (see RemoteManager.ParseRemote): it
// is a separate process over HTTP, and a slow or failed lemma batch is visible
// nowhere else. The tokens are not logged — a batch can be thousands of entries.
func (m *Manager) Lemmatize(ctx context.Context, tokens []string) ([][]string, error) {
	m.mu.Lock()
	available, port := m.available, m.port
	m.mu.Unlock()
	if !available {
		return nil, errors.New("languageservice unavailable")
	}
	body, err := json.Marshal(lemmatizeReq{Tokens: tokens})
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/lemmatize", port)
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := m.httpClient.Do(req)
	if err != nil {
		m.markCrashed("lemmatize request failed", err)
		m.logExchange(ctx, url, 0, time.Since(start), len(tokens), outcomeUnreachable, err)
		return nil, err
	}
	// The elapsed time is read at the moment the record is written, not when
	// the response head arrived: a lemmatize batch is only done when its whole
	// body has been read.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("lemmatize: status %d", resp.StatusCode)
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(tokens), outcomeUpstreamStatus, err)
		return nil, err
	}
	var out lemmatizeResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<20)).Decode(&out); err != nil {
		m.markCrashed("lemmatize decode failed", err)
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(tokens), outcomeBadResponse, err)
		return nil, err
	}
	// Index alignment is the contract the processor relies on to map a lemma
	// back to its token; a misaligned batch must not be used.
	if len(out.Lemmas) != len(tokens) {
		err = fmt.Errorf("lemmatize: response length %d != request %d", len(out.Lemmas), len(tokens))
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(tokens), outcomeBadResponse, err)
		return nil, err
	}
	m.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(tokens), "", nil)
	return out.Lemmas, nil
}

// parseReq is the JSON body sent to the /parse endpoint.
type parseReq struct {
	Sentence string `json:"sentence"`
}

// Parse asks the language service to parse one English sentence into tokens and
// a dependency tree. sentence must already have passed grammar.ValidSentence.
// An unavailable service, a failed request or a malformed response yields an
// error, which callers translate into 503. The exchange is logged at Info; the
// use case (GrammarService.Parse) records the sentence, this records the port
// and the elapsed time of the subprocess call.
func (m *Manager) Parse(ctx context.Context, sentence string) (*grammar.ParseResult, error) {
	m.mu.Lock()
	available, port := m.available, m.port
	m.mu.Unlock()
	if !available {
		return nil, errors.New("languageservice unavailable")
	}
	body, err := json.Marshal(parseReq{Sentence: sentence})
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/parse", port)
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := m.httpClient.Do(req)
	if err != nil {
		m.markCrashed("parse request failed", err)
		m.logExchange(ctx, url, 0, time.Since(start), 0, outcomeUnreachable, err)
		return nil, err
	}
	// The elapsed time is read at the moment the record is written, not when
	// the response head arrived: the parse is only done once its body has been
	// read and checked.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("parse: status %d", resp.StatusCode)
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, outcomeUpstreamStatus, err)
		return nil, err
	}
	var out grammar.ParseResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxParseResponseBytes)).Decode(&out); err != nil {
		m.markCrashed("parse decode failed", err)
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, outcomeBadResponse, err)
		return nil, err
	}
	// Response sanity checks are shared with the remote (language.url) path: see
	// validateParseResult.
	if err := validateParseResult(&out); err != nil {
		m.logExchange(ctx, url, resp.StatusCode, time.Since(start), 0, outcomeBadResponse, err)
		return nil, err
	}
	m.logExchange(ctx, url, resp.StatusCode, time.Since(start), len(out.Tokens), "", nil)
	return &out, nil
}

// The failure classes an exchange record can carry, named so that one grep
// finds them on either path — the subprocess here and the external service in
// RemoteManager. The spellings are the same (outcomeUnreachable,
// outcomeUpstreamStatus); only outcomeBadResponse is the subprocess's own,
// because an external service answers with a parse result whose contract is
// checked by the same function and reported as an upstream status instead.
const (
	outcomeUnreachable    = "unreachable"
	outcomeUpstreamStatus = "upstream_status"
	outcomeBadResponse    = "bad_response"
	outcomeTimeout        = "timeout"
)

// logExchange records one request to the subprocess at Info: the URL (which
// carries the port, so a relaunch on a new port is visible), the status (0 when
// nothing answered), the elapsed time and the item count — tokens of a parse,
// or the request batch size of a lemmatize. A failure is Info for the same
// reason as RemoteManager.ParseRemote: markCrashed already warns with the
// cause when the subprocess is to blame, and this line is the exchange itself.
// The message name and the outcome field are the same as the external client's,
// so one grep finds every exchange with a language service whichever path took
// it — a subprocess that hangs must not be invisible to a search for
// outcome=unreachable.
func (m *Manager) logExchange(ctx context.Context, url string, status int, elapsed time.Duration, count int, outcome string, err error) {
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
		m.logger.InfoContext(ctx, "language service exchange failed", append(attrs, "outcome", outcome, "err", err)...)
		return
	}
	m.logger.InfoContext(ctx, "language service exchange", attrs...)
}

// validateParseResult enforces the parse contract on a decoded response, for
// both the built-in subprocess and an external service: at least one token,
// every token's i equal to its position and its head in range, at least one
// root whose head points at itself, one dependency edge per non-root token, and
// each edge agreeing with its dependent token's dep and head.
//
// The graph is a forest, not a tree. spaCy emits one ROOT per sentence, and the
// request (grammar.ValidSentence) caps characters but never limits the input to
// a single sentence, so "Dogs bark. Cats meow." legitimately yields two roots.
// server.py emits an edge for every token whose dep is not ROOT, so with r roots
// the edge count is n-r, and connectivity across trees is deliberately not
// checked: a root is the top of its own tree and nothing links it to another.
//
// The service and this process are separate programs, so this validation is the
// only guarantee of the contract; the frontend indexes tokens by these
// invariants and any violation would draw broken or out-of-range graphs. It is
// one function on purpose: two copies of the same invariants would drift, and
// the remote path must reject exactly what the local path rejects.
func validateParseResult(out *grammar.ParseResult) error {
	if len(out.Tokens) == 0 {
		return errors.New("parse: empty tokens")
	}
	n := len(out.Tokens)
	roots := 0
	for i := range out.Tokens {
		t := &out.Tokens[i]
		if t.I != i || t.Head < 0 || t.Head >= n {
			return fmt.Errorf("parse: token %d has inconsistent i/head (%d/%d)", i, t.I, t.Head)
		}
		if t.IsRoot {
			roots++
			// A root governs itself; a root pointing elsewhere would leave a cycle
			// or a token with no top, which the diagram cannot draw.
			if t.Head != t.I {
				return fmt.Errorf("parse: root %d has head %d, want itself", t.I, t.Head)
			}
		}
	}
	if roots == 0 {
		return errors.New("parse: no root token")
	}
	if want := n - roots; len(out.Dependencies) != want {
		return fmt.Errorf("parse: expected %d dependencies for %d tokens and %d roots, got %d", want, n, roots, len(out.Dependencies))
	}
	// Each non-root token contributes exactly one edge, and that edge must agree
	// with the token: same head and same label. A per-token seen flag catches
	// duplicates, which the edge count alone would let through: two edges into
	// one token and none into another still adds up to n-roots. An edge into a
	// root is caught by the head check, since d.From == d.To is already rejected
	// and a root's head is itself.
	seen := make([]bool, n)
	for _, d := range out.Dependencies {
		if d.From < 0 || d.From >= n || d.To < 0 || d.To >= n || d.From == d.To {
			return fmt.Errorf("parse: dependency %d->%d out of range", d.From, d.To)
		}
		if seen[d.To] {
			return fmt.Errorf("parse: token %d has two incoming dependency edges", d.To)
		}
		seen[d.To] = true
		t := &out.Tokens[d.To]
		if t.Dep != d.Label {
			return fmt.Errorf("parse: dependency label %q disagrees with token dep %q", d.Label, t.Dep)
		}
		if t.Head != d.From {
			return fmt.Errorf("parse: dependency %d->%d disagrees with token head %d", d.From, d.To, t.Head)
		}
	}
	return nil
}

// markCrashed flags the service unavailable after a failed request so that
// watchProcess relaunches it. It also kills the subprocess, which covers a
// hung process whose port no longer answers.
func (m *Manager) markCrashed(msg string, err error) {
	m.mu.Lock()
	if !m.available || m.stopped {
		m.mu.Unlock()
		return
	}
	m.available = false
	cmd := m.cmd
	m.mu.Unlock()
	m.logWarn("languageservice marked unavailable", "reason", msg, "err", err)
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// Stop terminates the subprocess idempotently: SIGTERM, then a 3s grace period,
// then SIGKILL. Afterwards the Manager stays unusable (stopped).
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cmd, done := m.cmd, m.processDone
	m.available = false
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		// The process may already be gone (crash path).
		_ = cmd.Process.Kill()
		return
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

func (m *Manager) logWarn(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Warn(msg, args...)
	}
}

func (m *Manager) logInfo(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Info(msg, args...)
	}
}
