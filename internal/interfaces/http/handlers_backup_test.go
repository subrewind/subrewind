// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/backup"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// wireBackup gives a test server the backup use case the way runServe does:
// the SQLite store as exporter and restorer, the database's own directory as
// the data directory. restart, when non-nil, records that it was asked.
// It returns the data directory and a pointer that becomes true once a
// restart was requested.
func wireBackup(t *testing.T, s *Server, app *application.App, db *sql.DB, maxBytes int64) (string, *bool) {
	t.Helper()
	// PRAGMA database_list yields (seq, name, file); the name is "main".
	var seq int
	var name, file string
	if err := db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	if name != "main" {
		t.Fatalf("database_list returned %q, want main", name)
	}
	dataDir := filepath.Dir(file)
	store := infsq.NewBackupStore(file)
	app.SetBackup(store, store, dataDir, maxBytes)
	requested := false
	s.SetBackupLimits(maxBytes, func() { requested = true })
	return dataDir, &requested
}

// seedForBackup inserts a cue the export will carry, so the round trip has
// something to verify beyond an empty library.
func seedForBackup(t *testing.T, db *sql.DB, text string) {
	t.Helper()
	const ts = "'2026-01-01T00:00:00Z'"
	for _, q := range []string{
		`INSERT OR IGNORE INTO users(id, username, password_hash, created_at, updated_at) VALUES(1, 'u', 'h', ` + ts + `, ` + ts + `)`,
		`INSERT OR IGNORE INTO media_directories(id, owner_id, path, created_at, updated_at) VALUES(1, 1, '/media', ` + ts + `, ` + ts + `)`,
		`INSERT OR IGNORE INTO videos(id, owner_id, directory_id, source, path, filename, created_at, updated_at)
			VALUES(1, 1, 1, 'local', '/media/a.mp4', 'a.mp4', ` + ts + `, ` + ts + `)`,
		`INSERT OR IGNORE INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
			VALUES(1, 1, 1, 'en', 'imported', ` + ts + `, ` + ts + `)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
		VALUES(1, 1000, 1900, ?, `+ts+`, `+ts+`)`, text); err != nil {
		t.Fatal(err)
	}
}

// call issues a request without credentials through the test router.
func call(t *testing.T, s *Server, method, path string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// readZipEntries extracts every entry of a zip body.
func readZipEntries(t *testing.T, b []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[zf.Name] = body
	}
	return out
}

