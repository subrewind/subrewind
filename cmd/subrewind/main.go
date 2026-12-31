// SPDX-License-Identifier: AGPL-3.0-only

// subrewind server entry point: serve (default), migrate, reset-password.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/config"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/settings"
	infauth "github.com/subrewind/subrewind/internal/infrastructure/auth"
	inflang "github.com/subrewind/subrewind/internal/infrastructure/language/en"
	ls "github.com/subrewind/subrewind/internal/infrastructure/languageservice"
	inflog "github.com/subrewind/subrewind/internal/infrastructure/logging"
	infmedia "github.com/subrewind/subrewind/internal/infrastructure/media"
	"github.com/subrewind/subrewind/internal/infrastructure/platform"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
	infsub "github.com/subrewind/subrewind/internal/infrastructure/subtitle"
	inftts "github.com/subrewind/subrewind/internal/infrastructure/tts"
	httpx "github.com/subrewind/subrewind/internal/interfaces/http"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			if err := runMigrate(); err != nil {
				fmt.Fprintln(os.Stderr, "migrate:", err)
				os.Exit(1)
			}
			return
		case "reset-password":
			if err := runResetPassword(os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
				fmt.Fprintln(os.Stderr, "reset-password:", err)
				os.Exit(1)
			}
			return
		case "serve":
		default:
			fmt.Fprintln(os.Stderr, "usage: subrewind [serve|migrate|reset-password <username>]")
			os.Exit(2)
		}
	}
	restart, err := runServe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		os.Exit(1)
	}
	if restart {
		// A staged restore is applied at the next startup, and that startup is
		// now: the process replaces its own image in place so the PID — the one
		// deploy.sh records and docker's restart policy watches — never changes.
		// Every component was stopped by runServe's defers before we got here.
		if err := syscall.Exec(os.Args[0], os.Args, os.Environ()); err != nil {
			fmt.Fprintln(os.Stderr, "serve: restart:", err)
			os.Exit(1)
		}
	}
}

