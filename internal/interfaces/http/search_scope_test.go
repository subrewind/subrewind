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
// local video excluded). Since contract 1.2.0 the scope is directories ∪
// (online videos when includeOnline=true), and includeOnline defaults to true,
// so "&directoryIds=" alone is the legal scope "online videos only" and answers
// 200. The 422 branch is "the scope is empty": an empty directory set together
// with includeOnline=false, which is what this test must keep locked down.
// Before the fix splitInts("") turned both shapes into nil, and the empty
// string matched everything.
func TestSearchScopeExplicitEmptyDirectoryIds(t *testing.T) {
	f := newSearchScopeFixture(t)
	status, ids, body := f.videoIDs("&directoryIds=&includeOnline=false")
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

// The hit DTO is exactly the contract's SearchHit (1.2.0), including the
// online-video fields: every hit carries source / platform / links. On a local
// hit source is "local", platform is null (not an empty string) and
// links.external is null — links holds nothing else, the local playback links
// are not part of this contract.
func TestSearchHitDTOShape(t *testing.T) {
	f := newSearchScopeFixture(t)
	rec, body := doJSON(t, f.s.router, "GET", "/api/v1/search?q=http+scope+probe&mode=exact&directoryIds=1", f.token, nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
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
	for _, want := range []string{"cueId", "videoId", "videoFilename", "directoryAlias", "setId", "startMs", "endMs", "text", "highlights", "source", "platform", "links"} {
		if _, ok := hit[want]; !ok {
			t.Errorf("hit must carry %s: %v", want, hit)
		}
	}
	if hit["source"] != "local" {
		t.Errorf("local hit source = %v, want \"local\"", hit["source"])
	}
	if hit["platform"] != nil {
		t.Errorf("local hit platform = %v, want null", hit["platform"])
	}
	links, ok := hit["links"].(map[string]any)
	if !ok {
		t.Fatalf("links must be an object: %v", hit["links"])
	}
	if len(links) != 1 {
		t.Errorf("links must hold exactly external: %v", links)
	}
	if _, ok := links["external"]; !ok {
		t.Errorf("links must carry the external key: %v", links)
	}
	if links["external"] != nil {
		t.Errorf("local hit links.external = %v, want null (no half-built address)", links["external"])
	}
}

// includeOnline: absent = included (nil); present, only true / false (any
// case) are accepted. Anything else is 422 validation_failed and is never
// silently treated as the default.
func TestSearchIncludeOnlineParsing(t *testing.T) {
	f := newSearchScopeFixture(t)
	for _, v := range []string{"true", "false", "True", "FALSE"} {
		status, _, body := f.videoIDs("&includeOnline=" + v)
		if status != http.StatusOK {
			t.Errorf("includeOnline=%s: status = %d, want 200 (body %v)", v, status, body)
		}
	}
	for _, v := range []string{"1", "0", "t", "f", "yes", ""} {
		rec, body := doJSON(t, f.s.router, "GET", "/api/v1/search?q=http+scope+probe&mode=exact&includeOnline="+v, f.token, nil, nil, nil)
		if rec.Code != http.StatusUnprocessableEntity || body["code"] != "validation_failed" {
			t.Errorf("includeOnline=%q: got %d %v, want 422 validation_failed", v, rec.Code, body)
		}
	}
}
