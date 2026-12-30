// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/settings"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
	infsub "github.com/subrewind/subrewind/internal/infrastructure/subtitle"
)

// scanSubRepos bundles the subtitle repositories (candidates, sets, cues) the
// scan tests seed and assert through. The names carry the "scan" prefix on
// purpose: the library-service tests in this package have their own fixtures.
type scanSubRepos struct {
	db         *sql.DB
	candidates *infsq.SubtitleCandidateRepository
	sets       *infsq.SubtitleSetRepository
	cues       *infsq.CueRepository
}

// newScanSubFixture builds a database (user / directory / video v.mp4) and
// returns the subtitle repositories.
func newScanSubFixture(t *testing.T) *scanSubRepos {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/subtitle.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`,
		`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at) VALUES(1,1,'/m',1,1,'2026','2026')`,
		`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, size, mtime_ms, state, created_at, updated_at)
		 VALUES(1,1,1,'local','/m/v.mp4','v.mp4',10,100,'unchanged','2026','2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return &scanSubRepos{
		db:         db,
		candidates: infsq.NewSubtitleCandidateRepository(db),
		sets:       infsq.NewSubtitleSetRepository(db),
		cues:       infsq.NewCueRepository(db),
	}
}

// writeSub writes a subtitle file with deterministic size/mtime.
func writeSub(t *testing.T, dir, name, content string, mtime time.Time) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return p
}

func statOf(t *testing.T, path string) (int64, int64) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size(), st.ModTime().UnixMilli()
}

// newScanRunner assembles a Runner with the minimal dependencies: the
// candidate / set / cue repositories and the transaction port.
func newScanRunner(r *scanSubRepos) *JobRunner {
	app := &App{Repos: &Repos{Candidates: r.candidates, Sets: r.sets, Cues: r.cues, Tx: infsq.NewTxManager(r.db)},
		Detector: infsub.NewDetector(),
		Parser:   infsub.NewParser()}
	return NewJobRunner(app)
}

