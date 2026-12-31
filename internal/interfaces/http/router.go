// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
)

// Server aggregates all handlers and routing.
type Server struct {
	app      *application.App
	auth     *Authenticator
	cors     *cors // nil = cross-origin disabled (empty corsOrigins)
	docsHTML string
	router   chi.Router // for test injection
	// extensionPath is the browser extension package (zip) served by
	// GET /extension/download; empty = the endpoint answers 404. Injected at
	// wiring time with SetExtensionPath; the package is optional, so a missing
	// one never prevents startup.
	extensionPath string
	// webDir is the built web client's directory served at / (SUBREWIND_WEB_DIR
	// via SetWebDir); empty = hosting off and the web routes answer 404, so dev
	// under Vite and API-only deployments are unaffected. webCSP is the
	// Content-Security-Policy for index.html, with the inline script hashes
	// computed once at SetWebDir.
	webDir string
	webCSP string
	// logger records HTTP-layer events (500s, recovered panics, the access log);
	// nil discards them, see errorLogger.
	logger *slog.Logger
	// backupMaxBytes bounds a restore upload (SUBREWIND_BACKUP_MAX_BYTES; 0 =
	// DefaultBackupMaxBytes). restart is the process's self-restart request,
	// fired once after a restore has been staged and the 202 written; nil
	// (tests) leaves a staged restore waiting for the next restart. The use
	// case itself is app.Backup (SetBackup on the App).
	backupMaxBytes int64
	restart        func()
	restartMu      sync.Mutex
	restartRequested bool
}

// NewServer builds a Server. The OpenAPI contract is embedded into the binary by
// the api package and is not injected as a parameter. corsOrigins is the
// whitelist of web client origins allowed to call cross-origin
// (SUBREWIND_CORS_ORIGINS); empty disables CORS.
func NewServer(app *application.App, auth *Authenticator, corsOrigins []string) *Server {
	return &Server{app: app, auth: auth, cors: newCORS(corsOrigins)}
}

// SetLogger injects the logger for HTTP-layer events (at wiring time, before
// Serve). A nil or absent logger discards them, so tests and slim wiring stay
// silent without extra setup.
func (s *Server) SetLogger(l *slog.Logger) {
	s.logger = l
	if s.auth != nil {
		s.auth.setLogger(l)
	}
}

// SetExtensionPath injects the browser extension package path for
// GET /extension/download (at wiring time, before Register). An empty path, or
// one whose file is missing, is not an error: the endpoint simply answers 404.
func (s *Server) SetExtensionPath(path string) {
	s.extensionPath = path
}

// SetBackupLimits wires the restore upload limit (SUBREWIND_BACKUP_MAX_BYTES;
// 0 = DefaultBackupMaxBytes) and the self-restart request the handler fires
// once the 202 is out. The use case itself is injected with App.SetBackup.
func (s *Server) SetBackupLimits(maxBytes int64, restart func()) {
	s.backupMaxBytes = maxBytes
	s.restart = restart
}

