// SPDX-License-Identifier: AGPL-3.0-only

// Package application organizes use cases (commands/queries) and transaction
// boundaries.
package application

import (
	"log/slog"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	"github.com/subrewind/subrewind/internal/domain/settings"
	"github.com/subrewind/subrewind/internal/domain/theme"
	domaintts "github.com/subrewind/subrewind/internal/domain/tts"
)

// App is the application-layer facade aggregating the use-case services and
// repository ports; cmd/subrewind does the wiring. The interfaces layer reaches
// business logic only through the use-case fields below, never the repositories
// directly.
type App struct {
	Users    *IdentityService
	Settings *SettingsService
	Themes   *ThemeService
	System   *SystemService
	// Grammar is the grammar parsing use case (POS tags + dependency tree). The
	// language service is a process-level resource and is not built in NewApp:
	// wiring injects it via SetGrammar. Left nil, the parse endpoint answers 503.
	Grammar *GrammarService
	// TTS is the speech synthesis use case (proxy to the user-configured
	// OpenAI-compatible service plus an audio cache under the data directory).
	// It is likewise not built in NewApp: wiring injects it via SetTTS. Left
	// nil, the speak endpoint answers 422 tts_not_configured.
	TTS *TTSService

	// Repos aggregates repositories. The interfaces layer never touches it (it
	// goes through the use-case fields above); tests use it to seed data and
	// assert.
	Repos  *Repos
	logger *slog.Logger
}

// Repos aggregates repositories. Fields are domain repository interfaces;
// implementations are injected at wiring (cmd/subrewind), so the application
// layer never imports infrastructure.
//
// Tx is the transaction port (domain.TxManager), injected the same way. Use
// cases with multi-step writes (PATCH settings) draw their transaction boundary
// with it, so it must be non-nil. A nil Tx panics on first use on purpose:
// incomplete wiring should surface immediately rather than silently falling
// back to no transaction, which would strip multi-repository writes of
// atomicity.
type Repos struct {
	Users    identity.UserRepository
	Settings settings.SettingsRepository
	// Themes is the theme repository; nil means this wiring ships no theme
	// capability (ThemeService methods return ErrUnsupported).
	Themes theme.Repository
	Tx     domain.TxManager
}

// NewApp wires the application layer. clock stamps the use cases that need
// timestamps (settings writes, token issue times); tokens carries the token TTL
// and renewal interval from configuration.
func NewApp(repos *Repos, hasher identity.PasswordHasher, issuer identity.TokenIssuer,
	clock domain.Clock, tokens identity.TokenPolicy) *App {
	app := &App{Repos: repos}
	app.Users = NewIdentityService(repos.Users, hasher, issuer, clock, tokens)
	app.Settings = NewSettingsService(repos.Settings, clock, repos.Tx)
	app.Themes = NewThemeService(repos.Themes)
	// Preset themes are seeded for new users after bootstrap. With Repos.Themes
	// nil, Seed returns ErrUnsupported while the hook still attaches (it only
	// logs a warning), so wiring needs no extra branch for this optional
	// capability.
	app.Users.SetAfterBootstrap(app.Themes.Seed)
	app.System = NewSystemService(repos.Users)
	return app
}

// SetLogger injects the logger (at wiring time, before Start). An already built
// TTS service is updated too: SetTTS and SetLogger may run in either order, so
// both assign it and whichever comes last takes effect.
func (a *App) SetLogger(l *slog.Logger) {
	a.logger = l
	a.Users.SetLogger(l)
	if a.TTS != nil {
		a.TTS.logger = l
	}
}

// SetGrammar injects the grammar parsing use case (the language service itself
// is started by wiring). Call during wiring; without it app.Grammar stays nil
// and the parse endpoint returns 503.
func (a *App) SetGrammar(parser GrammarParser) {
	a.Grammar = NewGrammarService(parser)
}

// SetTTS injects the speech synthesis use case; cache is the audio cache (nil =
// no caching), its directory chosen by wiring. Call during wiring; without it
// app.TTS stays nil and the speak endpoint returns 422 tts_not_configured.
func (a *App) SetTTS(cache domaintts.Cache) {
	a.TTS = NewTTSService(a.Settings, cache, a.logger)
}
