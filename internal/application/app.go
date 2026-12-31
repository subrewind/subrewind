// SPDX-License-Identifier: AGPL-3.0-only

// Package application organizes use cases (commands/queries), transaction
// boundaries and job orchestration.
package application

import (
	"log/slog"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/backup"
	"github.com/subrewind/subrewind/internal/domain/identity"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/online"
	"github.com/subrewind/subrewind/internal/domain/search"
	"github.com/subrewind/subrewind/internal/domain/settings"
	"github.com/subrewind/subrewind/internal/domain/theme"
	domaintts "github.com/subrewind/subrewind/internal/domain/tts"
)

// App is the application-layer facade aggregating the use-case services and the
// infrastructure ports the job runner needs; cmd/subrewind does the wiring. The
// interfaces layer reaches business logic only through the use-case fields
// below, never the repositories directly.
type App struct {
	Users     *IdentityService
	Dirs      *DirectoryService
	Jobs      *JobService
	Videos    *VideoService
	Subtitles *SubtitleService
	Cues      *CueService
	Search    *SearchService
	Settings  *SettingsService
	Themes    *ThemeService
	System    *SystemService
	Runner    *JobRunner
	Worker    *Worker
	Scheduler *RescanScheduler
	Stream    *StreamService
	VTT       *VTTService
	// Playback is the play-ticket use case, built in NewApp because the original
	// tier needs no ffmpeg. StreamSessions manages HLS window sessions and is
	// injected by SetPlayback; left nil, the session file endpoints answer 500.
	Playback       *PlaybackService
	StreamSessions *StreamSessions
	// Grammar is the grammar parsing use case (POS tags + dependency tree). The
	// built-in language service is a process-level resource and is not built in
	// NewApp: wiring injects it via SetGrammar, together with the client for a
	// user's external service (language.url). Left nil, the parse endpoint
	// answers 503.
	Grammar *GrammarService
	// TTS is the speech synthesis use case (proxy to the user-configured
	// OpenAI-compatible service plus an audio cache under the data directory).
	// It is likewise not built in NewApp: wiring injects it via SetTTS. Left
	// nil, the speak endpoint answers 422 tts_not_configured.
	TTS *TTSService
	// Capture is the online-video subtitle capture use case and Online the
	// online-video list / delete use case. Both are built in NewApp only when
	// Repos.Online is non-nil: left nil they mean the capability is not
	// assembled (no online repository in this wiring), and the interface layer
	// must answer accordingly rather than dereference them.
	Capture *CaptureService
	Online  *OnlineService
	// Fs is the directory picker (browsable roots + one listing) for the
	// add-directory page. Built only through SetFsBrowse, because the starting
	// points to probe and the boundary (SUBREWIND_BROWSABLE_ROOTS) are wiring
	// decisions; left nil the picker endpoints answer 422 unsupported.
	Fs *FsBrowseService
	// Backup is the backup / restore use case. Built only through SetBackup:
	// the exporter and restorer are the SQLite store (infrastructure), the
	// data directory and the upload limit are wiring decisions. Left nil the
	// backup endpoints answer 422 unsupported.
	Backup *BackupService

	// Repos aggregates repositories. The interfaces layer never touches it (it
	// goes through the use-case fields above); the runner stages use it
	// directly, and tests use it to seed data and assert.
	// Prober/Extractor/Parser/Detector are the infrastructure ports of the
	// runner stages; the application layer never imports infrastructure, so
	// wiring supplies the production implementations.
	Repos     *Repos
	Prober    library.Prober
	Extractor indexing.SubtitleExtractor
	Parser    indexing.SubtitleParser
	Detector  indexing.EncodingDetector

	// ScanConcurrency is the ffprobe concurrency, i.e. the worker pool size of
	// the scan stage's probe phase.
	ScanConcurrency int
	clock           domain.Clock
	logger          *slog.Logger
}

// SetLogger injects the logger (at wiring time, before Start). An already built
// TTS service is updated too: SetTTS and SetLogger may run in either order, so
// both assign it and whichever comes last takes effect. Capture is optional
// like TTS (built only with Repos.Online) and logs the lemma catch-up failures
// of a stored capture through it. Grammar keeps no logger of its own (see
// GrammarService).
func (a *App) SetLogger(l *slog.Logger) {
	a.logger = l
	a.Users.SetLogger(l)
	a.Jobs.SetLogger(l)
	if a.TTS != nil {
		a.TTS.logger = l
	}
	if a.Capture != nil {
		a.Capture.SetLogger(l)
	}
}

