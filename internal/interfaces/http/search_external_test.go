// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/indexing"
)

// searchHitOf returns the hit of videoID (fatal when absent).
func searchHitOf(t *testing.T, f *searchScopeFixture, videoID int64) map[string]any {
	t.Helper()
	_, _, body := f.videoIDs("")
	items, _ := body["items"].([]any)
	for _, it := range items {
		m := it.(map[string]any)
		if int64(m["videoId"].(float64)) == videoID {
			return m
		}
	}
	t.Fatalf("video %d not in search hits: %v", videoID, body)
	return nil
}

// linksOf returns the hit's links object (fatal when missing).
func linksOf(t *testing.T, hit map[string]any) map[string]any {
	t.Helper()
	links, ok := hit["links"].(map[string]any)
	if !ok {
		t.Fatalf("links missing or not an object: %v", hit["links"])
	}
	return links
}

// externalFixture adds one Bilibili multi-part online video to the scope
// fixture (p=3, set offset 1500ms) whose cue starts at 1200ms: playback time =
// 1200+1500 / 1700+1500, t rounded down = 2.
func externalFixture(t *testing.T) *searchScopeFixture {
	t.Helper()
	f := newSearchScopeFixture(t)
	if _, err := f.db.Exec(`INSERT INTO videos(id, owner_id, source, filename, state, created_at, updated_at)
		VALUES(4, 1, 'online', 'part video', 'added', ?, ?)`, httpScopeTS, httpScopeTS); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO online_videos(video_id, owner_id, platform, platform_video_id, part, page_url, title, created_at)
		VALUES(4, 1, 'bilibili', 'BV1http004', 3, 'https://www.bilibili.com/video/BV1http004?p=3', 'part video', ?)`, httpScopeTS); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, offset_ms, created_at, updated_at)
		VALUES(14, 1, 4, 'en', 'pending', 1500, ?, ?)`, httpScopeTS, httpScopeTS); err != nil {
		t.Fatal(err)
	}
	if err := f.cues.InsertBatch(t.Context(), 14, []indexing.Cue{{StartMs: 1200, EndMs: 1700, Text: "http scope probe"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=14`); err != nil {
		t.Fatal(err)
	}
	return f
}

// Online hit: source=online, platform carries the platform name, links.external
// is the playback page URL with both kinds of parameters, the set offset
// applied and the part included. Local hit: source=local, platform null,
// links.external null (never a half-built address). The links object holds
// nothing but external.
func TestSearchHitExternalURLForOnlineAndNullForLocal(t *testing.T) {
	f := externalFixture(t)

	online := searchHitOf(t, f, 4)
	if online["source"] != "online" {
		t.Errorf("online hit source = %v, want \"online\"", online["source"])
	}
	if got := online["platform"]; got != "bilibili" {
		t.Errorf("platform = %v, want \"bilibili\"", got)
	}
	links := linksOf(t, online)
	if len(links) != 1 {
		t.Errorf("links must hold exactly external: %v", links)
	}
	want := "https://www.bilibili.com/video/BV1http004?p=3&t=2&subrewind_ab=2700,3200&subrewind_v=bilibili%3ABV1http004%3A3"
	if got := links["external"]; got != want {
		t.Errorf("external = %v, want %q", got, want)
	}

	for _, id := range []int64{1, 2} {
		local := searchHitOf(t, f, id)
		if local["source"] != "local" {
			t.Errorf("local video %d: source = %v, want \"local\"", id, local["source"])
		}
		if got := local["platform"]; got != nil {
			t.Errorf("local video %d: platform = %v, want null", id, got)
		}
		links := linksOf(t, local)
		if links["external"] != nil {
			t.Errorf("local video %d: external = %v, want null", id, links["external"])
		}
	}
}

// includeOnline=false takes the online video out of the default scope while the
// local hits stay; the empty directory set alone keeps exactly the online one.
func TestSearchScopeIncludeOnlineCombinations(t *testing.T) {
	f := externalFixture(t)
	cases := []struct {
		query string
		want  []int64
	}{
		{"", []int64{1, 2, 4}},
		{"&includeOnline=true", []int64{1, 2, 4}},
		{"&includeOnline=false", []int64{1, 2}},
		{"&directoryIds=1&includeOnline=false", []int64{1}},
		{"&directoryIds=", []int64{4}},
		{"&directoryIds=&includeOnline=true", []int64{4}},
	}
	for _, c := range cases {
		status, ids, body := f.videoIDs(c.query)
		if status != http.StatusOK {
			t.Fatalf("%q: status = %d, want 200 (body %v)", c.query, status, body)
		}
		assertScopeIDs(t, ids, c.want...)
	}
}
