// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/subrewind/subrewind/internal/application"
	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// subFixture is the test fixture for the subtitle set / candidate / cue
// endpoints: a server, a bootstrapped account with a token (owner is always 1)
// and one local video (id 1). Data goes in through app.Repos directly: these
// entities have no HTTP entry point or go through the job queue.
type subFixture struct {
	t     *testing.T
	s     *Server
	app   *application.App
	db    *sql.DB
	token string
}

func newSubFixture(t *testing.T) *subFixture {
	t.Helper()
	s, app, db := newTestServerWithDB(t, domain.RealClock())
	token, _ := bootstrapAndGetToken(t, s.router)
	f := &subFixture{t: t, s: s, app: app, db: db, token: token}
	v := &library.Video{
		OwnerID: 1, Source: library.SourceLocal, Path: library.MediaPath("/m/v.mp4"), Filename: "v.mp4",
		Container: "mp4", VideoCodec: "h264", State: library.VideoUnchanged, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	if err := app.Repos.Videos.Save(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	return f
}

// do sends a request and asserts the status code; it returns the parsed JSON body.
func (f *subFixture) do(method, path string, body any, want int) map[string]any {
	f.t.Helper()
	rec, out := doJSON(f.t, f.s.router, method, path, f.token, body, nil, nil)
	if rec.Code != want {
		f.t.Fatalf("%s %s: status = %d, want %d (body %v)", method, path, rec.Code, want, out)
	}
	return out
}

// request sends a request and returns the response and body without asserting
// the status (negative cases inspect the code themselves).
func (f *subFixture) request(method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	f.t.Helper()
	return doJSON(f.t, f.s.router, method, path, f.token, body, nil, nil)
}

// getText sends a bodiless GET and returns the response (for non-JSON responses).
func (f *subFixture) getText(path string) *httptest.ResponseRecorder {
	f.t.Helper()
	rec, _ := doRaw(f.t, f.s.router, "GET", path, f.token, nil)
	return rec
}

// seedCandidate inserts a candidate directly (video 1, owner 1) and returns its id.
func (f *subFixture) seedCandidate(lang, path string) int64 {
	f.t.Helper()
	res, err := f.db.Exec(`INSERT INTO subtitle_candidates
		(owner_id, video_id, lang, kind, path, stream_index, format, title, size, mtime_ms, source_changed, created_at, updated_at)
		VALUES(1, 1, ?, 'external', ?, NULL, 'srt', NULL, 10, 100, 0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		nullLang(lang), path)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func nullLang(lang string) any {
	if lang == "" {
		return nil
	}
	return lang
}

// seedSet inserts a set directly (video 1, owner 1) and returns its id.
// isDefault is the caller's choice: the database has a "at most one default set
// per video" unique index, so a second default set cannot be inserted.
func (f *subFixture) seedSet(lang string, candID int64, state library.ImportState, isDefault bool) int64 {
	f.t.Helper()
	res, err := f.db.Exec(`INSERT INTO subtitle_sets
		(owner_id, video_id, lang, source_candidate_id, offset_ms, is_default, excluded, import_state, import_error, imported_at, created_at, updated_at)
		VALUES(1, 1, ?, ?, 0, ?, 0, ?, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		lang, candID, isDefault, string(state))
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// seedCue inserts a cue directly and returns its id.
func (f *subFixture) seedCue(setID int64, start, end int, text string) int64 {
	f.t.Helper()
	var id int64
	if err := f.db.QueryRow(`INSERT INTO cues(set_id, start_ms, end_ms, text, created_at, updated_at)
		VALUES(?, ?, ?, ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z') RETURNING id`, setID, start, end, text).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// GET /videos/{id}: the response carries sets and candidates; a candidate's
// imported flag and a set's sourceChanged are derived from the relation.
func TestGetVideoListsSetsAndCandidates(t *testing.T) {
	f := newSubFixture(t)
	src := f.seedCandidate("en", "/m/v.en.srt")
	other := f.seedCandidate("zh", "/m/v.zh.srt")
	setID := f.seedSet("en", src, library.ImportImported, true)
	if _, err := f.db.Exec(`UPDATE subtitle_candidates SET source_changed=1 WHERE id=?`, src); err != nil {
		t.Fatal(err)
	}
	body := f.do("GET", "/api/v1/videos/1", nil, http.StatusOK)
	sets := itemsOf(t, body, "sets")
	if len(sets) != 1 || int64(sets[0]["id"].(float64)) != setID {
		t.Fatalf("sets = %v, want one set %d", sets, setID)
	}
	got := sets[0]
	if got["lang"] != "en" || got["importState"] != "imported" || got["sourceChanged"] != true {
		t.Errorf("set fields wrong: %v", got)
	}
	if int64(got["sourceCandidateId"].(float64)) != src || got["isDefault"] != true {
		t.Errorf("set source/default wrong: %v", got)
	}
	if _, ok := got["userModified"]; ok {
		t.Errorf("userModified is not in the contract and must not be emitted: %v", got)
	}
	cands := itemsOf(t, body, "candidates")
	if len(cands) != 2 {
		t.Fatalf("candidates = %v, want 2", cands)
	}
	byID := map[float64]map[string]any{}
	for _, c := range cands {
		byID[c["id"].(float64)] = c
	}
	if byID[float64(src)]["imported"] != true || byID[float64(src)]["sourceChanged"] != true {
		t.Errorf("source candidate must be imported + sourceChanged: %v", byID[float64(src)])
	}
	if byID[float64(other)]["imported"] != false || byID[float64(other)]["lang"] != "zh" {
		t.Errorf("other candidate must be plain: %v", byID[float64(other)])
	}
	if byID[float64(src)]["path"] != "/m/v.en.srt" || byID[float64(src)]["kind"] != "external" {
		t.Errorf("candidate path/kind wrong: %v", byID[float64(src)])
	}
}

func itemsOf(t *testing.T, body map[string]any, key string) []map[string]any {
	t.Helper()
	raw, ok := body[key].([]any)
	if !ok {
		t.Fatalf("%s missing from body: %v", key, body)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		out = append(out, it.(map[string]any))
	}
	return out
}

// GET /videos/{id}/subtitle-sets and /subtitle-candidates: list endpoints;
// unknown video → 404.
func TestListSetsAndCandidates(t *testing.T) {
	f := newSubFixture(t)
	src := f.seedCandidate("en", "/m/v.en.srt")
	f.seedSet("en", src, library.ImportImported, false)
	body := f.do("GET", "/api/v1/videos/1/subtitle-sets", nil, http.StatusOK)
	if sets := itemsOf(t, body, "items"); len(sets) != 1 || sets[0]["importState"] != "imported" {
		t.Errorf("sets = %v", sets)
	}
	body = f.do("GET", "/api/v1/videos/1/subtitle-candidates", nil, http.StatusOK)
	if cands := itemsOf(t, body, "items"); len(cands) != 1 || cands[0]["imported"] != true {
		t.Errorf("candidates = %v", cands)
	}
	f.do("GET", "/api/v1/videos/999/subtitle-sets", nil, http.StatusNotFound)
	f.do("GET", "/api/v1/videos/999/subtitle-candidates", nil, http.StatusNotFound)
}

// The display attributes (contract 1.2.0: label / autoGenerated / sourceLang)
// must come out of every set-bearing endpoint. The capture endpoint is the only
// way an online set is created, so this goes through it and reads the set back
// from the database: the values are the ones the capture stored, not an echo
// of the request.
func TestSetDTOCarriesDisplayAttributes(t *testing.T) {
	f := newOnlineFixture(t)
	rec, body := f.post(captureBody(biliPageURL, "光剑教学", "ai-zh", "vtt", vttTwoCues, false))
	if rec.Code != http.StatusCreated {
		t.Fatalf("capture: %d %v", rec.Code, body)
	}
	videoID := itoa(int64(body["videoId"].(float64)))
	setID := itoa(int64(body["setId"].(float64)))
	want := map[string]any{"label": "中文（自动）", "autoGenerated": true, "sourceLang": "ai-zh"}
	// The full set behind the OnlineSubtitleSet summary.
	list := f.do("GET", "/api/v1/videos/"+videoID+"/subtitle-sets", http.StatusOK)
	sets := itemsOf(t, list, "items")
	if len(sets) != 1 {
		t.Fatalf("sets = %v, want 1", sets)
	}
	assertDisplayAttrs(t, "GET /videos/{id}/subtitle-sets", sets[0], want)
	// The video detail embeds the same sets (toSetDTO's other call site).
	detail := f.do("GET", "/api/v1/videos/"+videoID, http.StatusOK)
	sets = itemsOf(t, detail, "sets")
	if len(sets) != 1 {
		t.Fatalf("video.sets = %v, want 1", sets)
	}
	assertDisplayAttrs(t, "GET /videos/{id}", sets[0], want)
	// PATCH returns the single set; the attributes must survive an update that
	// does not touch them.
	rec, patched := doJSON(t, f.s.router, "PATCH", "/api/v1/subtitle-sets/"+setID, f.token, map[string]any{"offsetMs": 150}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %v", rec.Code, patched)
	}
	assertDisplayAttrs(t, "PATCH /subtitle-sets/{setId}", patched, want)
}

// A set from a local scan has none of the three attributes. The contract types
// them string/boolean (not nullable) and says "empty when unknown", so the
// fields are present at their zero value rather than omitted: a client may rely
// on the keys existing on every SubtitleSet.
func TestSetDTOEmitsEmptyDisplayAttributes(t *testing.T) {
	f := newSubFixture(t)
	src := f.seedCandidate("en", "/m/v.en.srt")
	setID := f.seedSet("en", src, library.ImportImported, false)
	sets := itemsOf(t, f.do("GET", "/api/v1/videos/1/subtitle-sets", nil, http.StatusOK), "items")
	if len(sets) != 1 {
		t.Fatalf("sets = %v, want 1", sets)
	}
	assertDisplayAttrs(t, "local set", sets[0], map[string]any{"label": "", "autoGenerated": false, "sourceLang": ""})
	patched := f.do("PATCH", "/api/v1/subtitle-sets/"+itoa(setID), map[string]any{"offsetMs": 150}, http.StatusOK)
	assertDisplayAttrs(t, "PATCH local set", patched, map[string]any{"label": "", "autoGenerated": false, "sourceLang": ""})
}

// assertDisplayAttrs fails when any of the three keys is missing (omitted) or
// carries a value other than want; a missing key would otherwise pass a plain
// `!= ""` check.
func assertDisplayAttrs(t *testing.T, where string, set map[string]any, want map[string]any) {
	t.Helper()
	for _, k := range []string{"label", "autoGenerated", "sourceLang"} {
		got, ok := set[k]
		if !ok {
			t.Errorf("%s: set has no %q key: %v", where, k, set)
			continue
		}
		if got != want[k] {
			t.Errorf("%s: %s = %#v, want %#v", where, k, got, want[k])
		}
	}
}

// POST /videos/{id}/subtitle-candidates: registering an external file creates
// the set too → 201 with the candidate (imported=true); that language already
// having a set → 409; broken JSON → 422; unknown video → 404.
func TestCreateCandidate(t *testing.T) {
	f := newSubFixture(t)
	dir := t.TempDir()
	p := writeSRT(t, dir, "v.zh.srt")
	body := f.do("POST", "/api/v1/videos/1/subtitle-candidates", map[string]string{"path": p, "lang": "zh-Hans"}, http.StatusCreated)
	if body["lang"] != "zh" || body["imported"] != true || body["format"] != "srt" {
		t.Fatalf("created candidate: %v", body)
	}
	// The same language again → 409 conflict (generic code).
	rec, out := doJSON(t, f.s.router, "POST", "/api/v1/videos/1/subtitle-candidates", f.token,
		map[string]string{"path": writeSRT(t, dir, "v.zh2.srt"), "lang": "zh"}, nil, nil)
	if rec.Code != http.StatusConflict || out["code"] != "conflict" {
		t.Fatalf("duplicate language must 409 conflict, got %d %v", rec.Code, out)
	}
	rec, out = doRaw(t, f.s.router, "POST", "/api/v1/videos/1/subtitle-candidates", f.token, []byte("{not json"))
	if rec.Code != http.StatusUnprocessableEntity || out["code"] != "validation_failed" {
		t.Fatalf("bad json must 422, got %d %v", rec.Code, out)
	}
	f.do("POST", "/api/v1/videos/999/subtitle-candidates", map[string]string{"path": p}, http.StatusNotFound)
	// The set was created too: pending, default, pointing at the candidate.
	sets := itemsOf(t, f.do("GET", "/api/v1/videos/1/subtitle-sets", nil, http.StatusOK), "items")
	if len(sets) != 1 || sets[0]["importState"] != "pending" || sets[0]["isDefault"] != true || int64(sets[0]["sourceCandidateId"].(float64)) != int64(body["id"].(float64)) {
		t.Errorf("set behind the candidate: %v", sets)
	}
}

// doRaw sends a raw request body (to test broken JSON) and returns the
// response with the parsed JSON body, if any.
func doRaw(t *testing.T, mux chi.Router, method, path, token string, body []byte) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	if strings.Contains(rec.Header().Get("Content-Type"), "json") {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

func writeSRT(t *testing.T, dir, name string) string {
	t.Helper()
	p := dir + "/" + name
	if err := os.WriteFile(p, []byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}
