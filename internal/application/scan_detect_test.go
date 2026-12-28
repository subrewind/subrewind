// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
	infsub "github.com/subrewind/subrewind/internal/infrastructure/subtitle"
)

// Subtitle fixtures: the content decides the language detection at registration
// (detectCandidateLang); the file names are only for readability. Cues are
// separated by blank lines (the SRT spec; without them the parser folds the
// next cue's index / timeline into the previous text).
const (
	// bilingualSRT is the shape of real data: bilingual cues "Chinese⏎English",
	// dialogue split over lines "zh⏎zh⏎en", and a Chinese-only title at the
	// end. 6 Chinese lines / 4 English lines → lang:multi:zh,en (higher share
	// first).
	bilingualSRT = "1\n00:00:01,000 --> 00:00:03,000\n以前我以为\nI used to think that the worst thing in life\n" +
		"\n2\n00:00:04,000 --> 00:00:06,000\n- 你好\n- Hello\n- 再见\n- Goodbye\n" +
		"\n3\n00:00:07,000 --> 00:00:09,000\n我老了\n是真的老了\nI'm old\n" +
		"\n4\n00:00:10,000 --> 00:00:12,000\n绿箭侠\n"
	chineseSRT = "1\n00:00:01,000 --> 00:00:03,000\n以前我以为人生最不幸的事\n" +
		"\n2\n00:00:04,000 --> 00:00:06,000\n是老了才死去\n"
	symbolSRT = "1\n00:00:01,000 --> 00:00:03,000\n♪\n" +
		"\n2\n00:00:04,000 --> 00:00:06,000\n■ ■ ■\n"
)

// countingParser wraps the real parser and counts Parse calls. Both the
// language detection and the import go through it — tests assert on it that
// "the second scan does not read the file again for detection": with no pending
// set, a rescan's Parse count must be 0.
type countingParser struct {
	indexing.SubtitleParser
	parses int
}

func (p *countingParser) Parse(format string, content []byte) ([]indexing.ParsedCue, error) {
	p.parses++
	return p.SubtitleParser.Parse(format, content)
}

// failingParser simulates a parse failure (unsupported format / broken content).
type failingParser struct{}

func (*failingParser) Parse(string, []byte) ([]indexing.ParsedCue, error) {
	return nil, domain.ErrUnsupported
}

// detectFixture is the sync scenario "one video + one external subtitle file",
// with a counting parser.
type detectFixture struct {
	*scanSubRepos
	video  *library.Video
	found  *scanFoundVideo
	runner *JobRunner
	parser *countingParser
	path   string
}

// newDetectFixture writes a subtitle file and attaches it to the video as
// scanFoundSub{lang: langFromFilename} — the same shape scanDirectory
// produces: without a language segment in the name lang is empty and detection
// happens at registration.
func newDetectFixture(t *testing.T, name, content string) *detectFixture {
	t.Helper()
	repos := newScanSubFixture(t)
	parser := &countingParser{SubtitleParser: infsub.NewParser()}
	p := writeSub(t, t.TempDir(), name, content, time.Now())
	r := newScanRunner(repos)
	r.app.Parser = parser
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	return &detectFixture{
		scanSubRepos: repos, video: v, runner: r, parser: parser, path: p,
		found: &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: []scanFoundSub{{path: p, lang: langFromFilename(name)}}},
	}
}

func (f *detectFixture) sync(t *testing.T, opt scanOptions) {
	t.Helper()
	if err := f.runner.syncSubtitles(context.Background(), 1, f.video, f.found, nil, opt, nowISO()); err != nil {
		t.Fatalf("syncSubtitles: %v", err)
	}
}

// onlyCandidate returns the video's only candidate (more than one is a test
// bug).
func (f *detectFixture) onlyCandidate(t *testing.T) *library.SubtitleCandidate {
	t.Helper()
	cands, _ := f.candidates.ListByVideo(context.Background(), 1, 1)
	if len(cands) != 1 {
		t.Fatalf("one candidate expected, got %d", len(cands))
	}
	return &cands[0]
}

// setLangs returns the languages of all sets of the video in list order (the
// order the sets were built in).
func setLangs(t *testing.T, r *scanSubRepos) []string {
	t.Helper()
	sets, err := r.sets.ListByVideo(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(sets))
	for i, s := range sets {
		out[i] = s.Lang
	}
	return out
}

func assertLangs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("set langs = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("set langs = %v, want %v", got, want)
		}
	}
}

