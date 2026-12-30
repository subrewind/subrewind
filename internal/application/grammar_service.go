// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/grammar"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// ErrLanguageServiceUnavailable signals the built-in language service is down
// (failed to start or crashed); the grammar parse endpoint maps it to 503. The
// scope is deliberately the subprocess only — an external service configured
// through language.url that cannot be reached is an upstream error (502/504),
// because "restart the server" does not fix it and the client must not suggest
// that.
var ErrLanguageServiceUnavailable = errors.New("language service unavailable")

// GrammarParser is the execution port for grammar parsing by the built-in
// subprocess (production implementation: *languageservice.Manager). The
// application layer does not import infrastructure and calls through this port
// instead.
type GrammarParser interface {
	Available() bool
	Parse(ctx context.Context, sentence string) (*grammar.ParseResult, error)
}

// RemoteGrammarParser is the execution port for grammar parsing by the user's
// external language service (production implementation:
// *languageservice.RemoteManager). The base URL travels with every call because
// it is a per-user setting; the port is separate from GrammarParser on purpose,
// so the external service can never stand in for the subprocess on the lemma
// path (which needs an Identity to compare against the index).
type RemoteGrammarParser interface {
	ParseRemote(ctx context.Context, baseURL, sentence string) (*grammar.ParseResult, error)
}

// grammarSettings is the settings-reading capability the use case needs
// (production implementation: *SettingsService). Only LoadMap: the parse path
// reads, it never writes.
type grammarSettings interface {
	LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error)
}

// GrammarService is the grammar parsing use case: validate input, then parse
// through the user's external language service when language.url is set and
// through the built-in subprocess otherwise.
//
// The two paths are not symmetric in how they fail, and that is the point:
//   - language.url set: its errors are returned as-is (502/504 upstream). No
//     silent fallback to the subprocess — a wrong URL must surface, otherwise
//     the user believes the external service is in use while it is not.
//   - language.url empty: exactly the behaviour before the setting existed
//     (subprocess down → ErrLanguageServiceUnavailable, 503).
//
// The use case keeps no log of its own: a parse is one HTTP request, and the
// access log already records what was sent and what came back (the sentence
// included), the language service client records the exchange with the upstream
// (which service answered, its status, how long it took), and writeError
// records the cause of a failure. A record here could only repeat those three.
type GrammarService struct {
	parser GrammarParser
	remote RemoteGrammarParser
	cfg    grammarSettings
}

// NewGrammarService builds the service. A nil parser means "this wiring has no
// built-in language service": with language.url empty, Parse reports
// unavailability on every call. A nil remote or a nil cfg means the external
// path is not wired: the setting is then ignored and only the subprocess is
// used (the pre-setting behaviour, used by tests of the local path).
func NewGrammarService(parser GrammarParser, remote RemoteGrammarParser, cfg grammarSettings) *GrammarService {
	return &GrammarService{parser: parser, remote: remote, cfg: cfg}
}

// Parse parses one English sentence for the owner: 1–500 characters after
// trimming (counted in runes, matching the language service's len()-based
// limit). The settings are read on every request, so a change of language.url
// takes effect with the next parse. An unavailable built-in service yields
// ErrLanguageServiceUnavailable (only on the empty-url path). Errors from the
// external service (*grammar.UpstreamError, *grammar.UpstreamUnreachableError)
// are returned unchanged for the interface layer to map; other errors from the
// subprocess (crashed process, inconsistent response) are passed through too —
// those are internal faults, not the user's mistake.
func (s *GrammarService) Parse(ctx domain.Context, owner domain.OwnerID, sentence string) (*grammar.ParseResult, error) {
	sentence = strings.TrimSpace(sentence)
	if !grammar.ValidSentence(sentence) {
		return nil, domain.ErrInvalid
	}
	// The external path needs both a remote parser and a settings source;
	// without either, language.url cannot be read and the setting is inert.
	if s.remote != nil && s.cfg != nil {
		url, err := s.languageURL(ctx, owner)
		if err != nil {
			return nil, err
		}
		if url != "" {
			return s.remote.ParseRemote(ctx, url, sentence)
		}
	}
	if !s.localAvailable() {
		return nil, ErrLanguageServiceUnavailable
	}
	return s.parser.Parse(ctx, sentence)
}

// localAvailable reports whether the built-in subprocess can parse.
func (s *GrammarService) localAvailable() bool {
	return s.parser != nil && s.parser.Available()
}

// languageURL reads and normalizes language.url for the owner. LoadMap already
// returns settings.Defaults for unset keys, so the empty default needs no
// fallback here. The URL is normalized so the stored trailing slash (accepted
// by validation) never yields "<url>//parse".
func (s *GrammarService) languageURL(ctx domain.Context, owner domain.OwnerID) (string, error) {
	m, err := s.cfg.LoadMap(ctx, owner)
	if err != nil {
		return "", err
	}
	return settings.NormalizeLanguageURL(m[string(settings.KeyLanguageURL)]), nil
}
