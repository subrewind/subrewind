// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"database/sql"
	"net/http"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// searchScopeFixture: three directories (two enabled and indexed, one disabled),
// one local video per directory, identical cue text everywhere so only the scope
// can tell the hits apart. Data is inserted directly (directories and videos
// have no "create and search at once" HTTP entry point; going through the
// endpoints would require scanning and probing).
type searchScopeFixture struct {
	t     *testing.T
	s     *Server
	db    *sql.DB
	cues  *infsq.CueRepository
	token string
}

const httpScopeTS = "2026-01-01T00:00:00Z"

func newSearchScopeFixture(t *testing.T) *searchScopeFixture {
	t.Helper()
	s, _, db := newTestServerWithDB(t, domain.RealClock())
	token, _ := bootstrapAndGetToken(t, s.router)
	f := &searchScopeFixture{t: t, s: s, db: db, cues: infsq.NewCueRepository(db), token: token}
	// Directory 3 is disabled: it must never show up in results, whatever
	// directoryIds says.
	for i, path := range []string{"/m1", "/m2", "/m3"} {
		enabled := 1
		if i == 2 {
			enabled = 0
		}
		if _, err := db.Exec(`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
			VALUES(?, 1, ?, ?, 1, ?, ?)`, i+1, path, enabled, httpScopeTS, httpScopeTS); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{1, 2, 3} {
		if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
			VALUES(?, 1, ?, 'local', ?, ?, 'unchanged', ?, ?)`, id, id, "/v"+itoa(id)+".mp4", "v"+itoa(id)+".mp4", httpScopeTS, httpScopeTS); err != nil {
			t.Fatal(err)
		}
	}
	for _, videoID := range []int64{1, 2, 3} {
		setID := 10 + videoID
		if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
			VALUES(?, 1, ?, 'en', 'pending', ?, ?)`, setID, videoID, httpScopeTS, httpScopeTS); err != nil {
			t.Fatal(err)
		}
		if err := f.cues.InsertBatch(t.Context(), setID, []indexing.Cue{{StartMs: 0, EndMs: 500, Text: "http scope probe"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=?`, setID); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// videoIDs runs a search and returns (status, the set of hit video ids, the body).
func (f *searchScopeFixture) videoIDs(query string) (int, map[int64]bool, map[string]any) {
	f.t.Helper()
	rec, body := doJSON(f.t, f.s.router, "GET", "/api/v1/search?q=http+scope+probe&mode=exact"+query, f.token, nil, nil, nil)
	ids := map[int64]bool{}
	if raw, ok := body["items"].([]any); ok {
		for _, it := range raw {
			m := it.(map[string]any)
			ids[int64(m["videoId"].(float64))] = true
		}
	}
	return rec.Code, ids, body
}

func assertScopeIDs(t *testing.T, got map[int64]bool, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("hit videos = %v, want %v", got, want)
	}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("hit videos = %v, missing %d", got, id)
		}
	}
}

// No scope parameter = directories unrestricted; disabled directories never
// appear.
func TestSearchScopeDefaults(t *testing.T) {
	f := newSearchScopeFixture(t)
	status, ids, body := f.videoIDs("")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %v)", status, body)
	}
	assertScopeIDs(t, ids, 1, 2)
}

// directoryIds absent = unrestricted; explicitly empty = the empty set (every
// video excluded). Before the fix splitInts("") turned both into nil, and this
// case would fail because the empty string matched everything.
func TestSearchScopeExplicitEmptyDirectoryIds(t *testing.T) {
	f := newSearchScopeFixture(t)
	status, ids, body := f.videoIDs("&directoryIds=")
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 for an empty scope (body %v)", status, body)
	}
	if ids := len(ids); ids != 0 {
		t.Errorf("an empty scope must match nothing, got %v", ids)
	}
}

// Explicit scopes: the scope is exactly the set of directories named, in any
// order, with whitespace tolerated; unknown ids simply match nothing.
func TestSearchScopeExplicitDirectoryIds(t *testing.T) {
	f := newSearchScopeFixture(t)
	cases := []struct {
		query string
		want  []int64
	}{
		{"&directoryIds=1", []int64{1}},
		{"&directoryIds=2,1", []int64{1, 2}},
		{"&directoryIds=2,%201", []int64{1, 2}}, // whitespace around items is tolerated
		{"&directoryIds=1,1", []int64{1}},
		{"&directoryIds=3", nil}, // disabled directory never appears
		{"&directoryIds=999", nil},
	}
	for _, c := range cases {
		status, ids, body := f.videoIDs(c.query)
		if status != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (body %v)", c.query, status, body)
		}
		assertScopeIDs(t, ids, c.want...)
	}
}

// Malformed values → 422, never silently widened to the default: directoryIds
// containing a non-integer item (otherwise "all garbage" would be treated as
// unrestricted, contradicting that the scope is an explicit choice).
func TestSearchScopeRejectsMalformedValues(t *testing.T) {
	f := newSearchScopeFixture(t)
	for _, query := range []string{
		"&directoryIds=abc",
		"&directoryIds=1,abc",
		"&directoryIds=1,,2",
	} {
		rec, body := doJSON(t, f.s.router, "GET", "/api/v1/search?q=http+scope+probe&mode=exact"+query, f.token, nil, nil, nil)
		if rec.Code != http.StatusUnprocessableEntity || body["code"] != "validation_failed" {
			t.Errorf("%s: got %d %v, want 422 validation_failed", query, rec.Code, body)
		}
	}
}

// The hit DTO is exactly the contract's SearchHit: no source / platform / links.
func TestSearchHitDTOShape(t *testing.T) {
	f := newSearchScopeFixture(t)
	rec, body := doJSON(t, f.s.router, "GET", "/api/v1/search?q=http+scope+probe&mode=exact&directoryIds=1", f.token, nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	for _, gone := range []string{"source", "platform", "links"} {
		if _, ok := body[gone]; ok {
			t.Errorf("response must not carry %s: %v", gone, body)
		}
	}
	for _, want := range []string{"items", "truncated", "lemmaDegraded"} {
		if _, ok := body[want]; !ok {
			t.Errorf("response must carry %s: %v", want, body)
		}
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", body)
	}
	hit := items[0].(map[string]any)
	for _, gone := range []string{"source", "platform", "links"} {
		if _, ok := hit[gone]; ok {
			t.Errorf("hit must not carry %s: %v", gone, hit)
		}
	}
	for _, want := range []string{"cueId", "videoId", "videoFilename", "directoryAlias", "setId", "startMs", "endMs", "text", "highlights"} {
		if _, ok := hit[want]; !ok {
			t.Errorf("hit must carry %s: %v", want, hit)
		}
	}
}