func textsOf(cues []indexing.Cue) []string {
	out := make([]string, len(cues))
	for i, c := range cues {
		out[i] = c.Text
	}
	return out
}

func equalTexts(cues []indexing.Cue, want []string) bool {
	got := textsOf(cues)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// extractCuesForLang: line extraction per set language.
func TestExtractCuesForLang(t *testing.T) {
	bilingual := []indexing.ParsedCue{
		{StartMs: 1000, EndMs: 3000, Text: "以前我以为\nI used to think"},
		{StartMs: 4000, EndMs: 6000, Text: "- 你好\n- Hello\n- 再见\n- Goodbye"},
		{StartMs: 7000, EndMs: 9000, Text: "绿箭侠"}, // Chinese-only cue (title)
		{StartMs: 10000, EndMs: 12000, Text: "…\nTo be continued"},
	}
	t.Run("en keeps only latin lines and drops pure-chinese cue", func(t *testing.T) {
		cues, dropped := extractCuesForLang(bilingual, "en")
		if dropped != 1 {
			t.Errorf("pure-chinese cue must be dropped, dropped=%d", dropped)
		}
		if len(cues) != 3 {
			t.Fatalf("cues = %+v", cues)
		}
		if want := "I used to think"; cues[0].Text != want {
			t.Errorf("cue 0 = %q, want %q", cues[0].Text, want)
		}
		if want := "- Hello\n- Goodbye"; cues[1].Text != want {
			t.Errorf("cue 1 = %q, want %q", cues[1].Text, want)
		}
		// An undecidable "…" follows the next line's script (an undecidable first
		// line looks forward): the next line is Latin, so it goes with English.
		if want := "…\nTo be continued"; cues[2].Text != want {
			t.Errorf("cue 2 = %q, want %q", cues[2].Text, want)
		}
	})
	t.Run("zh keeps only han lines", func(t *testing.T) {
		cues, dropped := extractCuesForLang(bilingual, "zh")
		if dropped != 1 {
			t.Errorf("english-only tail cue must be dropped for zh, dropped=%d", dropped)
		}
		if len(cues) != 3 {
			t.Fatalf("cues = %+v", cues)
		}
		if want := "以前我以为"; cues[0].Text != want {
			t.Errorf("cue 0 = %q, want %q", cues[0].Text, want)
		}
		if want := "- 你好\n- 再见"; cues[1].Text != want {
			t.Errorf("cue 1 = %q, want %q", cues[1].Text, want)
		}
		if want := "绿箭侠"; cues[2].Text != want {
			t.Errorf("cue 2 = %q, want %q", cues[2].Text, want)
		}
	})
	t.Run("zh-Hans normalizes to han", func(t *testing.T) {
		cues, _ := extractCuesForLang(bilingual[:1], "zh-Hans")
		if len(cues) != 1 || cues[0].Text != "以前我以为" {
			t.Errorf("cues = %+v", cues)
		}
	})
	for _, lang := range []string{"und", "", "klingon"} {
		t.Run(lang+" keeps everything verbatim", func(t *testing.T) {
			cues, dropped := extractCuesForLang(bilingual, lang)
			if dropped != 0 || len(cues) != len(bilingual) {
				t.Fatalf("%q must keep all cues: got %d, dropped %d", lang, len(cues), dropped)
			}
			for i := range bilingual {
				if cues[i].Text != bilingual[i].Text || cues[i].StartMs != bilingual[i].StartMs || cues[i].EndMs != bilingual[i].EndMs {
					t.Errorf("cue %d = %+v, want verbatim %+v", i, cues[i], bilingual[i])
				}
			}
		})
	}
	t.Run("ja keeps both kanji and kana lines", func(t *testing.T) {
		parsed := []indexing.ParsedCue{
			{StartMs: 1, EndMs: 2, Text: "人生で一番不幸なことは\n老いてから死ぬことだ"},
			{StartMs: 3, EndMs: 4, Text: "以前私は思っていました\nI used to think"},
			{StartMs: 5, EndMs: 6, Text: "I used to think"},
		}
		cues, dropped := extractCuesForLang(parsed, "ja")
		if dropped != 1 {
			t.Errorf("english-only cue must be dropped for ja, dropped=%d", dropped)
		}
		if len(cues) != 2 {
			t.Fatalf("cues = %+v", cues)
		}
		if want := "人生で一番不幸なことは\n老いてから死ぬことだ"; cues[0].Text != want {
			t.Errorf("cue 0 = %q, want %q", cues[0].Text, want)
		}
		if want := "以前私は思っていました"; cues[1].Text != want {
			t.Errorf("cue 1 = %q, want %q", cues[1].Text, want)
		}
	})
	t.Run("timing is preserved", func(t *testing.T) {
		cues, _ := extractCuesForLang(bilingual, "en")
		if cues[0].StartMs != 1000 || cues[0].EndMs != 3000 {
			t.Errorf("timing = %d-%d, want 1000-3000", cues[0].StartMs, cues[0].EndMs)
		}
	})
}

// parseSet: one bilingual source builds a zh set and an en set, each imported
// once, with each side's cue texts and counts correct.
func TestParseSetExtractsPerSetLanguage(t *testing.T) {
	f := newDetectFixture(t, "v.chs&eng.srt", bilingualSRT)
	opt := defaultScanOptions()
	opt.importLangs = "all"
	f.sync(t, opt)
	cid := f.onlyCandidate(t).ID
	sets, _ := f.sets.ListByVideo(context.Background(), 1, 1)
	if len(sets) != 2 {
		t.Fatalf("zh and en sets expected, got %+v", sets)
	}
	for i := range sets {
		if sets[i].SourceCandidateID == nil || *sets[i].SourceCandidateID != cid {
			t.Fatalf("both sets must point at the same candidate %d, got %+v", cid, sets[i])
		}
		if err := f.runner.parseSet(context.Background(), 1, &sets[i]); err != nil {
			t.Fatalf("parseSet(%s): %v", sets[i].Lang, err)
		}
	}
	cuesByLang := map[string][]indexing.Cue{}
	for i := range sets {
		cues, _ := f.cues.ListBySet(context.Background(), sets[i].ID)
		cuesByLang[sets[i].Lang] = cues
	}
	zh, en := cuesByLang["zh"], cuesByLang["en"]
	if len(zh) != 4 {
		t.Fatalf("zh set must keep all 4 cues (title included), got %d: %+v", len(zh), zh)
	}
	if len(en) != 3 {
		t.Fatalf("en set must have 3 cues (Chinese-only title dropped), got %d: %+v", len(en), en)
	}
	if want := []string{"以前我以为", "- 你好\n- 再见", "我老了\n是真的老了", "绿箭侠"}; !equalTexts(zh, want) {
		t.Errorf("zh cues = %q, want %q", textsOf(zh), want)
	}
	if want := []string{"I used to think that the worst thing in life", "- Hello\n- Goodbye", "I'm old"}; !equalTexts(en, want) {
		t.Errorf("en cues = %q, want %q", textsOf(en), want)
	}
	// Timings unchanged: the English set only marks "the time ranges that have
	// English"; the title's time range does not exist in the English set.
	if en[0].StartMs != 1000 || en[1].StartMs != 4000 || en[2].StartMs != 7000 {
		t.Errorf("en cue timing = %d/%d/%d, want 1000/4000/7000", en[0].StartMs, en[1].StartMs, en[2].StartMs)
	}
	for i := range sets {
		if got := scanGetSet(t, f.scanSubRepos, sets[i].ID); got.ImportState != library.ImportImported {
			t.Errorf("set %s must be imported, got %s", sets[i].Lang, got.ImportState)
		}
	}
}

// In-place detection at scan registration: a bilingual file → lang:multi:zh,en;
// under target only the en set is built; under all both.
func TestScanDetectsBilingualAndBuildsPerLanguage(t *testing.T) {
	for _, tc := range []struct {
		setting     string
		want        []string
		wantDefault string
	}{
		{"target", []string{"en"}, "en"},
		{"all", []string{"zh", "en"}, "zh"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			f := newDetectFixture(t, "v.srt", bilingualSRT)
			opt := defaultScanOptions()
			opt.importLangs = tc.setting
			f.sync(t, opt)
			c := f.onlyCandidate(t)
			if c.Lang != "" || c.Title != "lang:multi:zh,en" {
				t.Errorf("bilingual candidate: lang=%q title=%q, want lang=\"\" title=lang:multi:zh,en", c.Lang, c.Title)
			}
			assertLangs(t, setLangs(t, f.scanSubRepos), tc.want)
			sets, _ := f.sets.ListByVideo(context.Background(), 1, 1)
			for i := range sets {
				if sets[i].SourceCandidateID == nil || *sets[i].SourceCandidateID != c.ID {
					t.Errorf("set %s must point at the candidate, got %+v", sets[i].Lang, sets[i])
				}
				// The first set built in the list is the default: zh under all
				// (the higher share), en under target (zh not built).
				wantDefault := i == 0
				if sets[i].IsDefault != wantDefault {
					t.Errorf("set %s default=%v, want %v", sets[i].Lang, sets[i].IsDefault, wantDefault)
				}
			}
			if sets[0].Lang != tc.wantDefault {
				t.Errorf("default set = %s, want %s", sets[0].Lang, tc.wantDefault)
			}
		})
	}
}