// SetGrammar injects the grammar parsing use case. parser is the built-in
// language service (started by wiring; the lemma processor shares the same
// subprocess). remote is the client for a user's external service (settings
// key language.url); nil means the setting is ignored and only the built-in
// path exists. The settings source is the app's own SettingsService, so the
// per-user URL is read on every parse. Call during wiring; without it
// app.Grammar stays nil and the parse endpoint returns 503.
func (a *App) SetGrammar(parser GrammarParser, remote RemoteGrammarParser) {
	a.Grammar = NewGrammarService(parser, remote, a.Settings)
}

// SetTTS injects the speech synthesis use case; cache is the audio cache (nil =
// no caching), its directory chosen by wiring. Call during wiring; without it
// app.TTS stays nil and the speak endpoint returns 422 tts_not_configured.
func (a *App) SetTTS(cache domaintts.Cache) {
	a.TTS = NewTTSService(a.Settings, cache, a.logger)
}

// SetFsBrowse injects the directory picker; candidates are the well-known
// locations probed on this server (cmd passes DefaultBrowseCandidates(), tests
// their own temporary directories) and roots is SUBREWIND_BROWSABLE_ROOTS
// (non-empty confines the picker to those directories, empty leaves it
// unconfined). Call during wiring; without it app.Fs stays nil and the picker
// endpoints answer 422 unsupported.
func (a *App) SetFsBrowse(candidates []library.BrowseCandidate, roots []string) {
	a.Fs = NewFsBrowseService(a.Repos.Dirs, candidates, roots)
}

// SetBackup injects the backup / restore use case: exporter and restorer are
// the database store (one object in production), dataDir is where the restore
// working directory and the rollback copy live, maxBytes bounds an upload (0
// = the interface layer's default). The "is a job running" check reads the
// job repository across every owner, since a restore replaces every owner's
// data. Call during wiring; without it app.Backup stays nil and the backup
// endpoints answer 422 unsupported.
func (a *App) SetBackup(exporter backup.Exporter, restorer backup.Restorer, dataDir string, maxBytes int64) {
	a.Backup = NewBackupService(exporter, restorer, dataDir, maxBytes, a.anyJobActive, a.clock)
	if a.logger != nil {
		a.Backup.SetLogger(a.logger)
	}
}

// anyJobActive reports whether any owner has a queued or running job.
func (a *App) anyJobActive(ctx domain.Context) (bool, error) {
	n, err := a.Repos.Jobs.CountActiveAcrossOwners(ctx)
	return n > 0, err
}

// SetPlayback wires the HLS window sessions: session root directory, the ffmpeg
// session port, and the session parameters. It also injects them into the play
// ticket use case. Call during wiring; without it only the original tier can be
// issued and the tiers that need a session return an internal error.
func (a *App) SetPlayback(root string, streamer library.Streamer, idleTimeout time.Duration, maxSessions, readAheadSec int) error {
	sessions, err := NewStreamSessions(root, streamer, idleTimeout, maxSessions, readAheadSec)
	if err != nil {
		return err
	}
	sessions.SetLogger(a.logger)
	a.StreamSessions = sessions
	a.Playback.sessions = sessions
	return nil
}

// Repos aggregates repositories. Fields are domain repository interfaces;
// implementations are injected at wiring (cmd/subrewind), so the application
// layer never imports infrastructure.
//
// Tx is the transaction port (domain.TxManager), injected the same way. Use
// cases with multi-step writes (making a set the sole default, PATCH settings)
// draw their transaction boundary with it, so it must be non-nil. A nil Tx
// panics on first use on purpose: incomplete wiring should surface immediately
// rather than silently falling back to no transaction, which would strip
// multi-repository writes of atomicity.
type Repos struct {
	Users      identity.UserRepository
	Dirs       library.MediaDirectoryRepository
	Videos     library.VideoRepository
	Candidates library.SubtitleCandidateRepository
	Sets       library.SubtitleSetRepository
	Cues       indexing.CueRepository
	Jobs       indexing.JobRepository
	Settings   settings.SettingsRepository
	Searcher   search.Searcher
	// Themes is the theme repository; nil means this wiring ships no theme
	// capability (ThemeService methods return ErrUnsupported).
	Themes theme.Repository
	// Online is the online-video repository; nil means this wiring ships no
	// online-video capability (App.Capture and App.Online stay nil).
	Online online.VideoRepository
	// Adapters is the platform registry (recognises playback page URLs, builds
	// them back with a time position); nil means no online hit gets a URL and
	// no page URL is ever recognised.
	Adapters PlatformRegistry
	Tx       domain.TxManager
}