// Register registers every route (all contract paths plus /api/docs and the
// web client's static routes).
//
// Register only orchestrates auth grouping and mounting. The route entries of
// each domain live in the mountXxx functions of the corresponding handler files
// (mountIdentity / mountLibrary / mountFs / mountJobs / mountVideos /
// mountSubtitles / mountCues / mountSearch / mountSettings / mountThemes /
// mountOnline / mountGrammar / mountTTS / mountBackup / mountExtension /
// mountWeb); new routes are added there, not here. Handlers that can fail are
// handlerFuncs mounted through s.wrap, which answers a returned error via
// writeError; only handlers that never fail (openapi.yaml, docs) are plain
// http.HandlerFuncs.
//
// The three auth surfaces are separate chi subrouters:
//   - root: fully anonymous (openapi.yaml, docs, the extension download);
//   - public: optional auth — no token passes, and a broken token also passes with
//     owner=0 (the login page must open). Only system-info uses it today; it
//     returns no owner-scoped fields. Contract security: [] means "not enforced";
//   - authed: mandatory auth. CSRF checks for cookie-channel writes happen inside
//     the middleware, decided by method.
//
// The CORS middleware, when enabled, sits outermost, ahead of all auth:
// preflight OPTIONS carries no credentials and must not be blocked by auth.
func (s *Server) Register(r chi.Router) {
	// The auth middleware rejects before any handler runs and has no Server at
	// hand; hand it the shared error mapping so there is exactly one. A zero
	// Server (contract_test enumerates routes on one) has no authenticator and
	// only registers the route tree.
	if s.auth != nil {
		s.auth.writeError = s.writeError
	}

	if s.cors.enabled() {
		r.Use(s.cors.handle)
	}

	// Inside CORS so the panic answer still carries the CORS headers a browser
	// needs to read it, and outside auth so a panic in the middleware itself is
	// covered too.
	r.Use(s.recoverPanics)

	// Route-level failures answer in the contract's Error shape too: chi's defaults
	// are plain-text "404 page not found" / "405 method not allowed", which the
	// web client cannot parse (client.ts falls back to http_<status>). Both handlers
	// still run inside the middleware chain, so CORS headers survive on them.
	// They write the body directly instead of returning the error to wrap: the
	// message is fixed here ("route not found"), not the domain sentinel's text.
	r.NotFound(s.wrap(func(w http.ResponseWriter, _ *http.Request) error {
		return writeJSON(w, http.StatusNotFound, ErrorBody{Code: "not_found", Message: "route not found"})
	}))
	r.MethodNotAllowed(s.wrap(func(w http.ResponseWriter, _ *http.Request) error {
		return writeJSON(w, http.StatusMethodNotAllowed, ErrorBody{Code: "method_not_allowed", Message: "method not allowed"})
	}))

	r.Group(func(root chi.Router) {
		root.Get("/api/v1/openapi.yaml", s.handleOpenAPI)
		root.Get("/api/docs", s.handleDocs)
		s.mountExtension(root)
		s.mountWeb(root)
	})

	r.Group(func(pub chi.Router) {
		pub.Use(s.auth.Public())
		pub.Get("/api/v1/system-info", s.wrap(s.handleSystemInfo))
	})

	r.Route("/api/v1", func(api chi.Router) {
		// The authed group is registered first (Use must precede routes) and each
		// domain mounts into it. The anonymous identity entries (signup / login) hang
		// directly off api; see mountIdentity.
		authed := api.Group(func(authed chi.Router) {
			authed.Use(s.auth.Required())
			s.mountLibrary(authed)
			s.mountFs(authed)
			s.mountJobs(authed)
			s.mountVideos(authed)
			s.mountSubtitles(authed)
			s.mountCues(authed)
			s.mountSearch(authed)
			s.mountSettings(authed)
			s.mountThemes(authed)
			s.mountOnline(authed)
			s.mountGrammar(authed)
			s.mountTTS(authed)
			s.mountBackup(authed)
		})
		s.mountIdentity(api, authed)
	})
}

func pathID(r *http.Request, name string) int64 {
	v, err := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// Routes returns the registered API routes, used for contract consistency
// checks. They are enumerated from what Register actually registered via
// chi.Walk — Register is the single source of truth and no second manual list is
// kept here. Paths are returned contract-relative (the /api/v1 prefix is stripped
// to align with openapi.yaml's servers.url). Only /api/v1 paths can be in the
// contract, so everything else is skipped: /api/docs (a rendered page) and the
// web client's static routes (a page and its files), none of which are API
// endpoints.
func (s *Server) Routes() []Route {
	r := chi.NewRouter()
	s.Register(r)
	var out []Route
	// Walk only returns an error when the callback itself returns a non-nil one,
	// which never happens here.
	if err := chi.Walk(r, func(method, routePath string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(routePath, "/api/v1") {
			return nil
		}
		out = append(out, Route{Method: method, Path: strings.TrimPrefix(routePath, "/api/v1")})
		return nil
	}); err != nil {
		return nil
	}
	return out
}

// Route is a single registered route.
type Route struct {
	Method string
	Path   string
}