func runMigrate() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	db, err := infsq.Open(filepath.Join(cfg.DataDir, "subrewind.db"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return infsq.Migrate(db)
}

// runServe starts the server and blocks until it is asked to stop. The
// restart result is true when a restore was staged and the process should
// replace itself to apply it (see main); every other exit path reports false.
func runServe() (restart bool, err error) {
	cfg, err := config.Load()
	if err != nil {
		return false, err
	}

	// The deployment's fallback URLs for tts.url / language.url (the container
	// stack sets them to its sibling services). Injected before anything can
	// read settings, so no request ever sees a half-configured server.
	settings.SetDeployDefaults(cfg.TTSURL, cfg.LanguageURL)

	logger, logClose, err := setupLogger(cfg)
	if err != nil {
		return false, err
	}
	defer logClose()

	for _, sub := range []string{"", "secrets", "logs"} {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, sub), 0o755); err != nil {
			return false, err
		}
	}

	// A staged restore is applied before the database is opened: the swap is a
	// rename of the file, which only works while nothing holds it. A failure
	// here that survives the automatic rollback refuses startup — booting into
	// an empty database would silently look like data loss.
	dbPath := filepath.Join(cfg.DataDir, "subrewind.db")
	backupStore := infsq.NewBackupStore(dbPath)
	backupStore.SetLogger(logger)
	if err := backupStore.Apply(cfg.DataDir); err != nil {
		logger.Error("pending restore could not be applied", "err", err)
		return false, err
	}

	db, err := infsq.Open(dbPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = db.Close() }()
	if err := infsq.Migrate(db); err != nil {
		return false, err
	}

	// The language service (Python + spaCy subprocess) must not block startup: when it fails
	// to come up, grammar endpoints answer 503, and the lemma processor falls back to its
	// exception list (en/fallback-1), which degrades lemma search to exact matching.
	langSvc := ls.NewManager(cfg.LanguageServicePython, findLanguageServiceScript(), logger)
	startCtx, startCancel := context.WithTimeout(context.Background(), ls.DefaultStartTimeout)
	if err := langSvc.Start(startCtx); err != nil {
		logger.Warn("language service unavailable; grammar parsing will answer 503 and lemma search degrades to exact",
			"python", cfg.LanguageServicePython, "err", err)
	} else {
		logger.Info("language service started", "identity", langSvc.Identity())
	}
	startCancel()
	defer langSvc.Stop()

	// The English lemma processor is registered process-wide. With spaCy up it
	// identifies as en/spacy-<version>; when the language service failed to start
	// it degrades to the exception list (en/fallback-1) and lemma search falls
	// back to exact matching — search must not become unavailable because the
	// subprocess is down.
	registry := language.NewRegistry()
	registry.Register(inflang.NewWithService(langSvc))
	language.SetDefaultRegistry(registry)

	secret, err := infauth.LoadOrCreateSecret(cfg.DataDir)
	if err != nil {
		return false, err
	}

	repos := &application.Repos{
		Users:      infsq.NewUserRepository(db),
		Dirs:       infsq.NewMediaDirectoryRepository(db),
		Videos:     infsq.NewVideoRepository(db),
		Candidates: infsq.NewSubtitleCandidateRepository(db),
		Sets:       infsq.NewSubtitleSetRepository(db),
		Cues:       infsq.NewCueRepository(db),
		Jobs:       infsq.NewJobRepository(db),
		Settings:   infsq.NewSettingsRepository(db),
		Searcher:   infsq.NewSearcher(db),
		Themes:     infsq.NewThemeRepository(db),
		// Online videos: without these two NewApp leaves App.Capture /
		// App.Online nil and every online endpoint answers 500. Adapters is
		// also what lets search build the external link of an online hit.
		Online:   infsq.NewOnlineRepository(db),
		Adapters: platform.Adapters,
		Tx:       infsq.NewTxManager(db),
	}
	app := application.NewApp(
		repos,
		infmedia.NewFFProbe(cfg.FFprobe, 30*time.Second),
		infmedia.NewFFmpeg(cfg.FFmpeg),
		infsub.NewParser(),
		infsub.NewDetector(),
		infauth.NewArgon2Hasher(),
		infauth.NewJWTIssuer(secret),
		domain.RealClock(),
		identity.TokenPolicy{TTL: cfg.TokenTTL, RenewAfter: cfg.TokenRenewAfter},
		cfg.ScanConcurrency,
	)
	app.SetLogger(logger)
	// Grammar parsing has two paths: the built-in subprocess above, and a
	// per-user external service (settings key language.url) that the use case
	// selects on every request. The external client needs no Start: it holds no
	// process, only an http.Client, so one line says it is wired. A configured
	// external service is never used for the lemma index — the subprocess above
	// remains the only lemma source.
	remoteLang := ls.NewRemoteManager()
	remoteLang.SetLogger(logger)
	logger.Info("external language service support enabled (settings key language.url)")
	app.SetGrammar(langSvc, remoteLang)
	app.SetTTS(inftts.NewFileCache(filepath.Join(cfg.DataDir, "tts-cache"), logger))
	// The directory picker: starting points are the well-known media folders of
	// the account the server runs as (~/Movies, ~/Downloads …) and /Volumes,
	// with existence decided per request so nothing here can block on an
	// unmounted volume. SUBREWIND_BROWSABLE_ROOTS confines the picker when the
	// deployment wants it (the container image sets /media); unset on bare
	// metal, where media may sit anywhere.
	app.SetFsBrowse(application.DefaultBrowseCandidates(), cfg.BrowsableRoots)

	// HLS window sessions live under <DataDir>/streams (the previous run's
	// leftovers are cleared at startup); hardware acceleration comes from
	// configuration, which already rejects unknown values.
	hwAccel, _ := infmedia.ParseHardwareAcceleration(cfg.HardwareAcceleration)
	if err := app.SetPlayback(filepath.Join(cfg.DataDir, "streams"),
		infmedia.NewStreamer(cfg.FFmpeg, hwAccel, cfg.HWAccelDevice).WithProbe(cfg.FFprobe),
		cfg.StreamIdleTimeout, cfg.StreamMaxSessions, cfg.StreamReadAheadSec); err != nil {
		return false, err
	}
	defer app.StreamSessions.Close()

	app.Worker.SetRunner(app.Runner)
	app.Worker.SetLogger(logger)
	app.Scheduler.SetLogger(logger)

	// Startup recovery: jobs left running or queued by a previous process become
	// interrupted, then go straight back to the queue with their scope intact.
	// Every stage resumes by construction (reindex reads pending sets,
	// lemmatize reads cues without lemmas, scan is idempotent), so the re-run
	// continues where it stopped instead of starting over.
	if n, err := app.Jobs.MarkInterruptedAtStartup(context.Background()); err != nil {
		logger.Warn("mark interrupted jobs failed", "err", err)
	} else if n > 0 {
		logger.Info("interrupted jobs marked", "count", n)
	}
	if n, err := app.Jobs.RequeueInterruptedAtStartup(context.Background()); err != nil {
		logger.Warn("requeue interrupted jobs failed", "err", err)
	} else if n > 0 {
		logger.Info("interrupted jobs re-queued", "count", n)
	}

	app.Worker.Start()
	defer app.Worker.Stop()
	app.Scheduler.Start()
	defer app.Scheduler.Stop()

	// With auth off every request runs as the built-in admin, so the row has to
	// exist before the first request arrives. With auth on nothing is seeded:
	// POST /users creating the first account is contract behavior and a
	// pre-existing row would turn it into a 409.
	var adminID int64
	if !cfg.AuthEnabled {
		admin, err := app.Users.EnsureAdmin(context.Background())
		if err != nil {
			return false, err
		}
		adminID = admin.ID
		logger.Info("built-in admin ready", "id", admin.ID, "username", admin.Username)
	}
	authn := httpx.NewAuthenticator(app, cfg.CookieSecure, cfg.TrustedProxies, adminID)
	server := httpx.NewServer(app, authn, cfg.CORSOrigins)
	server.SetLogger(logger)
	// The extension package is optional: a missing file only means
	// GET /extension/download answers 404, never a startup failure.
	server.SetExtensionPath(cfg.ExtensionPath)
	// Static hosting of the web client is opt-in (the container image sets it;
	// dev serves the client under Vite). Unlike the extension package, a
	// configured but unusable directory fails startup: the deployment would
	// otherwise look up while serving the API only.
	if cfg.WebDir != "" {
		if err := server.SetWebDir(cfg.WebDir); err != nil {
			return false, err
		}
	}
	// Backup / restore: the SQLite store is both exporter and restorer; the
	// self-restart request below is what applies a staged restore. The applier
	// ran at the top of runServe, before the database was opened.
	app.SetBackup(backupStore, backupStore, cfg.DataDir, cfg.BackupMaxBytes)
	restartCh := make(chan struct{}, 1)
	server.SetBackupLimits(cfg.BackupMaxBytes, func() {
		select {
		case restartCh <- struct{}{}:
		default:
		}
	})

	mux := chi.NewRouter()
	server.Register(mux)

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.LogRequests(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Graceful shutdown: SIGINT/SIGTERM stops accepting connections, then drains in-flight
	// requests (10s cap). A staged restore takes the same path — the handler has
	// already written its 202, Shutdown drains it, and runServe returns restart=true
	// so main replaces the process image. Serve returns as soon as the listener closes,
	// so we also wait for Shutdown to finish (11s cap) or runServe returns mid-drain.
	// The language service subprocess is stopped by the deferred langSvc.Stop().
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return false, err
	}
	shutdownDone := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		select {
		case <-sig:
			logger.Info("shutting down: stop accepting new connections")
		case <-restartCh:
			restart = true
			logger.Info("restore staged: restarting to apply it")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			logger.Warn("graceful shutdown incomplete", "err", err)
		}
		close(shutdownDone)
	}()

	authState := "off"
	if cfg.AuthEnabled {
		authState = "on"
	}
	attrs := []any{"addr", cfg.Addr, "dataDir", cfg.DataDir, "auth", authState}
	// The two fallbacks are visible on the settings page, but a stack operator
	// reading the container log wants to see right away what the server was
	// pointed at. Only logged when set, so the bare-metal default log is
	// unchanged.
	if cfg.TTSURL != "" || cfg.LanguageURL != "" {
		attrs = append(attrs, "ttsURL", cfg.TTSURL, "languageURL", cfg.LanguageURL)
	}
	logger.Info("subrewind listening", attrs...)
	if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		return false, err
	}
	select {
	case <-shutdownDone:
	case <-time.After(11 * time.Second):
		logger.Warn("shutdown wait timed out")
	}
	return restart, nil
}