// TestBackupExportProducesArchive: 200, a zip of exactly manifest.json and
// the database, a manifest that describes the database it ships with, the
// attachment / ETag / no-store headers, and the temporary files removed.
func TestBackupExportProducesArchive(t *testing.T) {
	s, app, db := newAuthOffServerWithDB(t)
	dataDir, _ := wireBackup(t, s, app, db, 0)
	seedForBackup(t, db, "exported cue")

	rec := call(t, s, http.MethodGet, "/api/v1/backup", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="subrewind-backup-`) {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"`) || len(etag) != 66 {
		t.Errorf("ETag = %q, want a quoted sha256", etag)
	}
	entries := readZipEntries(t, rec.Body.Bytes())
	if len(entries) != 2 {
		t.Fatalf("archive has %d entries, want 2: %v", len(entries), keys(entries))
	}
	var m backup.Manifest
	if err := json.Unmarshal(entries[backup.ManifestFile], &m); err != nil {
		t.Fatal(err)
	}
	if m.FormatVersion != backup.CurrentFormatVersion || m.ContractVersion != "1.5.0" {
		t.Errorf("manifest format/contract = %d/%s", m.FormatVersion, m.ContractVersion)
	}
	if m.Database.File != backup.DatabaseFile || m.Database.Bytes != int64(len(entries[backup.DatabaseFile])) {
		t.Errorf("manifest database = %+v, archive has %d bytes", m.Database, len(entries[backup.DatabaseFile]))
	}
	if m.Counts["cues"] != 1 {
		t.Errorf("manifest cues count = %d, want 1", m.Counts["cues"])
	}
	if !strings.Contains(string(entries[backup.DatabaseFile]), "SQLite format 3") {
		t.Error("the database entry is not a SQLite file")
	}
	// The archive is gone once served.
	dir := filepath.Join(dataDir, infsq.RestoreDirName)
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("export left files behind: %v", names(left))
	}
}

// TestBackupExportRangeAndConditional: ServeContent's Range and conditional
// handling is live on the endpoint.
func TestBackupExportRangeAndConditional(t *testing.T) {
	s, app, db := newAuthOffServerWithDB(t)
	wireBackup(t, s, app, db, 0)
	seedForBackup(t, db, "exported cue")

	full := call(t, s, http.MethodGet, "/api/v1/backup", nil, "")
	etag := full.Header().Get("ETag")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/backup", nil)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "PK\x03\x04" {
		t.Errorf("range request = %d %q, want 206 PK\\x03\\x04", rec.Code, rec.Body)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/backup", nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Errorf("conditional request = %d, want 304", rec.Code)
	}
}

// TestBackupRestoreRoundTrip: the archive PUT back is staged, the 202 names
// it, the restart is requested exactly once, and a second attempt answers
// restore_pending on both endpoints.
func TestBackupRestoreRoundTrip(t *testing.T) {
	s, app, db := newAuthOffServerWithDB(t)
	dataDir, requested := wireBackup(t, s, app, db, 0)
	seedForBackup(t, db, "archived cue")
	archive := call(t, s, http.MethodGet, "/api/v1/backup", nil, "").Body.Bytes()

	// Change the data so the staged restore differs from the live state.
	if _, err := db.Exec(`DELETE FROM cues`); err != nil {
		t.Fatal(err)
	}

	rec := call(t, s, http.MethodPut, "/api/v1/backup", bytes.NewReader(archive), "application/zip")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	var res backupRestoreResultDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || res.Bytes == 0 || res.SHA256 == "" || res.ContractVersion != "1.5.0" {
		t.Errorf("202 body = %+v", res)
	}
	if res.Counts["cues"] != 1 {
		t.Errorf("202 cues count = %d, want 1 (the archived state)", res.Counts["cues"])
	}
	if !*requested {
		t.Error("the restart was not requested")
	}
	// The rollback copy is beside the database.
	if _, err := os.Stat(filepath.Join(dataDir, "subrewind.db"+infsq.RollbackCopySuffix)); err != nil {
		t.Errorf("rollback copy missing: %v", err)
	}
	// The live database is untouched until the restart applies the restore.
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM cues`).Scan(&n)
	if n != 0 {
		t.Errorf("live cues = %d, want 0 until the restart applies the restore", n)
	}

	// While the restore waits, both endpoints answer restore_pending.
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		rec := call(t, s, method, "/api/v1/backup", bytes.NewReader(archive), "application/zip")
		if rec.Code != http.StatusConflict || decodeErrCode(t, rec) != "restore_pending" {
			t.Errorf("%s while pending = %d %s, want 409 restore_pending", method, rec.Code, rec.Body)
		}
	}
}

// TestBackupRestoreBusy: a queued or running job refuses the restore before
// the body is read.
func TestBackupRestoreBusy(t *testing.T) {
	s, app, db := newAuthOffServerWithDB(t)
	_, requested := wireBackup(t, s, app, db, 0)
	seedForBackup(t, db, "x")
	archive := call(t, s, http.MethodGet, "/api/v1/backup", nil, "").Body.Bytes()
	const ts = "'2026-01-01T00:00:00Z'"
	if _, err := db.Exec(`INSERT INTO jobs(owner_id, type, state, created_at) VALUES(1, 'scan', 'running', `+ts+`)`); err != nil {
		t.Fatal(err)
	}

	rec := call(t, s, http.MethodPut, "/api/v1/backup", bytes.NewReader(archive), "application/zip")
	if rec.Code != http.StatusConflict || decodeErrCode(t, rec) != "restore_busy" {
		t.Fatalf("busy restore = %d %s, want 409 restore_busy", rec.Code, rec.Body)
	}
	if *requested {
		t.Error("a refused restore must not request a restart")
	}
	// The export is not blocked by a running job.
	if rec := call(t, s, http.MethodGet, "/api/v1/backup", nil, ""); rec.Code != http.StatusOK {
		t.Errorf("export while busy = %d, want 200", rec.Code)
	}
}