// A Chinese-only file → lang written back as zh, one set built; no title marker
// (lang itself is the settled result). Under target zh is out of scope: no set,
// but lang is still written back.
func TestScanDetectsMonolingualAndWritesLang(t *testing.T) {
	f := newDetectFixture(t, "v.srt", chineseSRT)
	opt := defaultScanOptions()
	opt.importLangs = "all"
	f.sync(t, opt)
	c := f.onlyCandidate(t)
	if c.Lang != "zh" || c.Title != "" {
		t.Errorf("monolingual candidate: lang=%q title=%q, want zh / empty", c.Lang, c.Title)
	}
	assertLangs(t, setLangs(t, f.scanSubRepos), []string{"zh"})

	g := newDetectFixture(t, "v.srt", chineseSRT)
	g.sync(t, defaultScanOptions())
	if c := g.onlyCandidate(t); c.Lang != "zh" {
		t.Errorf("candidate lang must be detected regardless of import scope, got %q", c.Lang)
	}
	assertLangs(t, setLangs(t, g.scanSubRepos), nil)
}

// A symbols-only file → lang:undetected, no set (not even under all: no
// language, no set).
func TestScanUndetectedLanguageBuildsNoSet(t *testing.T) {
	f := newDetectFixture(t, "v.srt", symbolSRT)
	opt := defaultScanOptions()
	opt.importLangs = "all"
	f.sync(t, opt)
	c := f.onlyCandidate(t)
	if c.Lang != "" || c.Title != "lang:undetected" {
		t.Errorf("undetected candidate: lang=%q title=%q", c.Lang, c.Title)
	}
	assertLangs(t, setLangs(t, f.scanSubRepos), nil)
}

