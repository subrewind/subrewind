// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain"
)

// Static hosting of the web client (subrewind-web's vite build output). The
// client is a BrowserRouter single-page app with no backend of its own: every
// page is index.html plus hashed chunks under /assets, and deep links such as
// /settings or /player/42 must answer the page itself so a reload works. The
// client is built by its own repository against this one's contract, so its
// output cannot be go:embed'ed (the directory would have to exist for the
// server to compile, and dev under Vite never needs a web build); it is
// injected at wiring time as a directory (SUBREWIND_WEB_DIR, set by the
// container image). Without it the routes below stay registered but answer
// 404, exactly like the optional extension package.

// webStaticPaths are the files the client ships outside /assets. Each is a
// fixed name, so they are listed rather than served from a catch-all: the
// catch-all would have to fall back to index.html for unknown paths, and an
// unknown path must keep answering the contract's JSON 404 (route_errors_test).
// /downloads/subrewind-extension.zip is the browser extension package the
// online-videos page links: the build injects it into the client's public/
// directory (build/release.sh), so a deployment that never injected it answers
// 404 here and the page says so instead of offering a dead link.
var webStaticPaths = []string{"/favicon.png", "/downloads/subrewind-extension.zip"}

// webPagePaths are the client's routes (src/app/PageKeeper.tsx). A GET on any
// of them answers index.html; anything else under / stays a JSON 404, so a
// typo in a URL is still reported as such instead of rendering an empty app.
// /player/:videoId is a page route too and is mounted separately with its
// wildcard; /player without an id is deliberately absent: the client navigates
// it back to /, and it is not a link anyone would share.
var webPagePaths = []string{"/", "/grammar", "/online-videos", "/settings"}

// webAssetsPrefix is where vite puts the content-hashed chunks. A file there
// is safe to cache forever: its name changes when its content does.
const webAssetsPrefix = "/assets/"

// webAssetCacheControl is for the hashed chunks (see webAssetsPrefix).
const webAssetCacheControl = "public, max-age=31536000, immutable"

// webPageCacheControl is for index.html and the favicon: index.html names the
// chunks, so a cached copy would keep loading the previous build after an
// upgrade; the favicon is not hashed either. no-cache still allows storing,
// it only forces a revalidation (the ETag / Last-Modified does the rest).
const webPageCacheControl = "no-cache"

// webCSPPrefix and webCSPSuffix bracket the script hashes in the Content-
// Security-Policy: every directive except script-src is fixed. The client has
// exactly one inline script (the theme bootstrap in index.html, which must
// stay inline so the first frame is already in the target theme); the Vite
// build inlines no other. style-src keeps 'unsafe-inline' because the theme
// system and Radix set style properties from script; blob: is for hls.js
// (media source / worker). connect-src is 'self': the client talks to the
// API on its own origin by design.
const (
	webCSPPrefix = "default-src 'self'; base-uri 'self'; frame-ancestors 'none'; " +
		"object-src 'none'; form-action 'self'; img-src 'self' data: blob:; " +
		"media-src 'self' blob:; style-src 'self' 'unsafe-inline'; " +
		"connect-src 'self' blob:; worker-src blob:; script-src 'self'"
	webCSPSuffix = ";"
)

// inlineScriptRe finds a <script> element; the two groups are its attribute
// list and its body. Deliberately not a full HTML parser: the input is the
// client's own build output, and the attribute list is inspected afterwards
// to tell the external module script from the inline one.
var inlineScriptRe = regexp.MustCompile(`(?s)<script(?P<attrs>[^>]*)>(?P<body>.*?)</script>`)

// SetWebDir injects the web client directory and prepares what serving it
// needs (at wiring time, before Register). It reads index.html once to hash
// its inline scripts into the CSP. The directory must exist and contain a
// readable index.html: unlike the extension package, this is a startup error
// rather than a 404 at request time — a wrong SUBREWIND_WEB_DIR would leave a
// deployment that looks up but serves the API only. Returns the error for the
// caller (cmd) to fail on; a Server built without it simply has hosting off.
func (s *Server) SetWebDir(dir string) error {
	index, err := fs.ReadFile(os.DirFS(dir), "index.html")
	if err != nil {
		return fmt.Errorf("web dir %s: %w", dir, err)
	}
	s.webDir = dir
	s.webCSP = webCSPPrefix + inlineScriptHashes(index) + webCSPSuffix
	return nil
}

