// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/search"
)

// seedOnlineVideoPart is seedOnlineVideo with an explicit platform and part —
// the two ingredients of a playback page URL.
func seedOnlineVideoPart(t *testing.T, db *sql.DB, id int64, platform, platformID string, part int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, source, filename, state, created_at, updated_at)
		VALUES(?, 1, 'online', ?, 'added', ?, ?)`, id, "online "+platformID, scopeTS, scopeTS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO online_videos(video_id, owner_id, platform, platform_video_id, part, page_url, title, created_at)
		VALUES(?, 1, ?, ?, ?, ?, ?, ?)`, id, platform, platformID, part, "https://example.invalid/"+platformID, "online "+platformID, scopeTS); err != nil {
		t.Fatal(err)
	}
}

// An online hit carries the three identity columns and the set offset; a local
// hit has all three at their zero value — the use case layer decides from that
// whether a URL can be built.
func TestSearchCarriesOnlineIdentity(t *testing.T) {
	s, _, db := scopeFixture(t) // video 3 is bilibili / BV1scope003 / part 1
	if _, err := db.Exec(`UPDATE online_videos SET platform='youtube', platform_video_id='ytabcdefghijk', part=1 WHERE video_id=3`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE subtitle_sets SET offset_ms=1500 WHERE id=13`); err != nil {
		t.Fatal(err)
	}
	q := scopeQuery(t)
	hits := searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 10)
	if len(hits) != 3 {
		t.Fatalf("got %d hits, want 3: %+v", len(hits), hits)
	}
	for _, h := range hits {
		switch h.VideoID {
		case 3:
			if h.Platform != "youtube" || h.PlatformVideoID != "ytabcdefghijk" || h.Part != 1 {
				t.Errorf("online hit identity = (%q, %q, %d), want (youtube, ytabcdefghijk, 1)", h.Platform, h.PlatformVideoID, h.Part)
			}
			if h.OffsetMs != 1500 {
				t.Errorf("online hit offset = %d, want 1500", h.OffsetMs)
			}
		case 1, 2:
			if h.Platform != "" || h.PlatformVideoID != "" || h.Part != 0 {
				t.Errorf("local video %d must have zero online identity, got (%q, %q, %d)", h.VideoID, h.Platform, h.PlatformVideoID, h.Part)
			}
		}
	}
}

// The join changes no row count: the same (video_id, start_ms) has one cue in
// each of two sets (2 rows before de-duplication, 1 after) and must still do so
// with LEFT JOIN online_videos in place — paging neither repeats nor drops, and
// the count agrees with CountCandidates.
func TestSearchOnlineJoinKeepsRowCounts(t *testing.T) {
	s, cueRepo, db := scopeFixture(t)
	// One set per (video, lang) (unique index), so only sets of different
	// languages can share a start: add a zh set on video 3 whose cue starts like
	// set 13 (en) → 5 candidate rows (11/12/13/14/15), 4 after de-duplication
	// (13 and 14 merge).
	seedSetOn(t, db, cueRepo, 14, 3, "zh", "scope probe line", 0)
	// A second Bilibili video with a part other than 1: part must come through
	// verbatim, not as a constant 1.
	seedOnlineVideoPart(t, db, 4, "bilibili", "BV1part00004", 3)
	seedSetOn(t, db, cueRepo, 15, 4, "en", "scope probe line", 0)

	q := scopeQuery(t)
	for _, c := range []struct {
		name      string
		f         search.Filter
		wantCands int64 // candidate rows before de-duplication (CountCandidates' figure)
		wantHits  int   // hits after de-duplication (Search over every page)
	}{
		{"all", search.Filter{Owner: 1, TargetLang: "en"}, 5, 4},
		{"online only (empty dir set)", search.Filter{Owner: 1, TargetLang: "en", DirectoryIDs: []int64{}}, 3, 2},
	} {
		hits := searchAll(t, s, q, c.f, 1) // one per page: any duplicate or loss shows up here
		n, err := s.CountCandidates(context.Background(), q, c.f)
		if err != nil {
			t.Fatalf("%s: CountCandidates: %v", c.name, err)
		}
		if len(hits) != c.wantHits {
			t.Errorf("%s: deduped hits = %d, want %d: %+v", c.name, len(hits), c.wantHits, hits)
		}
		if n != c.wantCands {
			t.Errorf("%s: CountCandidates = %d, want %d", c.name, n, c.wantCands)
		}
	}

	// The part comes through verbatim.
	var found bool
	for _, h := range searchAll(t, s, q, search.Filter{Owner: 1, TargetLang: "en"}, 2) {
		if h.VideoID == 4 {
			found = true
			if h.Platform != "bilibili" || h.PlatformVideoID != "BV1part00004" || h.Part != 3 {
				t.Errorf("part hit identity = (%q, %q, %d), want (bilibili, BV1part00004, 3)", h.Platform, h.PlatformVideoID, h.Part)
			}
		}
	}
	if !found {
		t.Fatal("video 4 not found in hits")
	}
}