// Detection happens once: the second scan sees a title starting with "lang:"
// (or a non-empty lang) and does not read the file again.
func TestScanDetectsOncePerCandidate(t *testing.T) {
	for name, content := range map[string]string{"bilingual": bilingualSRT, "zh": chineseSRT, "und": symbolSRT} {
		t.Run(name, func(t *testing.T) {
			f := newDetectFixture(t, "v.srt", content)
			opt := defaultScanOptions()
			opt.importLangs = "all"
			f.sync(t, opt)
			if f.parser.parses != 1 {
				t.Fatalf("first scan must parse exactly once for detection, got %d", f.parser.parses)
			}
			f.parser.parses = 0
			f.sync(t, opt)
			if f.parser.parses != 0 {
				t.Errorf("second scan must not re-read the file for detection, parsed %d time(s)", f.parser.parses)
			}
		})
	}
}

// A read failure → no marker written, no set; retried on the next scan (once
// the file appears, detection succeeds and the set is built).
func TestScanDetectRetriesAfterReadFailure(t *testing.T) {
	f := newDetectFixture(t, "v.srt", bilingualSRT)
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	opt := defaultScanOptions()
	opt.importLangs = "all"
	f.sync(t, opt)
	c := f.onlyCandidate(t)
	if c.Lang != "" || c.Title != "" {
		t.Errorf("read failure must not write a detection mark: lang=%q title=%q", c.Lang, c.Title)
	}
	assertLangs(t, setLangs(t, f.scanSubRepos), nil)

	if err := os.WriteFile(f.path, []byte(bilingualSRT), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sync(t, opt)
	if c = f.onlyCandidate(t); c.Title != "lang:multi:zh,en" {
		t.Fatalf("retry must detect: %+v", c)
	}
	assertLangs(t, setLangs(t, f.scanSubRepos), []string{"zh", "en"})
}

// A parse failure → no marker, no set; the candidate is registered all the same.
func TestScanDetectSkipsOnParseFailure(t *testing.T) {
	f := newDetectFixture(t, "v.srt", bilingualSRT)
	f.runner.app.Parser = &failingParser{}
	opt := defaultScanOptions()
	opt.importLangs = "all"
	f.sync(t, opt)
	c := f.onlyCandidate(t)
	if c.Lang != "" || c.Title != "" {
		t.Errorf("parse failure must not write a detection mark: lang=%q title=%q", c.Lang, c.Title)
	}
	assertLangs(t, setLangs(t, f.scanSubRepos), nil)
}

// An external candidate with a non-empty title is not detected and the title is
// not overwritten: the title is the detection marker, and a title written by
// another source must not be treated as "not detected" and clobbered. lang
// stays empty with no verdict → no set even under all (external candidates with
// an empty lang are not auto-built).
func TestScanDetectKeepsExistingTitle(t *testing.T) {
	repos := newScanSubFixture(t)
	parser := &countingParser{SubtitleParser: infsub.NewParser()}
	p := writeSub(t, t.TempDir(), "v.srt", bilingualSRT, time.Now())
	id := scanInsertCandidate(t, repos.db, &library.SubtitleCandidate{
		OwnerID: 1, VideoID: 1, Kind: library.TrackKindExternal, Path: library.MediaPath(p),
		Format: "srt", Lang: "", Title: "SDH", CreatedAt: "2026", UpdatedAt: "2026",
	})
	r := newScanRunner(repos)
	r.app.Parser = parser
	v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
	found := &scanFoundVideo{path: string(v.Path), videoID: v.ID, subs: []scanFoundSub{{path: p, lang: ""}}}
	opt := defaultScanOptions()
	opt.importLangs = "all"
	if err := r.syncSubtitles(context.Background(), 1, v, found, nil, opt, nowISO()); err != nil {
		t.Fatal(err)
	}
	if parser.parses != 0 {
		t.Errorf("candidate with a title must not be read for detection, parsed %d time(s)", parser.parses)
	}
	c := scanGetCandidate(t, repos, id)
	if c.Lang != "" || c.Title != "SDH" {
		t.Errorf("existing title must be kept: lang=%q title=%q", c.Lang, c.Title)
	}
	assertLangs(t, setLangs(t, repos), nil)
}

// A candidate whose file name carries a language is not detected (lang
// non-empty); the title stays empty.
func TestScanSkipsDetectionWhenFilenameHasLang(t *testing.T) {
	f := newDetectFixture(t, "v.en.srt", bilingualSRT)
	f.sync(t, defaultScanOptions())
	if f.parser.parses != 0 {
		t.Errorf("candidate with a filename language must not be parsed for detection, got %d", f.parser.parses)
	}
	c := f.onlyCandidate(t)
	if c.Lang != "en" || c.Title != "" {
		t.Errorf("candidate: lang=%q title=%q, want en / empty", c.Lang, c.Title)
	}
	assertLangs(t, setLangs(t, f.scanSubRepos), []string{"en"})
}

// An embedded candidate is not extracted for detection: an empty ffprobe tag →
// und; under all an und set is built, under target none.
func TestScanEmbeddedWithoutLangStaysUnd(t *testing.T) {
	for _, tc := range []struct {
		setting string
		want    []string
	}{
		{"target", nil},
		{"all", []string{"und"}},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			repos := newScanSubFixture(t)
			parser := &countingParser{SubtitleParser: infsub.NewParser()}
			r := newScanRunner(repos)
			r.app.Parser = parser
			v, _ := infsq.NewVideoRepository(repos.db).Get(context.Background(), 1, 1)
			probe := &library.MediaProbe{SubtitleStreams: []library.ProbeSubtitleStream{{Index: 2, Codec: "subrip", Lang: ""}}}
			found := &scanFoundVideo{path: string(v.Path), videoID: v.ID}
			opt := defaultScanOptions()
			opt.importLangs, opt.indexEmbedded = tc.setting, true
			if err := r.syncSubtitles(context.Background(), 1, v, found, probe, opt, nowISO()); err != nil {
				t.Fatal(err)
			}
			if parser.parses != 0 {
				t.Errorf("embedded candidate must not be parsed for detection, parsed %d time(s)", parser.parses)
			}
			cands, _ := repos.candidates.ListByVideo(context.Background(), 1, 1)
			if len(cands) != 1 || cands[0].Lang != "" || cands[0].Title != "" {
				t.Fatalf("embedded candidate without lang must stay untouched: %+v", cands)
			}
			assertLangs(t, setLangs(t, repos), tc.want)
		})
	}
}