// PlatformRegistry is the platform lookup the application layer needs: it
// recognises a playback page URL (returning the Ref and the platform name) and
// hands out an adapter by platform name. The infrastructure registry
// (platform.Registry) satisfies it; the application layer never imports
// infrastructure, so the interface is declared here.
type PlatformRegistry interface {
	Parse(pageURL string) (online.Ref, string, bool)
	Get(platform string) (online.Adapter, bool)
}

// NewApp wires the application layer. prober/extractor/parser/detector are the
// runner's infrastructure ports; scanConcurrency caps the ffprobe pool (values
// below 1 fall back to 4). tokens carries the token TTL and renewal interval
// from configuration.
func NewApp(repos *Repos, prober library.Prober, extractor indexing.SubtitleExtractor,
	parser indexing.SubtitleParser, detector indexing.EncodingDetector,
	hasher identity.PasswordHasher, issuer identity.TokenIssuer, clock domain.Clock,
	tokens identity.TokenPolicy, scanConcurrency int) *App {

	if scanConcurrency < 1 {
		scanConcurrency = 4
	}
	app := &App{
		Repos:           repos,
		Prober:          prober,
		Extractor:       extractor,
		Parser:          parser,
		Detector:        detector,
		ScanConcurrency: scanConcurrency,
		clock:           clock,
	}
	app.Users = NewIdentityService(repos.Users, hasher, issuer, clock, tokens)
	app.Dirs = NewDirectoryService(repos.Dirs, clock)
	app.Settings = NewSettingsService(repos.Settings, clock, repos.Tx)
	app.Themes = NewThemeService(repos.Themes)
	// Preset themes are seeded for new users after bootstrap. With Repos.Themes
	// nil, Seed returns ErrUnsupported while the hook still attaches (it only
	// logs a warning), so wiring needs no extra branch for this optional
	// capability.
	app.Users.SetAfterBootstrap(app.Themes.Seed)
	// The runner is built before JobService: JobService drives it through the
	// jobCanceller port (wake on create, cancel a running job). Worker depends
	// only on the job repository, so this order has no cycle.
	app.Worker = NewWorker(repos.Jobs)
	app.Jobs = NewJobService(repos.Jobs, clock, app.Worker)
	app.Scheduler = NewRescanScheduler(repos.Settings, app.Jobs, repos.Users, clock)
	// A successful settings write makes the scheduler recompute immediately
	// ("restart the interval from the moment the setting changed").
	app.Settings.SetOnChange(app.Scheduler.Wake)
	app.System = NewSystemService(repos.Users, repos.Settings, repos.Cues)
	app.Runner = NewJobRunner(app)
	app.Videos = NewVideoService(repos.Videos)
	app.Subtitles = NewSubtitleService(repos.Sets, repos.Candidates, repos.Videos, clock, repos.Tx, app.Jobs)
	app.Cues = NewCueService(repos.Cues, repos.Sets)
	app.Search = NewSearchService(repos.Searcher, app.Settings, repos.Adapters)
	app.Stream = NewStreamService(repos.Videos)
	app.VTT = NewVTTService(repos.Cues, repos.Sets, repos.Videos)
	// The play ticket can issue the original tier right away (no ffmpeg); the
	// window sessions are injected by SetPlayback.
	app.Playback = NewPlaybackService(repos.Videos, nil)
	// Online videos are an optional capability: without Repos.Online the use
	// cases are not built (nil), and the interface layer must check for nil
	// rather than wire routes that would dereference them. Capture shares the
	// wiring's subtitle parser and the JobService built above (lemma catch-up
	// after a capture).
	if repos.Online != nil {
		app.Capture = NewCaptureService(repos.Online, repos.Sets, repos.Cues, repos.Tx,
			repos.Adapters, parser, app.Jobs, clock)
		app.Online = NewOnlineService(repos.Online, repos.Sets, repos.Adapters)
	}
	return app
}
