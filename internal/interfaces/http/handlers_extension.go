// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/domain"
)

// extensionDownloadName is the stem of the download file name; the version
// read from the zip's manifest.json is appended to it.
const extensionDownloadName = "subrewind-extension"

// mountExtension wires the extension package download. It is fully anonymous
// (mounted on the root group next to openapi.yaml / docs): the package carries
// nothing sensitive and the web client downloads it with a plain <a href>, so
// authentication would turn that link into a 401 whenever nobody is logged in.
func (s *Server) mountExtension(root chi.Router) {
	root.Get("/api/v1/extension/download", s.wrap(s.handleExtensionDownload))
}

// handleExtensionDownload serves the extension package through
// http.ServeContent, which handles Range and conditional requests; no file
// reading is done by hand here.
//
// Every failure to get at the file — an empty path, a missing file, a
// permission error, a stat or hash error — is 404 not_found: to the client it
// is all "the package is unavailable", and the reason would only leak server
// details. The download is an optional capability: a missing zip never
// prevents startup, it is only discovered here. A manifest.json that cannot
// be read only affects the file name (falls back to no version), never the
// download itself.
func (s *Server) handleExtensionDownload(w http.ResponseWriter, r *http.Request) error {
	if s.extensionPath == "" {
		return domain.ErrNotFound
	}
	f, err := os.Open(s.extensionPath)
	if err != nil {
		return domain.ErrNotFound
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return domain.ErrNotFound
	}

	name := extensionDownloadName + ".zip"
	if v := extensionVersion(f, st.Size()); v != "" {
		name = extensionDownloadName + "-" + v + ".zip"
	}
	// The ETag is computed from the content: ServeContent only evaluates
	// conditionals against an ETag the handler already set and generates none
	// itself, and mtime is unreliable when the package is replaced (a volume
	// sync / docker cp may keep the old mtime) — with Last-Modified alone a
	// browser holding If-Modified-Since would never get the new package. The
	// package is a few dozen KB, so hashing it per request costs nothing.
	etag, err := contentETag(f)
	if err != nil {
		return domain.ErrNotFound
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	// Content-Type is set explicitly: ServeContent infers the same from the
	// extension (Go's built-in table maps .zip to application/zip and the
	// sniffer knows the PK signature), but the explicit value does not depend
	// on the host's MIME table at all.
	w.Header().Set("Content-Type", "application/zip")
	// The name is only used to infer the MIME type (already overridden above);
	// a fixed name keeps the on-disk path out of the response headers.
	http.ServeContent(w, r, name, st.ModTime(), f)
	return nil
}

// contentETag returns a strong ETag of the file content (sha256, quoted). It
// reads f to the end and does not rewind: ServeContent seeks on its own (to
// the start, or the Range start; net/http/fs.go), but f must be a freshly
// opened handle positioned at 0 — hashing from the middle would yield a wrong
// ETag.
func contentETag(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`, nil
}

// extensionVersion reads the version from the zip root's manifest.json (a
// required field of an MV3 manifest). Anything unreadable yields "", and the
// caller falls back to a version-less name — the package is built by another
// repository, so its format must not be a hard dependency of the download
// endpoint. It reads with ReadAt (pread) and does not move f's read pointer,
// so it may run before contentETag.
func extensionVersion(f *os.File, size int64) string {
	if size == 0 {
		return ""
	}
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return ""
	}
	for _, zf := range zr.File {
		if zf.Name != "manifest.json" {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return ""
		}
		var m struct {
			Version string `json:"version"`
		}
		err = json.NewDecoder(rc).Decode(&m)
		_ = rc.Close()
		if err != nil {
			return ""
		}
		// The version goes into the file name: only dot-separated digits are
		// let through, so a manifest carrying a path separator or a quote
		// cannot break the Content-Disposition header.
		v := strings.TrimSpace(m.Version)
		if isDottedVersion(v) {
			return v
		}
		return ""
	}
	return ""
}

// isDottedVersion reports whether v is a dot-separated numeric version (such
// as 0.1.0); anything else is treated as unusable.
func isDottedVersion(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if (r < '0' || r > '9') && r != '.' {
			return false
		}
	}
	return true
}