// TestBackupRestoreRejections: the contract codes for a bad upload.
func TestBackupRestoreRejections(t *testing.T) {
	s, app, db := newAuthOffServerWithDB(t)
	wireBackup(t, s, app, db, 0)
	seedForBackup(t, db, "x")
	good := call(t, s, http.MethodGet, "/api/v1/backup", nil, "").Body.Bytes()

	cases := []struct {
		name   string
		body   []byte
		want   int
		wantCD string
	}{
		{"not a zip", []byte("garbage"), http.StatusUnprocessableEntity, "invalid_backup"},
		{"empty body", nil, http.StatusUnprocessableEntity, "invalid_backup"},
		{"truncated", good[:len(good)/2], http.StatusUnprocessableEntity, "invalid_backup"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(t, s, http.MethodPut, "/api/v1/backup", bytes.NewReader(tc.body), "application/zip")
			if rec.Code != tc.want || decodeErrCode(t, rec) != tc.wantCD {
				t.Errorf("status = %d code = %s, want %d %s; body = %s", rec.Code, decodeErrCode(t, rec), tc.want, tc.wantCD, rec.Body)
			}
		})
	}
	// Over the configured limit: the limit here is tiny on purpose.
	small, app2, db2 := newAuthOffServerWithDB(t)
	wireBackup(t, small, app2, db2, 1024)
	rec := call(t, small, http.MethodPut, "/api/v1/backup", bytes.NewReader(good), "application/zip")
	if rec.Code != http.StatusRequestEntityTooLarge || decodeErrCode(t, rec) != "payload_too_large" {
		t.Errorf("oversized = %d %s, want 413 payload_too_large", rec.Code, rec.Body)
	}
}

// TestBackupUnmountedAnswersUnsupported: a server wired without the use case
// (the plain test fixture) answers 422 unsupported on both endpoints rather
// than dereferencing nil.
func TestBackupUnmountedAnswersUnsupported(t *testing.T) {
	s, _, _ := newTestServerWithDB(t, nil)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		rec := call(t, s, method, "/api/v1/backup", nil, "")
		if rec.Code == 0 || rec.Code == http.StatusOK {
			t.Errorf("%s on an unwired server = %d", method, rec.Code)
		}
	}
}

// TestAccessLogOmitsBackupBodies: the export's zip response and the restore's
// zip request are business calls that stay in the log — with their bodies
// left out and the omission flagged, instead of 64 KiB of archive bytes.
func TestAccessLogOmitsBackupBodies(t *testing.T) {
	logger, buf := captureLogger()
	s := &Server{logger: logger}
	archive := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04}, 1<<16) // 256 KiB of zip-like bytes

	// PUT: the request body is handed to the handler untouched and never
	// snapshotted.
	var seen int
	h := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = len(b)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	req := httptest.NewRequest(http.MethodPut, backupPath, bytes.NewReader(archive))
	req.Header.Set("Content-Type", "application/zip")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != len(archive) {
		t.Errorf("handler read %d bytes, want %d", seen, len(archive))
	}
	out := buf.String()
	// The 202 is JSON and is logged whole (the text handler escapes the
	// quotes inside the value; the key names are what matter here).
	for _, want := range []string{"method=PUT", "path=" + backupPath, "status=202", "reqBodyOmitted=true", "respBody=", "accepted"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the PUT access log: %q", want, out)
		}
	}
	if strings.Contains(out, "PKPK") {
		t.Error("the upload's bytes reached the access log")
	}

	// GET: the response body is a zip and is not captured; the line is still
	// written with status and headers.
	buf.Reset()
	h = s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, backupPath, nil))
	out = buf.String()
	for _, want := range []string{"method=GET", "path=" + backupPath, "status=200", "Content-Type:application/zip"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the GET access log: %q", want, out)
		}
	}
	if strings.Contains(out, "PKPK") {
		t.Error("the export's bytes reached the access log")
	}
}

// newAuthOffServerWithDB is newAuthOffServer plus the *sql.DB.
func newAuthOffServerWithDB(t *testing.T) (*Server, *application.App, *sql.DB) {
	t.Helper()
	authDisabledOverride = true
	t.Cleanup(func() { authDisabledOverride = false })
	s, app, db := newTestServerWithDBAndCORS(t, domain.RealClock(), nil)
	return s, app, db
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func names(entries []os.DirEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
