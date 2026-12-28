// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/search"
)

const scopeTS = "2026-01-01T00:00:00Z"

// seedLocalVideo creates a local video under a directory.
func seedLocalVideo(t *testing.T, db *sql.DB, id, dirID int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(?, 1, ?, 'local', ?, ?, 'unchanged', ?, ?)`, id, dirID, fmt.Sprintf("/media/%d.mp4", id), fmt.Sprintf("%d.mp4", id), scopeTS, scopeTS); err != nil {
		t.Fatal(err)
	}
}

// seedSetOn is seedSet with an explicit video id (seedSet always uses video 1).
func seedSetOn(t *testing.T, db *sql.DB, cueRepo *CueRepository, setID, videoID int64, lang, text string, startMs int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(?, 1, ?, ?, 'pending', ?, ?)`, setID, videoID, lang, scopeTS, scopeTS); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(context.Background(), setID, []indexing.Cue{{StartMs: startMs, EndMs: startMs + 500, Text: text}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=?`, setID); err != nil {
		t.Fatal(err)
	}
}

// seedOnlineVideo creates an online video: a videos row with source=online and
// no directory, plus its online_videos identity row (bilibili, part 1).
func seedOnlineVideo(t *testing.T, db *sql.DB, id int64, platformID string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, source, filename, state, created_at, updated_at)
		VALUES(?, 1, 'online', ?, 'added', ?, ?)`, id, "online "+platformID, scopeTS, scopeTS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO online_videos(video_id, owner_id, platform, platform_video_id, part, page_url, title, created_at)
		VALUES(?, 1, 'bilibili', ?, 1, ?, ?, ?)`, id, platformID, "https://www.bilibili.com/video/"+platformID, "online "+platformID, scopeTS); err != nil {
		t.Fatal(err)
	}
}

// scopeFixture: directory 1 (video 1) + directory 2 (video 2) + one online video
// (video 3), all with the same cue text so only the scope tells them apart.
// Returns (searcher, cueRepo, db).
func scopeFixture(t *testing.T) (*Searcher, *CueRepository, *sql.DB) {
	t.Helper()
	s, cueRepo, db := searchFixture(t) // directory 1 and video 1 already exist
	if _, err := db.Exec(`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
		VALUES(2, 1, '/media2', 1, 1, ?, ?)`, scopeTS, scopeTS); err != nil {
		t.Fatal(err)
	}
	seedLocalVideo(t, db, 2, 2)
	seedOnlineVideo(t, db, 3, "BV1scope003")
	seedSetOn(t, db, cueRepo, 11, 1, "en", "scope probe line", 0)
	seedSetOn(t, db, cueRepo, 12, 2, "en", "scope probe line", 0)
	seedSetOn(t, db, cueRepo, 13, 3, "en", "scope probe line", 0)
	return s, cueRepo, db
}

func scopeQuery(t *testing.T) *search.Query {
	t.Helper()
	q, err := search.ParseQuery("scope probe", search.ModeExact)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// videoIDsOf collects the set of video ids the hits belong to.
func videoIDsOf(hits []search.Hit) map[int64]bool {
	out := map[int64]bool{}
	for _, h := range hits {
		out[h.VideoID] = true
	}
	return out
}

func assertVideoSet(t *testing.T, hits []search.Hit, want map[int64]bool, msg string) {
	t.Helper()
	got := videoIDsOf(hits)
	if len(got) != len(want) {
		t.Fatalf("%s: got videos %v, want %v (hits %+v)", msg, got, want, hits)
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("%s: missing video %d, got %v", msg, id, got)
		}
	}
}

// The directory restriction is effective on local videos: [1] hits only
// directory 1, [2] only directory 2; nil (no restriction) shows both. An online
// video belongs to no directory, so the directory restriction must not filter
// it out — that is IncludeOnline's job.
func TestSearchScopeDirectoryLimit(t *testing.T) {
	s, _, _ := scopeFixture(t)
	q := scopeQuery(t)

	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1}}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 3: true}, "directoryIds=1")

	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{2}}, 10)
	assertVideoSet(t, hits, map[int64]bool{2: true, 3: true}, "directoryIds=2")

	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1, 2}}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true, 3: true}, "directoryIds=1,2")

	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true, 3: true}, "no directory limit")
}

// An explicit empty set (non-nil empty slice) is not "no restriction" (nil):
// with online videos included, the empty set leaves only the online video —
// every local video is excluded; nil shows all three. Mixing the two shapes up
// is what search.ScopeEmpty exists to prevent — the len() == 0 of both hides
// the difference, only the nil comparison reveals it.
func TestSearchScopeEmptyDirectorySetExcludesLocal(t *testing.T) {
	s, _, _ := scopeFixture(t)
	q := scopeQuery(t)

	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{}}, 10)
	assertVideoSet(t, hits, map[int64]bool{3: true}, "explicit empty directory set must exclude every local video")

	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: nil}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true, 3: true}, "nil directory set means no limit")
}

// includeOnline=false: online videos disappear, local videos are unaffected;
// unspecified and true both include them.
func TestSearchScopeIncludeOnline(t *testing.T) {
	s, _, _ := scopeFixture(t)
	q := scopeQuery(t)

	no := false
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", IncludeOnline: &no}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true}, "includeOnline=false")

	yes := true
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", IncludeOnline: &yes}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true, 3: true}, "includeOnline=true")

	// Empty set + includeOnline=false → nothing matches. The use case layer
	// rejects this combination as 422, but the searcher itself must return
	// nothing rather than leak a row.
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{}, IncludeOnline: &no}, 10)
	assertVideoSet(t, hits, map[int64]bool{}, "empty set + includeOnline=false")
}

// The unspecified default must include online videos: Filter literals all over
// the package omit the field, and a default of false would be a global behaviour
// drift.
func TestSearchScopeDefaultIncludesOnline(t *testing.T) {
	s, _, _ := scopeFixture(t)
	q := scopeQuery(t)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true, 3: true}, "zero-value Filter must include online videos")
}

// Admission: a local video is searched only when its directory has both
// enabled = 1 and index_scope = 1, regardless of the directory restriction — a
// disabled directory's videos never show up even when its id is in
// DirectoryIDs. The online video has no directory and is admitted throughout.
func TestSearchScopeRequiresEnabledIndexedDirectory(t *testing.T) {
	s, _, db := scopeFixture(t)
	q := scopeQuery(t)

	if _, err := db.Exec(`UPDATE media_directories SET enabled=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	assertVideoSet(t, hits, map[int64]bool{2: true, 3: true}, "disabled directory excluded without restriction")
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1}}, 10)
	assertVideoSet(t, hits, map[int64]bool{3: true}, "a disabled directory stays excluded even when requested explicitly")

	if _, err := db.Exec(`UPDATE media_directories SET enabled=1, index_scope=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	assertVideoSet(t, hits, map[int64]bool{2: true, 3: true}, "index_scope=0 directory excluded")
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1, 2}}, 10)
	assertVideoSet(t, hits, map[int64]bool{2: true, 3: true}, "index_scope=0 excluded inside a restriction")

	if _, err := db.Exec(`UPDATE media_directories SET index_scope=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	hits = searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	assertVideoSet(t, hits, map[int64]bool{1: true, 2: true, 3: true}, "re-enabled directory is back")
}