// logRetentionDays is how many days of log files are kept: today and the six
// before it. A week is long enough to compare "it worked on Tuesday" against
// today's failure and short enough that a server left running cannot fill the
// disk.
const logRetentionDays = 7

// setupLogger builds the logger: level from SUBREWIND_LOG_LEVEL (config.Load
// has already rejected anything but the four names, so the switch cannot fall
// through), and an empty SUBREWIND_LOG_FILE means text on stdout while a
// non-empty one appends JSON to that file — one file per day, the older ones
// deleted at startup.
func setupLogger(cfg *config.Config) (*slog.Logger, func(), error) {
	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	noop := func() {}
	if cfg.LogFile == "" {
		h := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})
		return slog.New(h), noop, nil
	}
	w, err := inflog.NewDailyWriter(cfg.LogFile, logRetentionDays)
	if err != nil {
		return nil, noop, err
	}
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})
	return slog.New(h), func() { _ = w.Close() }, nil
}

// findLanguageServiceScript locates server.py next to the executable first (deployments ship
// the script with the binary), falling back to the source-relative path used in dev.
func findLanguageServiceScript() string {
	const rel = "internal/languageservice/server.py"
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "server.py")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	if _, err := os.Stat(rel); err == nil {
		abs, _ := filepath.Abs(rel)
		return abs
	}
	return rel
}