// scanInsertCandidate inserts a candidate directly (bypassing the scan, to
// simulate old data / manual registration).
func scanInsertCandidate(t *testing.T, db *sql.DB, c *library.SubtitleCandidate) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO subtitle_candidates
		(owner_id, video_id, lang, kind, path, stream_index, format, title, size, mtime_ms, source_changed, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		int64(c.OwnerID), c.VideoID, nullStr(c.Lang), string(c.Kind), string(c.Path), c.StreamIndex, c.Format,
		c.Title, c.Size, c.MtimeMs, c.SourceChanged, c.CreatedAt, c.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// scanInsertSet inserts a subtitle set directly and returns its id. An empty
// ImportState lands as pending (the column has a CHECK and cannot be empty).
func scanInsertSet(t *testing.T, db *sql.DB, s *library.SubtitleSet) int64 {
	t.Helper()
	if s.ImportState == "" {
		s.ImportState = library.ImportPending
	}
	res, err := db.Exec(`INSERT INTO subtitle_sets
		(owner_id, video_id, lang, source_candidate_id, offset_ms, is_default, excluded,
		 import_state, import_error, imported_at, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		int64(s.OwnerID), s.VideoID, s.Lang, s.SourceCandidateID, s.OffsetMs, s.IsDefault, s.Excluded,
		s.ImportState, s.ImportError, s.ImportedAt, s.CreatedAt, s.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func int64p(v int64) *int64 { return &v }

func scanGetCandidate(t *testing.T, r *scanSubRepos, id int64) *library.SubtitleCandidate {
	t.Helper()
	got, err := r.candidates.Get(context.Background(), 1, id)
	if err != nil {
		t.Fatalf("candidate %d: %v", id, err)
	}
	return got
}

func scanGetSet(t *testing.T, r *scanSubRepos, id int64) *library.SubtitleSet {
	t.Helper()
	got, err := r.sets.Get(context.Background(), 1, id)
	if err != nil {
		t.Fatalf("set %d: %v", id, err)
	}
	return got
}

// syncFixture builds the sync scenario "video unchanged, library has a
// candidate and a set": the external candidate points at a subtitle file on
// disk (the stored stats differ from disk), the set is imported with one old
// cue.
type syncFixture struct {
	*scanSubRepos
	video   *library.Video
	found   *scanFoundVideo
	candID  int64
	setID   int64
	runner  *JobRunner
	subPath string
}

// newSyncFixture builds an imported en set (source = a.srt on disk); the stored
// candidate stats are offset by sizeDelta / mtimeDelta.
func newSyncFixture(t *testing.T, sizeDelta, mtimeDelta int64, withStats bool) *syncFixture {
	t.Helper()
	repos := newScanSubFixture(t)
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := writeSub(t, dir, "a.srt", "1\n00:00:01,000 --> 00:00:02,000\nold", base)
	size, mtime := statOf(t, p)
	c := &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindExternal, Path: library.MediaPath(p),
		Format: "srt", Lang: "en", CreatedAt: "2026", UpdatedAt: "2026",
	}
	if withStats {
		c.Size, c.MtimeMs = int64p(size+sizeDelta), int64p(mtime+mtimeDelta)
	}
	candID := scanInsertCandidate(t, repos.db, c)
	setID := scanInsertSet(t, repos.db, &library.SubtitleSet{
		OwnerID: 1, VideoID: 1, Lang: "en", SourceCandidateID: int64p(candID), ImportState: library.ImportImported,
		IsDefault: true, OffsetMs: 250, ImportedAt: "2026", CreatedAt: "2026", UpdatedAt: "2026",
	})
	if err := repos.cues.InsertBatch(context.Background(), setID, []indexing.Cue{{SetID: setID, StartMs: 1, EndMs: 2, Text: "old"}}); err != nil {
		t.Fatal(err)
	}
	v, err := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := newScanRunner(repos)
	return &syncFixture{
		scanSubRepos: repos, video: v, runner: r, candID: candID, setID: setID, subPath: p,
		found: &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: []scanFoundSub{{path: p, lang: "en"}}},
	}
}

func (f *syncFixture) sync(t *testing.T, probe *library.MediaProbe, opt scanOptions) {
	t.Helper()
	if err := f.runner.syncSubtitles(context.Background(), 1, f.video, f.found, probe, opt, nowISO()); err != nil {
		t.Fatalf("syncSubtitles: %v", err)
	}
}

func defaultScanOptions() scanOptions {
	return scanOptions{targetLang: "en", importLangs: "target"}
}

// A changed source (size / mtime / legacy NULL stats) → the candidate only gets
// source_changed and refreshed stats; the set stays imported, the user's
// calibration is untouched and not a single cue changes.
func TestSyncSourceChangeOnlyFlags(t *testing.T) {
	cases := []struct {
		name       string
		sizeDelta  int64
		mtimeDelta int64
		withStats  bool
	}{
		{"size changed", -1, 0, true},
		{"mtime changed", 0, 1, true},
		{"legacy null stats", 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSyncFixture(t, tc.sizeDelta, tc.mtimeDelta, tc.withStats)
			f.sync(t, nil, defaultScanOptions())
			c := scanGetCandidate(t, f.scanSubRepos, f.candID)
			if !c.SourceChanged {
				t.Errorf("source_changed must be set")
			}
			size, mtime := statOf(t, f.subPath)
			if c.Size == nil || *c.Size != size || c.MtimeMs == nil || *c.MtimeMs != mtime {
				t.Errorf("stats must be refreshed: got %v/%v want %d/%d", c.Size, c.MtimeMs, size, mtime)
			}
			s := scanGetSet(t, f.scanSubRepos, f.setID)
			if s.ImportState != library.ImportImported || s.UpdatedAt != "2026" {
				t.Errorf("set must stay imported and untouched: state=%s updated=%s", s.ImportState, s.UpdatedAt)
			}
			if !s.IsDefault || s.OffsetMs != 250 {
				t.Errorf("user calibration lost: default=%v offset=%d", s.IsDefault, s.OffsetMs)
			}
			cues, _ := f.cues.ListBySet(context.Background(), f.setID)
			if len(cues) != 1 || cues[0].Text != "old" {
				t.Errorf("cues must not be touched, got %+v", cues)
			}
			if n, _ := f.sets.ListByVideo(context.Background(), 1, 1); len(n) != 1 {
				t.Errorf("no new set must be created, got %d", len(n))
			}
		})
	}
}

// An unchanged source: the candidate is not rewritten (updated_at kept), the
// flag is not set.
func TestSyncSourceUnchangedDoesNotRewrite(t *testing.T) {
	f := newSyncFixture(t, 0, 0, true)
	f.sync(t, nil, defaultScanOptions())
	c := scanGetCandidate(t, f.scanSubRepos, f.candID)
	if c.SourceChanged || c.UpdatedAt != "2026" {
		t.Errorf("unchanged source must not be rewritten: changed=%v updated=%s", c.SourceChanged, c.UpdatedAt)
	}
}

// An excluded set does not stop the candidate's source change from being
// flagged (the flag is on the candidate; excluded only affects search).
func TestSyncExcludedSetStillFlagsSourceChange(t *testing.T) {
	f := newSyncFixture(t, -99, 0, true)
	if _, err := f.db.Exec(`UPDATE subtitle_sets SET excluded=1 WHERE id=?`, f.setID); err != nil {
		t.Fatal(err)
	}
	f.sync(t, nil, defaultScanOptions())
	if !scanGetCandidate(t, f.scanSubRepos, f.candID).SourceChanged {
		t.Errorf("excluded set's candidate must still get source_changed")
	}
	if s := scanGetSet(t, f.scanSubRepos, f.setID); !s.Excluded || s.ImportState != library.ImportImported {
		t.Errorf("excluded set must stay excluded+imported: %+v", s)
	}
}

// Embedded candidates: not synchronized without a probe result (neither deleted
// nor changed); with a probe result and the stream still present, only the
// facts are refreshed.
func TestSyncEmbeddedWithoutProbeUntouched(t *testing.T) {
	repos := newScanSubFixture(t)
	si := 2
	id := scanInsertCandidate(t, repos.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindEmbedded, Path: "/m/v.mp4", StreamIndex: &si,
		Format: "ass", Lang: "eng", CreatedAt: "2026", UpdatedAt: "2020",
	})
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID}
	if err := r.syncSubtitles(context.Background(), 1, v, found, nil, defaultScanOptions(), nowISO()); err != nil {
		t.Fatal(err)
	}
	c := scanGetCandidate(t, repos, id)
	if c.UpdatedAt != "2020" || c.Size != nil || c.MtimeMs != nil {
		t.Errorf("embedded candidate must stay untouched without probe: %+v", c)
	}
}

func TestSyncEmbeddedWithProbeRefreshesFacts(t *testing.T) {
	repos := newScanSubFixture(t)
	si := 2
	id := scanInsertCandidate(t, repos.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindEmbedded, Path: "/m/v.mp4", StreamIndex: &si,
		Format: "ass", Lang: "eng", CreatedAt: "2026", UpdatedAt: "2020",
	})
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	probe := &library.MediaProbe{SubtitleStreams: []library.ProbeSubtitleStream{{Index: 2, Codec: "subrip", Lang: "eng", Title: "SDH"}}}
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID}
	if err := r.syncSubtitles(context.Background(), 1, v, found, probe, defaultScanOptions(), nowISO()); err != nil {
		t.Fatal(err)
	}
	c := scanGetCandidate(t, repos, id)
	if c.Format != "srt" || c.Title != "SDH" || c.Lang != "en" {
		t.Errorf("probe facts must be refreshed (lang normalized): %+v", c)
	}
	if c.Size != nil {
		t.Errorf("embedded candidate keeps NULL stats, got %v", c.Size)
	}
	if n, _ := repos.candidates.ListByVideo(context.Background(), 1, 1); len(n) != 1 {
		t.Errorf("same stream must match the existing candidate, got %d candidates", len(n))
	}
}

// Embedded candidates are registered regardless of scan.indexEmbedded; the
// switch only decides whether a set is built.
func TestSyncEmbeddedRegisteredButNotImportedWhenSwitchOff(t *testing.T) {
	repos := newScanSubFixture(t)
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	probe := &library.MediaProbe{SubtitleStreams: []library.ProbeSubtitleStream{{Index: 3, Codec: "subrip", Lang: "en"}}}
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID}
	opt := defaultScanOptions()
	opt.indexEmbedded = false
	if err := r.syncSubtitles(context.Background(), 1, v, found, probe, opt, nowISO()); err != nil {
		t.Fatal(err)
	}
	cands, _ := repos.candidates.ListByVideo(context.Background(), 1, 1)
	if len(cands) != 1 || cands[0].Kind != library.TrackKindEmbedded || cands[0].Lang != "en" {
		t.Fatalf("embedded candidate must be registered regardless of switch: %+v", cands)
	}
	if sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1); len(sets) != 0 {
		t.Errorf("switch off: no set from embedded candidate, got %+v", sets)
	}
	// Switch on → the already registered candidate builds a set.
	opt.indexEmbedded = true
	if err := r.syncSubtitles(context.Background(), 1, v, found, probe, opt, nowISO()); err != nil {
		t.Fatal(err)
	}
	if sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1); len(sets) != 1 || sets[0].ImportState != library.ImportPending {
		t.Errorf("switch on: embedded candidate must build a pending set, got %+v", sets)
	}
}

// A probe result but the stream is gone → the embedded candidate is deleted.
func TestSyncEmbeddedStreamGoneDeletesCandidate(t *testing.T) {
	repos := newScanSubFixture(t)
	si := 2
	scanInsertCandidate(t, repos.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindEmbedded, Path: "/m/v.mp4", StreamIndex: &si,
		Format: "ass", CreatedAt: "2026", UpdatedAt: "2026",
	})
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID}
	if err := r.syncSubtitles(context.Background(), 1, v, found, &library.MediaProbe{}, defaultScanOptions(), nowISO()); err != nil {
		t.Fatal(err)
	}
	if cands, _ := repos.candidates.ListByVideo(context.Background(), 1, 1); len(cands) != 0 {
		t.Errorf("vanished stream's candidate must be deleted, got %+v", cands)
	}
}

// A deleted file (not discovered this time) → the external candidate is
// deleted; the set and its cues stay, source_candidate_id is nulled.
func TestSyncDeletedFileRemovesCandidateKeepsSetAndCues(t *testing.T) {
	f := newSyncFixture(t, 0, 0, true)
	f.found.subs = nil // the subtitle file is no longer discovered
	f.sync(t, nil, defaultScanOptions())
	if _, err := f.candidates.Get(context.Background(), 1, f.candID); err != domain.ErrNotFound {
		t.Errorf("candidate must be deleted, got err=%v", err)
	}
	s := scanGetSet(t, f.scanSubRepos, f.setID)
	if s.SourceCandidateID != nil {
		t.Errorf("set's source_candidate_id must be nulled by FK, got %v", *s.SourceCandidateID)
	}
	if s.ImportState != library.ImportImported || !s.IsDefault || s.OffsetMs != 250 {
		t.Errorf("set must be kept intact: %+v", s)
	}
	cues, _ := f.cues.ListBySet(context.Background(), f.setID)
	if len(cues) != 1 || cues[0].Text != "old" {
		t.Errorf("cues must be kept, got %+v", cues)
	}
}

// An uploaded candidate is not discovered by the scan: never deleted by the
// sync, and it takes part in the automatic import (external > uploaded >
// embedded).
func TestSyncKeepsUploadedCandidate(t *testing.T) {
	repos := newScanSubFixture(t)
	up := scanInsertCandidate(t, repos.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindUploaded, Path: "/m/upload/abc.srt",
		Format: "srt", Lang: "en", CreatedAt: "2026", UpdatedAt: "2026",
	})
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID}
	if err := r.syncSubtitles(context.Background(), 1, v, found, nil, defaultScanOptions(), nowISO()); err != nil {
		t.Fatal(err)
	}
	scanGetCandidate(t, repos, up) // still there
	sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1)
	if len(sets) != 1 || sets[0].SourceCandidateID == nil || *sets[0].SourceCandidateID != up {
		t.Errorf("uploaded candidate must build the en set, got %+v", sets)
	}
}

// A newly discovered candidate: registered with size/mtime, and a set is built
// for an in-scope language (pending, default).
func TestSyncRegistersNewExternalCandidateAndBuildsSet(t *testing.T) {
	repos := newScanSubFixture(t)
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := writeSub(t, dir, "a.srt", "1\n00:00:01,000 --> 00:00:02,000\nold", base)
	size, mtime := statOf(t, p)
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: []scanFoundSub{{path: p, lang: "en"}}}
	if err := r.syncSubtitles(context.Background(), 1, v, found, nil, defaultScanOptions(), nowISO()); err != nil {
		t.Fatal(err)
	}
	cands, _ := repos.candidates.ListByVideo(context.Background(), 1, 1)
	if len(cands) != 1 {
		t.Fatalf("one candidate expected, got %d", len(cands))
	}
	c := cands[0]
	if c.Size == nil || *c.Size != size || c.MtimeMs == nil || *c.MtimeMs != mtime {
		t.Errorf("new external candidate must persist stats: size=%v mtime=%v", c.Size, c.MtimeMs)
	}
	if c.SourceChanged || c.Lang != "en" {
		t.Errorf("fresh candidate: changed=%v lang=%s", c.SourceChanged, c.Lang)
	}
	sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1)
	if len(sets) != 1 {
		t.Fatalf("one set expected, got %d", len(sets))
	}
	s := sets[0]
	if s.Lang != "en" || s.ImportState != library.ImportPending || !s.IsDefault || s.SourceCandidateID == nil || *s.SourceCandidateID != c.ID {
		t.Errorf("auto import set: %+v", s)
	}
}

// Several candidates of one language build one set: external > uploaded >
// embedded; among externals the higher pairing score wins, then path order.
func TestAutoImportPicksOneCandidatePerLanguage(t *testing.T) {
	cases := []struct {
		name       string
		cands      []library.SubtitleCandidate
		subs       []scanFoundSub // externals discovered this time (paths); empty = none
		probe      *library.MediaProbe
		wantPath   string
		wantStream int
	}{
		{
			name: "external beats uploaded and embedded",
			cands: []library.SubtitleCandidate{
				{Kind: library.TrackKindUploaded, Path: "/u/x.srt"},
			},
			subs:     []scanFoundSub{{path: "/m/v.srt", lang: "en"}},
			probe:    &library.MediaProbe{SubtitleStreams: []library.ProbeSubtitleStream{{Index: 2, Codec: "subrip", Lang: "en"}}},
			wantPath: "/m/v.srt",
		},
		{
			name: "uploaded beats embedded",
			cands: []library.SubtitleCandidate{
				{Kind: library.TrackKindUploaded, Path: "/u/x.srt"},
			},
			probe:    &library.MediaProbe{SubtitleStreams: []library.ProbeSubtitleStream{{Index: 2, Codec: "subrip", Lang: "en"}}},
			wantPath: "/u/x.srt",
		},
		{
			name:       "embedded only",
			probe:      &library.MediaProbe{SubtitleStreams: []library.ProbeSubtitleStream{{Index: 4, Codec: "subrip", Lang: "en"}}},
			wantStream: 4,
		},
		{
			name: "higher pairing score wins among externals",
			// v.srt same name (300) > v.extra.srt prefix (200)
			subs:     []scanFoundSub{{path: "/m/v.extra.srt", lang: "en"}, {path: "/m/v.srt", lang: "en"}},
			wantPath: "/m/v.srt",
		},
		{
			name:     "equal score → path lexicographic",
			subs:     []scanFoundSub{{path: "/m/v.b.srt", lang: "en"}, {path: "/m/v.a.srt", lang: "en"}},
			wantPath: "/m/v.a.srt",
		},
		{
			// The shape of real data: .ass and .srt of the same episode share a
			// pairing score. Lexicographic a < s would let .ass win, but ASS
			// parsing is degraded (tags stripped, \N line breaks), so the format
			// quality key must sort before the path.
			name:     "equal score → srt beats ass regardless of path order",
			subs:     []scanFoundSub{{path: "/m/v.ass", lang: "en"}, {path: "/m/v.srt", lang: "en"}},
			wantPath: "/m/v.srt",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repos := newScanSubFixture(t)
			for i := range tc.cands {
				c := tc.cands[i]
				c.OwnerID, c.VideoID, c.Lang, c.Format = 1, 1, "en", "srt"
				c.CreatedAt, c.UpdatedAt = "2026", "2026"
				scanInsertCandidate(t, repos.db, &c)
			}
			r := newScanRunner(repos)
			v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
			found := &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: tc.subs}
			opt := defaultScanOptions()
			opt.indexEmbedded = true
			if err := r.syncSubtitles(context.Background(), 1, v, found, tc.probe, opt, nowISO()); err != nil {
				t.Fatal(err)
			}
			sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1)
			if len(sets) != 1 {
				t.Fatalf("exactly one en set expected, got %d", len(sets))
			}
			cands, _ := repos.candidates.ListByVideo(context.Background(), 1, 1)
			probed := 0
			if tc.probe != nil {
				probed = len(tc.probe.SubtitleStreams)
			}
			if len(cands) != len(tc.cands)+len(tc.subs)+probed {
				t.Errorf("all candidates must be registered: got %d, want %d", len(cands), len(tc.cands)+len(tc.subs)+probed)
			}
			var src *library.SubtitleCandidate
			for i := range cands {
				if cands[i].ID == *sets[0].SourceCandidateID {
					src = &cands[i]
				}
			}
			if src == nil {
				t.Fatalf("set's source candidate not found: %+v", sets[0])
			}
			if tc.wantStream != 0 {
				if src.Kind != library.TrackKindEmbedded || src.StreamIndex == nil || *src.StreamIndex != tc.wantStream {
					t.Errorf("source = %+v, want embedded stream %d", src, tc.wantStream)
				}
			} else if string(src.Path) != tc.wantPath {
				t.Errorf("source path = %s, want %s", src.Path, tc.wantPath)
			}
			if !sets[0].IsDefault {
				t.Errorf("first set on a video must become default")
			}
		})
	}
}

// A set of that language already exists → only the candidate is registered, no
// second set (even if the new candidate ranks higher).
func TestAutoImportSkipsWhenSetExists(t *testing.T) {
	f := newSyncFixture(t, 0, 0, true)
	// Add another external candidate of the same language with a higher score.
	f.found.subs = append(f.found.subs, scanFoundSub{path: f.subPath, lang: "en"})
	f.sync(t, nil, defaultScanOptions())
	sets, _ := f.sets.ListByVideo(context.Background(), 1, 1)
	if len(sets) != 1 {
		t.Errorf("existing set must prevent a second en set, got %d", len(sets))
	}
}

// With an existing default set, a newly built set does not steal the default.
func TestAutoImportKeepsExistingDefault(t *testing.T) {
	repos := newScanSubFixture(t)
	si := 2
	scanInsertCandidate(t, repos.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindEmbedded, Path: "/m/v.mp4", StreamIndex: &si,
		Format: "ass", Lang: "en", CreatedAt: "2026", UpdatedAt: "2026",
	})
	scanInsertSet(t, repos.db, &library.SubtitleSet{OwnerID: 1, VideoID: 1, Lang: "en", ImportState: library.ImportImported, IsDefault: true, CreatedAt: "2026", UpdatedAt: "2026"})
	r := newScanRunner(repos)
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: []scanFoundSub{{path: "/m/v.zh.srt", lang: "zh"}}}
	opt := defaultScanOptions()
	opt.importLangs = "all"
	if err := r.syncSubtitles(context.Background(), 1, v, found, nil, opt, nowISO()); err != nil {
		t.Fatal(err)
	}
	sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1)
	if len(sets) != 2 {
		t.Fatalf("two sets expected (en, zh), got %d", len(sets))
	}
	for _, s := range sets {
		if s.Lang == "zh" && s.IsDefault {
			t.Errorf("new zh set must not steal default")
		}
		if s.Lang == "en" && !s.IsDefault {
			t.Errorf("existing en default must stay")
		}
	}
}

// importLanguages' three forms. A candidate with an empty lang is detected in
// place at registration (single language written back to lang, bilingual
// recorded as lang:multi), so what autoImport passes in is a normalized
// non-empty tag; the empty-lang branch under target is a fallback for
// "not yet detected" candidates.
func TestImportLanguagesAllows(t *testing.T) {
	cases := []struct {
		setting, lang string
		want          bool
	}{
		{"target", "en", true},
		{"target", "zh", false},
		{"target", "", true}, // not yet detected: imported under target, lands in the right language after detection
		{"all", "en", true},
		{"all", "", true},
		{"en,zh", "en", true},
		{"en, zh-Hans", "zh", true}, // each item compared after normalization
		{"en,zh", "ja", false},
		{"en,zh", "", false},
	}
	for _, tc := range cases {
		if got := importLanguagesAllows(tc.setting, tc.lang, "en"); got != tc.want {
			t.Errorf("importLanguagesAllows(%q, %q) = %v, want %v", tc.setting, tc.lang, got, tc.want)
		}
	}
}

// importLanguages on the scan path: target imports the target language (a
// bilingual source builds only the en set); all imports everything (a bilingual
// source builds zh + en; en existing → only zh); an explicit list follows the
// list. The order is candidateBefore's preference: en (target-language score)
// > ja (non-target language score) > "" (no language score).
func TestSyncImportLanguagesThroughScan(t *testing.T) {
	cases := []struct {
		setting string
		want    []string
	}{
		{"target", []string{"en"}},
		{"all", []string{"en", "ja", "zh"}},
		{"ja,und", []string{"ja"}},
	}
	for _, tc := range cases {
		t.Run(tc.setting, func(t *testing.T) {
			repos := newScanSubFixture(t)
			r := newScanRunner(repos)
			v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
			// A file without a language segment is bilingual: detected in place
			// at registration as lang:multi:zh,en (zh has the higher share).
			bilingual := writeSub(t, t.TempDir(), "v.srt", bilingualSRT, time.Now())
			found := &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: []scanFoundSub{
				{path: "/m/v.en.srt", lang: "en"},
				{path: "/m/v.ja.srt", lang: "ja"},
				{path: bilingual, lang: ""},
			}}
			opt := defaultScanOptions()
			opt.importLangs = tc.setting
			if err := r.syncSubtitles(context.Background(), 1, v, found, nil, opt, nowISO()); err != nil {
				t.Fatal(err)
			}
			sets, _ := repos.sets.ListByVideo(context.Background(), 1, 1)
			var got []string
			for _, s := range sets {
				got = append(got, s.Lang)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("sets = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("sets = %v, want %v", got, tc.want)
				}
			}
			// All three candidates are registered (the import scope only affects
			// set building, not registration).
			if cands, _ := repos.candidates.ListByVideo(context.Background(), 1, 1); len(cands) != 3 {
				t.Errorf("all candidates must be registered, got %d", len(cands))
			}
			if sets[0].Lang != tc.want[0] || !sets[0].IsDefault {
				t.Errorf("first created set must be default: %+v", sets[0])
			}
		})
	}
}

// parseSet: delete old cues → insert new → mark imported, all in one
// transaction. parseFixture builds a pending set (source = a subtitle file on
// disk, candidate flagged source_changed) and one old cue. It returns the
// fixture and a saveFailingSets wrapper around the real repository: once the
// test sets failAt / err, the failAt-th Sets.Save returns err (unset: everything
// goes through sqlite as usual).
func parseFixture(t *testing.T) (*syncFixture, *saveFailingSets) {
	t.Helper()
	f := newSyncFixture(t, -1, 0, true)
	if _, err := f.db.Exec(`UPDATE subtitle_sets SET import_state='pending', import_error='previous failure' WHERE id=?`, f.setID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE subtitle_candidates SET source_changed=1 WHERE id=?`, f.candID); err != nil {
		t.Fatal(err)
	}
	failing := &saveFailingSets{SubtitleSetRepository: f.sets}
	f.runner.app.Repos.Sets = failing
	return f, failing
}

func TestParseSetReplacesCuesAndMarksImported(t *testing.T) {
	f, _ := parseFixture(t)
	set, _ := f.sets.Get(context.Background(), 1, f.setID)
	if err := f.runner.parseSet(context.Background(), 1, set); err != nil {
		t.Fatalf("parseSet: %v", err)
	}
	got, _ := f.sets.Get(context.Background(), 1, f.setID)
	if got.ImportState != library.ImportImported || got.ImportError != "" || got.ImportedAt == "" {
		t.Errorf("set must be imported with the old error cleared: state=%s err=%q importedAt=%q", got.ImportState, got.ImportError, got.ImportedAt)
	}
	list, _ := f.cues.ListBySet(context.Background(), f.setID)
	if len(list) != 1 || list[0].Text != "old" {
		// The file holds exactly one cue "old": the old cue is deleted and the
		// newly parsed cue of the same text inserted.
		t.Errorf("old cue must be replaced by the new parse result, got %+v", list)
	}
	// Imported cues carry no lemma data: the lemma jobs fill them in later.
	if list[0].LemmaText != "" || list[0].LemmaJSON != "" {
		t.Errorf("imported cues must have NULL lemma, got %+v", list[0])
	}
	c := scanGetCandidate(t, f.scanSubRepos, f.candID)
	if c.SourceChanged {
		t.Errorf("successful import must clear source_changed")
	}
	size, mtime := statOf(t, f.subPath)
	if c.Size == nil || *c.Size != size || c.MtimeMs == nil || *c.MtimeMs != mtime {
		t.Errorf("successful import must refresh stats: %v/%v want %d/%d", c.Size, c.MtimeMs, size, mtime)
	}
}

// saveFailingSets makes the failAt-th Save fail (the rest go through real
// sqlite). It embeds the concrete type: it must satisfy both the runner's
// library.SubtitleSetRepository (parseSet uses it through Repos.Sets).
type saveFailingSets struct {
	*infsq.SubtitleSetRepository
	calls  int
	failAt int
	err    error
}

func (r *saveFailingSets) Save(ctx domain.Context, s *library.SubtitleSet) error {
	r.calls++
	if r.calls == r.failAt {
		return r.err
	}
	return r.SubtitleSetRepository.Save(ctx, s)
}

func TestParseSetRollsBackWhenSetSaveFails(t *testing.T) {
	// The last step (marking the set imported) fails → the earlier steps (delete
	// old cues, insert new, refresh the candidate) roll back as a whole.
	// Without the rollback: cues already swapped while the set is still pending
	// (re-imported next time), or old cues deleted and new ones not inserted.
	f, failing := parseFixture(t)
	set, _ := f.sets.Get(context.Background(), 1, f.setID)
	boom := errors.New("save failed")
	failing.failAt, failing.err = 1, boom

	// Change the file content so it differs from the old cue: only then can
	// "cues replaced and rolled back" be observed.
	if err := os.WriteFile(f.subPath, []byte("1\n00:00:01,000 --> 00:00:02,000\nfresh"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := f.runner.parseSet(context.Background(), 1, set)
	if !errors.Is(err, boom) {
		t.Fatalf("parseSet must return Save's error, got err=%v", err)
	}
	got, _ := f.sets.Get(context.Background(), 1, f.setID)
	if got.ImportState != library.ImportPending || got.ImportError != "previous failure" {
		t.Errorf("after rollback the set must still be pending with the old error: state=%s err=%q", got.ImportState, got.ImportError)
	}
	list, _ := f.cues.ListBySet(context.Background(), f.setID)
	if len(list) != 1 || list[0].Text != "old" {
		t.Errorf("after rollback the old cue must be kept as is, got %+v", list)
	}
	if !scanGetCandidate(t, f.scanSubRepos, f.candID).SourceChanged {
		t.Errorf("after rollback the candidate's source_changed must remain")
	}
}

// A parse failure (unsupported format) → old data untouched: cues as they were,
// the set not marked imported.
func TestParseSetFailureKeepsOldData(t *testing.T) {
	f, _ := parseFixture(t)
	if _, err := f.db.Exec(`UPDATE subtitle_candidates SET format='subrip+' WHERE id=?`, f.candID); err != nil {
		t.Fatal(err)
	}
	set, _ := f.sets.Get(context.Background(), 1, f.setID)
	err := f.runner.parseSet(context.Background(), 1, set)
	if err == nil {
		t.Fatal("unsupported format must fail")
	}
	list, _ := f.cues.ListBySet(context.Background(), f.setID)
	if len(list) != 1 || list[0].Text != "old" {
		t.Errorf("parse failure must keep old cues, got %+v", list)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportPending {
		t.Errorf("parse failure must not change set state, got %s", got.ImportState)
	}
}

// runReindex: pending sets are imported; a set that fails to parse is marked
// failed + import_error and the job continues; excluded sets are imported too.
// reindexFixture turns the sync fixture's set pending (excluded optional) and
// wires what runReindex's tail needs: settings and the job service (scan.autoNext
// defaults to true: after the import a rebuild-lemma job is queued).
func reindexFixture(t *testing.T, excluded bool) (*syncFixture, *scanQuietHandle) {
	t.Helper()
	f := newSyncFixture(t, 0, 0, true)
	if _, err := f.db.Exec(`UPDATE subtitle_sets SET import_state='pending', excluded=? WHERE id=?`, excluded, f.setID); err != nil {
		t.Fatal(err)
	}
	settings := infsq.NewSettingsRepository(f.db)
	jobs := infsq.NewJobRepository(f.db)
	f.runner.app.Repos.Settings = settings
	f.runner.app.Repos.Jobs = jobs
	f.runner.app.Repos.Videos = infsq.NewVideoRepository(f.db)
	f.runner.app.Settings = NewSettingsService(settings, nil, infsq.NewTxManager(f.db))
	f.runner.app.Jobs = NewJobService(jobs, domain.RealClock(), nil)
	return f, &scanQuietHandle{}
}

func TestRunReindexImportsPendingSets(t *testing.T) {
	f, h := reindexFixture(t, false)
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportImported {
		t.Errorf("pending set must be imported, got %s", got.ImportState)
	}
	// autoNext on: a lemmatize job is queued after the import.
	active, _ := f.runner.app.Repos.Jobs.ListActive(context.Background(), 1, []string{indexing.JobLemmatize})
	if len(active) != 1 {
		t.Errorf("auto-next must queue one lemmatize job, got %+v", active)
	}
}

// The lemma stage must be queued even when reindex had nothing to import. A run
// interrupted after the import leaves cues without lemmas behind, and with no
// pending set left nothing else would ever trigger the catch-up — the directory
// would stay half-indexed with no button able to finish it.
func TestRunReindexQueuesLemmatizeWithoutPendingSets(t *testing.T) {
	f, h := reindexFixture(t, false)
	if _, err := f.db.Exec(`UPDATE subtitle_sets SET import_state='imported' WHERE id=?`, f.setID); err != nil {
		t.Fatal(err)
	}
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	active, _ := f.runner.app.Repos.Jobs.ListActive(context.Background(), 1, []string{indexing.JobLemmatize})
	if len(active) != 1 {
		t.Errorf("auto-next must queue one lemmatize job even with nothing imported, got %+v", active)
	}
}

func TestRunReindexImportsExcludedSets(t *testing.T) {
	f, h := reindexFixture(t, true)
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	got := scanGetSet(t, f.scanSubRepos, f.setID)
	if got.ImportState != library.ImportImported || !got.Excluded {
		t.Errorf("excluded set must still be imported (excluded only affects search): %+v", got)
	}
}

func TestRunReindexMarksFailedAndContinues(t *testing.T) {
	f, h := reindexFixture(t, false)
	if _, err := f.db.Exec(`UPDATE subtitle_candidates SET format='subrip+' WHERE id=?`, f.candID); err != nil {
		t.Fatal(err)
	}
	// Add a second, healthy pending set (ja) to verify the job continues.
	jaPath := writeSub(t, t.TempDir(), "v.ja.srt", "1\n00:00:01,000 --> 00:00:02,000\nkonnichiwa", time.Now())
	cid := scanInsertCandidate(t, f.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindExternal, Path: library.MediaPath(jaPath),
		Format: "srt", Lang: "ja", CreatedAt: "2026", UpdatedAt: "2026",
	})
	jaSet := scanInsertSet(t, f.db, &library.SubtitleSet{OwnerID: 1, VideoID: 1, Lang: "ja", SourceCandidateID: int64p(cid), ImportState: library.ImportPending, CreatedAt: "2026", UpdatedAt: "2026"})
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	bad := scanGetSet(t, f.scanSubRepos, f.setID)
	if bad.ImportState != library.ImportFailed || bad.ImportError == "" || bad.ImportedAt != "2026" {
		t.Errorf("failed set: state=%s err=%q importedAt=%q", bad.ImportState, bad.ImportError, bad.ImportedAt)
	}
	if list, _ := f.cues.ListBySet(context.Background(), f.setID); len(list) != 1 || list[0].Text != "old" {
		t.Errorf("failed import must keep old cues, got %+v", list)
	}
	if got := scanGetSet(t, f.scanSubRepos, jaSet); got.ImportState != library.ImportImported {
		t.Errorf("job must continue: ja set = %s", got.ImportState)
	}
}

// runReindex's scope filter: by directory / video.
func TestRunReindexScopeFilter(t *testing.T) {
	f, h := reindexFixture(t, false)
	h.scope = JobScope{VideoIDs: []int64{999}}
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportPending {
		t.Errorf("out-of-scope set must stay pending, got %s", got.ImportState)
	}
	h.scope = JobScope{DirectoryIDs: []int64{1}}
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportImported {
		t.Errorf("in-scope set must be imported, got %s", got.ImportState)
	}
}

// With a scoped job, a pending set of a removed video is outside the import
// scope (the file is gone) — the defensive filter in listPendingSets. The
// filter applies on the scoped path only; an empty scope imports every pending
// set, as in the source.
func TestRunReindexScopedSkipsRemovedVideo(t *testing.T) {
	f, h := reindexFixture(t, false)
	if _, err := f.db.Exec(`UPDATE videos SET state='removed' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// A directory scope that would otherwise include the set's video.
	h.scope = JobScope{DirectoryIDs: []int64{1}}
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportPending {
		t.Errorf("set of a removed video must stay pending under a scoped job, got %s", got.ImportState)
	}
}

// With a scoped job, a pending set whose video has no directory (directory_id
// NULL) is outside the import scope too; an unscoped job still imports it.
func TestRunReindexScopedSkipsVideoWithoutDirectory(t *testing.T) {
	f, h := reindexFixture(t, false)
	if _, err := f.db.Exec(`UPDATE videos SET directory_id=NULL WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	h.scope = JobScope{DirectoryIDs: []int64{1}}
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportPending {
		t.Errorf("set of a directory-less video must stay pending under a scoped job, got %s", got.ImportState)
	}
	h.scope = JobScope{}
	if err := f.runner.runReindex(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := scanGetSet(t, f.scanSubRepos, f.setID); got.ImportState != library.ImportImported {
		t.Errorf("an unscoped job must import the set, got %s", got.ImportState)
	}
}

// scanQuietHandle satisfies JobHandle; the scope can be overridden per case,
// progress is ignored.
type scanQuietHandle struct{ scope JobScope }

func (scanQuietHandle) ID() int64                    { return 1 }
func (scanQuietHandle) Type() string                 { return "scan" }
func (scanQuietHandle) Owner() int64                 { return 1 }
func (h scanQuietHandle) Scope() JobScope            { return h.scope }
func (scanQuietHandle) SetProgress(float64, string)  {}
func (scanQuietHandle) QueueFollowUp(JobCreateInput) {}

// writeVideo writes content into dir/name and returns the path. mtime is the
// system time at write, not fixed.
func writeVideo(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// scanFixture builds a database and assembles a full Runner (Videos /
// Candidates / Sets repositories + fakeProber).
func scanFixture(t *testing.T) (*JobRunner, *sql.DB, *infsq.VideoRepository, *scanSubRepos) {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/scan.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`,
		`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, sort_order, created_at, updated_at)
		 VALUES(1,1,'',1,1,0,'2026','2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	videos := infsq.NewVideoRepository(db)
	repos := &scanSubRepos{
		db:         db,
		candidates: infsq.NewSubtitleCandidateRepository(db),
		sets:       infsq.NewSubtitleSetRepository(db),
		cues:       infsq.NewCueRepository(db),
	}
	app := &App{Repos: &Repos{Videos: videos, Candidates: repos.candidates, Sets: repos.sets, Cues: repos.cues, Tx: infsq.NewTxManager(db)},
		Prober:          &fakeProber{},
		ScanConcurrency: 2,
		Detector:        infsub.NewDetector(),
		Parser:          infsub.NewParser(),
	}
	return NewJobRunner(app), db, videos, repos
}

// scanDirOnce runs scanOneDirectory once on dirID=1. useFP decides the quick
// fingerprint switch, indexEmbedded whether embedded candidates take part in
// the automatic import.
func scanDirOnce(t *testing.T, r *JobRunner, dir string, opt scanOptions) {
	t.Helper()
	found, _, err := scanDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	d := library.MediaDirectory{ID: 1, Path: library.MediaPath(dir), Enabled: true}
	if err := r.scanOneDirectory(context.Background(), scanQuietHandle{}, domain.OwnerID(1), d, found, opt); err != nil {
		t.Fatal(err)
	}
}

func getVideoByPath(t *testing.T, videos *infsq.VideoRepository, path string) *library.Video {
	t.Helper()
	v, err := videos.FindByPath(context.Background(), 1, library.MediaPath(path))
	if err != nil {
		t.Fatalf("FindByPath %s: %v", path, err)
	}
	return v
}

// Exported files (<video>.subrewind.<lang>.srt) are not registered as
// candidates (the filename coarse filter; the export registry is gone).
func TestScanDirectorySkipsExportedFiles(t *testing.T) {
	dir := t.TempDir()
	writeVideo(t, dir, "v.mp4", []byte("x"))
	exported := writeSub(t, dir, "v.subrewind.en.srt", "1\n00:00:01,000 --> 00:00:02,000\nexported", time.Now())
	real := writeSub(t, dir, "v.srt", "1\n00:00:01,000 --> 00:00:02,000\nreal", time.Now())
	found, _, err := scanDirectory(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 {
		t.Fatalf("one video expected, got %d", len(found))
	}
	var paths []string
	for _, s := range found[0].subs {
		paths = append(paths, s.path)
	}
	if len(paths) != 1 || paths[0] != real {
		t.Errorf("exported file must not be a candidate: subs=%v exported=%s", paths, exported)
	}
}

// Full path: a subtitle file appearing while the video is unchanged is
// registered and gets a set all the same.
func TestScanFlowRegistersNewSubtitleOnUnchangedVideo(t *testing.T) {
	r, db, videos, _ := scanFixture(t)
	dir := t.TempDir()
	p := writeVideo(t, dir, "v.mp4", makeContent(2*fingerprintChunk, 1, 2, 3))
	scanDirOnce(t, r, dir, defaultScanOptions())
	if v := getVideoByPath(t, videos, p); v.State != "added" {
		t.Fatalf("precondition: first scan adds, got %s", v.State)
	}
	// A new subtitle with a language in its file name, within the target import
	// scope.
	writeSub(t, dir, "v.en.srt", "1\n00:00:01,000 --> 00:00:02,000\nnew", time.Now())
	scanDirOnce(t, r, dir, defaultScanOptions())
	if v := getVideoByPath(t, videos, p); v.State != "unchanged" {
		t.Fatalf("video should be unchanged, got %s", v.State)
	}
	cands := infsq.NewSubtitleCandidateRepository(db)
	sets := infsq.NewSubtitleSetRepository(db)
	list, err := cands.ListByVideo(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Kind != library.TrackKindExternal || list[0].Lang != "en" {
		t.Errorf("new subtitle on unchanged video must be registered, got %+v", list)
	}
	sl, _ := sets.ListByVideo(context.Background(), 1, 1)
	if len(sl) != 1 || sl[0].ImportState != library.ImportPending || sl[0].Lang != "en" {
		t.Errorf("new subtitle on unchanged video must build a pending set, got %+v", sl)
	}
}

// A video that disappeared from a reachable directory is marked removed; one
// whose size changed is marked changed and gets the new probe facts.
func TestScanOneDirectoryRemovedAndChanged(t *testing.T) {
	r, _, videos, _ := scanFixture(t)
	dir := t.TempDir()
	keep := writeVideo(t, dir, "keep.mp4", []byte("aaaaaaaaaa"))
	gone := writeVideo(t, dir, "gone.mp4", []byte("bbbbbbbbbb"))
	scanDirOnce(t, r, dir, defaultScanOptions())
	if v := getVideoByPath(t, videos, keep); v.State != "added" || v.Container != "mp4" {
		t.Fatalf("first scan: state=%s container=%q, want added/mp4", v.State, v.Container)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("now longer content"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanDirOnce(t, r, dir, defaultScanOptions())
	if v := getVideoByPath(t, videos, keep); v.State != "changed" || v.Size == nil || *v.Size != int64(len("now longer content")) {
		t.Errorf("changed video: state=%s size=%v", v.State, v.Size)
	}
	old, err := videos.Get(context.Background(), 1, getVideoByPath(t, videos, gone).ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.State != "removed" {
		t.Errorf("vanished video must be marked removed, got %s", old.State)
	}
}

// An unreachable directory is reported per directory and the scan job fails with
// the list; nothing is marked removed for it.
func TestRunScanUnreachableDirectoryFails(t *testing.T) {
	r, db, videos, _ := scanFixture(t)
	reachable := t.TempDir()
	p := writeVideo(t, reachable, "v.mp4", []byte("x"))
	settings := infsq.NewSettingsRepository(db)
	r.app.Repos.Settings = settings
	r.app.Settings = NewSettingsService(settings, nil, infsq.NewTxManager(db))
	jobs := infsq.NewJobRepository(db)
	r.app.Repos.Jobs = jobs
	r.app.Jobs = NewJobService(jobs, domain.RealClock(), nil)
	r.app.Repos.Dirs = scanDirs([]library.MediaDirectory{
		{ID: 1, Path: library.MediaPath(reachable), Enabled: true},
		{ID: 2, Path: library.MediaPath(filepath.Join(t.TempDir(), "missing")), Enabled: true},
	})
	err := r.runScan(context.Background(), scanQuietHandle{})
	var partial *ScanPartialError
	if !errors.As(err, &partial) || len(partial.Unreachable) != 1 {
		t.Fatalf("an unreachable directory must fail the job with the list, got %v", err)
	}
	if v := getVideoByPath(t, videos, p); v.State != "added" {
		t.Errorf("reachable directory must still be scanned, got %s", v.State)
	}
	// No auto-next: the chain does not start on a failed scan.
	active, _ := jobs.ListActive(context.Background(), 1, []string{indexing.JobReindex})
	if len(active) != 0 {
		t.Errorf("no reindex must be queued after a failed scan, got %+v", active)
	}
}

// scanDirs is a directory repository serving a fixed list. Get and Update work
// on the list so the scan's scan-state stamps are really stored and a test can
// read them back; the other methods have no use in these tests.
type scanDirs []library.MediaDirectory

func (d scanDirs) List(ctx context.Context, owner domain.OwnerID) ([]library.MediaDirectory, error) {
	return d, nil
}

func (d scanDirs) Get(ctx context.Context, owner domain.OwnerID, id int64) (*library.MediaDirectory, error) {
	for i := range d {
		if d[i].ID == id {
			return &d[i], nil
		}
	}
	return nil, domain.ErrNotFound
}
func (scanDirs) FindByPath(ctx context.Context, owner domain.OwnerID, path library.MediaPath) (*library.MediaDirectory, error) {
	return nil, domain.ErrNotFound
}
func (scanDirs) Create(ctx context.Context, d *library.MediaDirectory) error {
	return domain.ErrUnsupported
}
func (scanDirs) Update(ctx context.Context, d *library.MediaDirectory) error {
	return nil
}
func (scanDirs) Delete(ctx context.Context, owner domain.OwnerID, id int64) error {
	return domain.ErrUnsupported
}

// runScan honours scope.directoryIds and skips disabled directories; the
// autoNext chain queues a reindex scoped to the same directories.
func TestRunScanScopeAndAutoNext(t *testing.T) {
	r, db, videos, _ := scanFixture(t)
	in := t.TempDir()
	p := writeVideo(t, in, "v.mp4", []byte("x"))
	out := t.TempDir()
	q := writeVideo(t, out, "w.mp4", []byte("y"))
	settings := infsq.NewSettingsRepository(db)
	r.app.Repos.Settings = settings
	r.app.Settings = NewSettingsService(settings, nil, infsq.NewTxManager(db))
	jobs := infsq.NewJobRepository(db)
	r.app.Repos.Jobs = jobs
	r.app.Jobs = NewJobService(jobs, domain.RealClock(), nil)
	r.app.Repos.Dirs = scanDirs([]library.MediaDirectory{
		{ID: 1, Path: library.MediaPath(in), Enabled: true},
		{ID: 2, Path: library.MediaPath(out), Enabled: true},
		{ID: 3, Path: library.MediaPath(t.TempDir()), Enabled: false},
	})
	h := &scanQuietHandle{scope: JobScope{DirectoryIDs: []int64{1}}}
	if err := r.runScan(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if _, err := videos.FindByPath(context.Background(), 1, library.MediaPath(p)); err != nil {
		t.Errorf("in-scope directory must be scanned: %v", err)
	}
	if _, err := videos.FindByPath(context.Background(), 1, library.MediaPath(q)); err != domain.ErrNotFound {
		t.Errorf("out-of-scope directory must not be scanned, got err=%v", err)
	}
	reindex, _ := jobs.List(context.Background(), 1, indexing.JobQuery{Type: indexing.JobReindex}, 1<<40, 10)
	if len(reindex) != 1 {
		t.Fatalf("auto-next must queue one reindex, got %+v", reindex)
	}
	if reindex[0].Scope != `{"directoryIds":[1]}` {
		t.Errorf("reindex scope = %q, want the scan's directory scope", reindex[0].Scope)
	}
}

// With scan.autoNext off no reindex is queued after a scan.
func TestRunScanAutoNextOff(t *testing.T) {
	r, db, _, _ := scanFixture(t)
	dir := t.TempDir()
	writeVideo(t, dir, "v.mp4", []byte("x"))
	settingsRepo := infsq.NewSettingsRepository(db)
	if err := settingsRepo.Put(context.Background(), 1, settings.KeyScanAutoNext, "false", "2026"); err != nil {
		t.Fatal(err)
	}
	r.app.Repos.Settings = settingsRepo
	r.app.Settings = NewSettingsService(settingsRepo, nil, infsq.NewTxManager(db))
	jobs := infsq.NewJobRepository(db)
	r.app.Repos.Jobs = jobs
	r.app.Jobs = NewJobService(jobs, domain.RealClock(), nil)
	r.app.Repos.Dirs = scanDirs([]library.MediaDirectory{{ID: 1, Path: library.MediaPath(dir), Enabled: true}})
	if err := r.runScan(context.Background(), scanQuietHandle{}); err != nil {
		t.Fatal(err)
	}
	if n, _ := jobs.CountActive(context.Background(), 1, indexing.JobReindex); n != 0 {
		t.Errorf("no reindex with autoNext off, got %d active", n)
	}
}

// The scan stamps the directory: scan_started_at right before its walk and
// scan_completed_at after the walk finished, so a directory whose scan died
// in between reads "started but not finished" — which is what keeps the
// resume button on it.
func TestRunScanStampsDirectoryScanState(t *testing.T) {
	r, db, _, _ := scanFixture(t)
	in := t.TempDir()
	writeVideo(t, in, "v.mp4", []byte("x"))
	unreachable := filepath.Join(t.TempDir(), "gone")
	settings := infsq.NewSettingsRepository(db)
	r.app.Repos.Settings = settings
	r.app.Settings = NewSettingsService(settings, nil, infsq.NewTxManager(db))
	jobs := infsq.NewJobRepository(db)
	r.app.Repos.Jobs = jobs
	r.app.Jobs = NewJobService(jobs, domain.RealClock(), nil)
	dirs := scanDirs([]library.MediaDirectory{
		{ID: 1, Path: library.MediaPath(in), Enabled: true},
		{ID: 2, Path: library.MediaPath(unreachable), Enabled: true},
	})
	r.app.Repos.Dirs = dirs

	// The unreachable directory fails the job, but the reachable one was
	// walked to the end and must carry both stamps.
	if err := r.runScan(context.Background(), scanQuietHandle{}); err == nil {
		t.Fatal("an unreachable directory must fail the scan")
	}
	if d := dirs[0]; d.ScanStartedAt == "" || d.ScanCompletedAt == "" {
		t.Errorf("walked directory must have both stamps, got %+v", d)
	}
	if d := dirs[1]; d.ScanStartedAt == "" {
		t.Errorf("attempted directory must carry the started stamp, got %+v", d)
	} else if d.ScanCompletedAt != "" {
		t.Errorf("unwalked directory must not carry the completed stamp, got %+v", d)
	}
}