// Both WHERE clauses agree: for every scope combination, the number of hits Search
// pages through must equal CountCandidates. Changing searchSQL and forgetting
// CountCandidates (or the reverse) makes the truncated verdict describe a set
// Search never sees.
func TestSearchScopeWhereConsistentWithCount(t *testing.T) {
	s, _, _ := scopeFixture(t)
	q := scopeQuery(t)
	no := false
	cases := []struct {
		name string
		f    search.Filter
	}{
		{"no limit", search.Filter{Owner: 1, TargetLang: "en"}},
		{"dir 1", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1}}},
		{"dir 2", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{2}}},
		{"both dirs", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1, 2}}},
		{"empty set", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{}}},
		{"no online", search.Filter{Owner: 1, TargetLang: "en", IncludeOnline: &no}},
		{"dir 2 + no online", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{2}, IncludeOnline: &no}},
		{"empty set + no online", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{}, IncludeOnline: &no}},
		{"filename hit", search.Filter{Owner: 1, TargetLang: "en", Filename: "1.mp4"}},
		{"filename miss", search.Filter{Owner: 1, TargetLang: "en", Filename: "zzz"}},
		{"dir 1 + filename hit", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1}, Filename: "1.mp4"}},
		{"dir 1 + filename miss", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{1}, Filename: "2.mp4"}},
	}
	for _, c := range cases {
		hits := searchAll(t, s, q, c.f, 1) // one per page: paging inside the scope skips nothing and repeats nothing
		n, err := s.CountCandidates(context.Background(), q, c.f)
		if err != nil {
			t.Fatalf("%s: CountCandidates: %v", c.name, err)
		}
		if int64(len(hits)) != n {
			t.Errorf("%s: Search returned %d hits but CountCandidates = %d (WHERE clauses drifted)", c.name, len(hits), n)
		}
	}
}
