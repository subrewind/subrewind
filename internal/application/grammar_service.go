// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/grammar"
)

// ErrLanguageServiceUnavailable signals the language service is down (failed to
// start or crashed); the grammar parse endpoint maps it to 503.
var ErrLanguageServiceUnavailable = errors.New("language service unavailable")

// GrammarParser is the execution port for grammar parsing (production
// implementation: *languageservice.Manager). The application layer does not
// import infrastructure and calls through this port instead.
type GrammarParser interface {
	Available() bool
	Parse(ctx context.Context, sentence string) (*grammar.ParseResult, error)
}

// GrammarService is the grammar parsing use case: validate input, call the
// language service, and translate unavailability into an explicit error code.
type GrammarService struct {
	parser GrammarParser
}

// NewGrammarService builds the service. A nil parser means "this wiring has no
// language service": Parse reports unavailability on every call.
func NewGrammarService(parser GrammarParser) *GrammarService {
	return &GrammarService{parser: parser}
}

// Available reports whether grammar parsing works right now (language service
// ready).
func (s *GrammarService) Available() bool {
	return s.parser != nil && s.parser.Available()
}

// Parse parses one English sentence: 1–500 characters after trimming (counted
// in runes, matching the language service's len()-based limit). An unavailable
// language service yields ErrLanguageServiceUnavailable. Any other error from
// the service (crashed process, inconsistent response) is passed through
// unchanged — those are internal faults, not the user's mistake.
func (s *GrammarService) Parse(ctx domain.Context, sentence string) (*grammar.ParseResult, error) {
	sentence = strings.TrimSpace(sentence)
	if !grammar.ValidSentence(sentence) {
		return nil, domain.ErrInvalid
	}
	if !s.Available() {
		return nil, ErrLanguageServiceUnavailable
	}
	return s.parser.Parse(ctx, sentence)
}