// candidateLanguages: a multilingual candidate returns its two languages in
// detection order; others return their lang (empty → und); a malformed title
// falls back to lang.
func TestCandidateLanguages(t *testing.T) {
	cases := []struct {
		title, lang string
		want        []string
	}{
		{"lang:multi:zh,en", "", []string{"zh", "en"}},
		{"lang:multi:en,zh", "", []string{"en", "zh"}},
		{"lang:undetected", "", []string{"und"}},
		{"", "", []string{"und"}},
		{"", "en", []string{"en"}},
		{"SDH", "en", []string{"en"}},
		{"lang:multi:zh", "", []string{"und"}},       // incomplete list
		{"lang:multi:zh,en", "ja", []string{"ja"}},   // non-empty lang wins
		{"lang:multi:,en", "", []string{"und"}},      // empty item
		{"lang:multi:zh,en,ja", "", []string{"und"}}, // more than two: not our format, fall back
	}
	for _, tc := range cases {
		got := candidateLanguages(&library.SubtitleCandidate{Title: tc.title, Lang: tc.lang})
		if len(got) != len(tc.want) {
			t.Errorf("candidateLanguages(title=%q lang=%q) = %v, want %v", tc.title, tc.lang, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("candidateLanguages(title=%q lang=%q) = %v, want %v", tc.title, tc.lang, got, tc.want)
			}
		}
	}
}