// inlineScriptHashes renders the 'sha256-…' tokens for every inline script in
// the page, each preceded by a space so the result can follow script-src
// 'self' directly. A script with a src attribute is covered by 'self' and
// skipped. An unparseable page yields no tokens and the inline script is
// simply blocked — visible on first load, never silent.
func inlineScriptHashes(index []byte) string {
	var b strings.Builder
	for _, m := range inlineScriptRe.FindAllSubmatch(index, -1) {
		if strings.Contains(string(m[1]), "src=") {
			continue
		}
		sum := sha256.Sum256(m[2])
		enc := base64.StdEncoding.EncodeToString(sum[:])
		b.WriteString(" 'sha256-")
		b.WriteString(enc)
		b.WriteString("'")
	}
	return b.String()
}

// mountWeb wires the web client: the page routes and the static files, on the
// anonymous root group (the page carries no credentials; the API calls it
// makes are authenticated on their own). Everything is GET and HEAD only —
// chi's Get does not register HEAD implicitly, so both are listed. The
// handlers answer 404 while hosting is off (webDir empty), so the route tree
// is the same in every deployment and Routes() has nothing to special-case.
func (s *Server) mountWeb(root chi.Router) {
	page := s.wrap(s.handleWebPage)
	for _, p := range webPagePaths {
		root.Get(p, page)
		root.Head(p, page)
	}
	root.Get("/player/*", page)
	root.Head("/player/*", page)
	file := s.wrap(s.handleWebFile)
	for _, p := range webStaticPaths {
		root.Get(p, file)
		root.Head(p, file)
	}
	root.Get(webAssetsPrefix+"*", file)
	root.Head(webAssetsPrefix+"*", file)
}

// handleWebPage answers index.html for a client route.
func (s *Server) handleWebPage(w http.ResponseWriter, r *http.Request) error {
	return s.serveWebFile(w, r, "index.html")
}

// handleWebFile serves the static file at the request path, which is also
// its path relative to the web dir (the client is built with absolute
// /assets/… and /favicon.png URLs, so no prefix stripping is needed).
func (s *Server) handleWebFile(w http.ResponseWriter, r *http.Request) error {
	return s.serveWebFile(w, r, strings.TrimPrefix(r.URL.Path, "/"))
}

// serveWebFile reads name from the web dir and serves it with the web
// response headers. A missing file, a directory, or a path that escapes the
// web dir (os.DirFS rejects "..") is the contract's JSON 404 — the same answer
// an unknown API path gets, so the client's error parser is never surprised.
func (s *Server) serveWebFile(w http.ResponseWriter, r *http.Request, name string) error {
	if s.webDir == "" {
		return domain.ErrNotFound
	}
	f, err := os.DirFS(s.webDir).Open(name)
	if err != nil {
		return domain.ErrNotFound
	}
	defer func() { _ = f.Close() }()
	// A directory (/assets/ itself) would otherwise be answered with a listing
	// or a redirect by ServeContent; it is not a file the client asks for.
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		return domain.ErrNotFound
	}
	// ServeContent needs a ReadSeeker for Range and conditional requests; files
	// opened from os.DirFS are *os.File, which is one. The check is for the
	// interface, not for a case that happens in practice.
	rs, ok := f.(io.ReadSeeker)
	if !ok {
		return domain.ErrNotFound
	}

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if strings.HasPrefix(r.URL.Path, webAssetsPrefix) {
		h.Set("Cache-Control", webAssetCacheControl)
	} else {
		h.Set("Cache-Control", webPageCacheControl)
	}
	// The framing and script policies only concern the document: a chunk or a
	// PNG carries no scripts of its own, so neither needs the document policy.
	if strings.HasSuffix(st.Name(), ".html") {
		h.Set("Content-Security-Policy", s.webCSP)
		h.Set("X-Frame-Options", "DENY")
	}
	// The MIME type is left to ServeContent, which infers it from the name.
	http.ServeContent(w, r, st.Name(), st.ModTime(), rs)
	return nil
}
