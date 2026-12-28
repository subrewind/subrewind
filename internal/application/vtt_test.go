// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// vttFixture builds a database with a subtitle set and cues and returns the
// VTTService plus the database handle. offsetMs is the seeded set's offset_ms;
// importState is the seeded import_state.
func vttFixture(t *testing.T, offsetMs int, importState string) (*VTTService, int64, int64, *sql.DB) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/vtt.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	// A failing seed must surface at once: after a schema change a fixture
	// that quietly inserts nothing makes the test "pass" on an empty database.
	seed := []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at) VALUES(1,1,'/m',1,1,'2026','2026')`,
		`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at) VALUES(1,1,1,'local','/m/v.mp4','v.mp4','unchanged','2026','2026')`,
		fmt.Sprintf(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, offset_ms, import_state, created_at, updated_at)
			VALUES(1, 1, 1, 'en', %d, '%s', '2026', '2026')`, offsetMs, importState),
	}
	for _, q := range seed {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	cueRepo := infsq.NewCueRepository(db)
	cues := []indexing.Cue{
		{SetID: 1, StartMs: 1000, EndMs: 2000, Text: "plain line"},
		{SetID: 1, StartMs: 3000, EndMs: 4000, Text: "a & b < c > d"},
	}
	if err := cueRepo.InsertBatch(context.Background(), 1, cues); err != nil {
		t.Fatal(err)
	}
	vtt := NewVTTService(cueRepo, infsq.NewSubtitleSetRepository(db), infsq.NewVideoRepository(db))
	return vtt, 1, 1, db
}

func TestVTTTextEscaping(t *testing.T) {
	vtt, videoID, setID, _ := vttFixture(t, 0, "imported")
	text, err := vtt.Build(context.Background(), 1, videoID, setID)
	if err != nil {
		t.Fatal(err)
	}
	if !vttContains(text, "WEBVTT") {
		t.Errorf("header missing:\n%s", text)
	}
	// & < > must be escaped
	if want := "a &amp; b &lt; c &gt; d"; !vttContains(text, want) {
		t.Errorf("escaped text missing: %q\nfull:\n%s", want, text)
	}
	if vttContains(text, "a & b") || vttContains(text, " < c") {
		t.Errorf("raw HTML chars leaked: %s", text)
	}
	// Unescaped content is still there (the plain text line).
	if !vttContains(text, "plain line") {
		t.Errorf("plain text missing:\n%s", text)
	}
}

func TestVTTOffsetApplied(t *testing.T) {
	// offset_ms=500 on the set: every cue's start and end shift by 500ms.
	vtt, videoID, setID, _ := vttFixture(t, 500, "imported")
	text, err := vtt.Build(context.Background(), 1, videoID, setID)
	if err != nil {
		t.Fatal(err)
	}
	if !vttContains(text, "00:00:01.500 --> 00:00:02.500") {
		t.Errorf("cue timing must be shifted by offset 500ms:\n%s", text)
	}
	// The second cue shifts the same way: 3000 → 3500, 4000 → 4500.
	if !vttContains(text, "00:00:03.500 --> 00:00:04.500") {
		t.Errorf("second cue timing must be shifted by offset 500ms:\n%s", text)
	}
	// The unshifted baseline must not appear.
	if vttContains(text, "00:00:01.000 --> 00:00:02.000") {
		t.Errorf("offset not applied, found unshifted timing:\n%s", text)
	}
}

// A negative offset that pushes a cue before zero clamps the times at 0
// instead of emitting a negative timestamp.
func TestVTTClampsNegativeTimes(t *testing.T) {
	vtt, videoID, setID, _ := vttFixture(t, -1500, "imported")
	text, err := vtt.Build(context.Background(), 1, videoID, setID)
	if err != nil {
		t.Fatal(err)
	}
	if !vttContains(text, "00:00:00.000 --> 00:00:00.500") {
		t.Errorf("cue 1000..2000 with offset -1500 must clamp to 0..500:\n%s", text)
	}
	// The second cue (3000..4000) shifts to 1500..2500 un-clamped.
	if !vttContains(text, "00:00:01.500 --> 00:00:02.500") {
		t.Errorf("second cue with offset -1500 must be 1500..2500:\n%s", text)
	}
	// A negative minute/hour component must never appear (the "-->" separator
	// is the only legitimate dashes).
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "-") && !strings.Contains(line, "-->") {
			t.Errorf("a negative timestamp leaked: %q", line)
		}
	}
}

// A set that is not imported (pending / failed) is 409: serving a half-written
// set would hand the player a track that does not match.
func TestVTTRejectsUnimportedSet(t *testing.T) {
	for _, state := range []string{"pending", "failed"} {
		vtt, videoID, setID, _ := vttFixture(t, 0, state)
		_, err := vtt.Build(context.Background(), 1, videoID, setID)
		if err != domain.ErrConflict {
			t.Errorf("import_state=%s: err = %v, want ErrConflict", state, err)
		}
	}
}

// Ownership and video/set consistency are enforced before any cue is read.
func TestVTTOwnership(t *testing.T) {
	vtt, videoID, setID, db := vttFixture(t, 0, "imported")
	// A second video that exists: the set belongs to video 1, so asking for the
	// set under video 2 must be a 404 (the set/video mismatch branch, not the
	// missing-video one).
	if _, err := db.Exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(2, 1, 1, 'local', '/m/w.mp4', 'w.mp4', 'unchanged', '2026', '2026')`); err != nil {
		t.Fatal(err)
	}
	if _, err := vtt.Build(context.Background(), 2, videoID, setID); err != domain.ErrNotFound {
		t.Errorf("another owner: err = %v, want ErrNotFound", err)
	}
	if _, err := vtt.Build(context.Background(), 1, 999, setID); err != domain.ErrNotFound {
		t.Errorf("unknown video: err = %v, want ErrNotFound", err)
	}
	if _, err := vtt.Build(context.Background(), 1, 2, setID); err != domain.ErrNotFound {
		t.Errorf("set under the wrong video: err = %v, want ErrNotFound", err)
	}
}

func vttContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