// detectCandidateLangResult: the three branches of the line-share rule (pure
// function).
func TestDetectCandidateLangResult(t *testing.T) {
	cue := func(text string) indexing.ParsedCue { return indexing.ParsedCue{Text: text} }
	cases := []struct {
		name      string
		parsed    []indexing.ParsedCue
		wantLang  string
		wantTitle string
	}{
		{"empty", nil, "", "lang:undetected"},
		{"symbols only", []indexing.ParsedCue{cue("♪\n■")}, "", "lang:undetected"},
		{"pure chinese with symbol lines", []indexing.ParsedCue{cue("以前我以为\n♪\n人生最不幸的事\n■")}, "zh", ""},
		// Lines, not letters: 2 Chinese lines vs 2 long English lines (letters far
		// outnumber the Chinese characters; DetectLangOf on the whole text says en)
		// → still bilingual. With equal line counts the tag order decides (en
		// first) — real data has a Latin share of 0.46–0.52, so ties and reversals
		// both happen.
		{"bilingual by line count not letter count", []indexing.ParsedCue{
			cue("以前我以为\nI used to think that the worst thing in life was ending up all alone"),
			cue("是孤独终老\nIt's not. The worst thing in life is ending up with people who make you feel all alone"),
		}, "", "lang:multi:en,zh"},
		{"three languages → undetected (only two expected)", []indexing.ParsedCue{
			cue("以前我以为\nI used to think\n以前私は思っていました"),
			cue("人生最不幸的事\nthe worst thing\n人生で一番不幸なことは"),
			cue("是孤独终老\nis being alone\n老いてから死ぬことだ"),
		}, "", "lang:undetected"},
		// A Japanese sentence mixing kanji and kana: counting a single script
		// would split it into han / kana halves and misjudge it as bilingual; a
		// line with kana counts as ja as a whole.
		{"japanese kanji+kana lines count as ja, not a zh/ja mix", []indexing.ParsedCue{
			cue("人生で一番不幸なことは\n老いてから死ぬことだ"),
			cue("私は以前思っていました\nそれは間違いだった"),
		}, "ja", ""},
		{"majority chinese with a few english names → single zh", []indexing.ParsedCue{
			cue("绿箭侠\nOliver Queen"), cue("第一集"), cue("他回来了\n他是\nthe hood"),
			cue("第二集"), cue("第三集"), cue("第四集"), cue("第五集"), cue("第六集"),
		}, "zh", ""},
		{"zh/ja bilingual", []indexing.ParsedCue{
			cue("以前我以为\n以前私は思っていました"),
			cue("人生最不幸的事\n人生で一番不幸なことは"),
		}, "", "lang:multi:ja,zh"}, // equal counts: tag order, ja first
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lang, title := detectCandidateLangResult(tc.parsed)
			if lang != tc.wantLang || title != tc.wantTitle {
				t.Errorf("got lang=%q title=%q, want lang=%q title=%q", lang, title, tc.wantLang, tc.wantTitle)
			}
		})
	}
}
