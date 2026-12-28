// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// syncSubtitles synchronizes a video's subtitle candidates and builds sets per
// the import languages.
//
// Three steps, the order matters:
//  1. Register the candidates discovered this time (external ones from the
//     pairing result, embedded ones from the probe result). An identity match
//     only refreshes the source facts (Lang / Title / Format / file stats); a
//     changed source file only sets source_changed — not pending, no
//     re-parse: re-importing is the user's explicit action;
//     1b. a candidate with an empty lang gets its language detected in place
//     (detectCandidateLang) — step 3 builds sets from the detection result;
//  2. External candidates of this video in the library but not discovered this
//     time are deleted. The set's source_candidate_id is nulled by the foreign
//     key; the set and its cues stay (a subtitle the user calibrated does not
//     vanish because its file is temporarily gone). Embedded candidates are
//     only synchronized when there is a probe result — without one it is
//     unknown whether the stream still exists; uploaded candidates are not
//     discovered by the scan and are never touched;
//  3. Automatic import: walk the candidates in preference order and build a
//     set (pending) for every language within the import scope that has no set
//     yet.
//
// Whether the video is unchanged does not matter here: an external subtitle is a
// separate file that may be added / changed / deleted while the video is not,
// so every video goes through the same complete flow.
func (r *JobRunner) syncSubtitles(ctx context.Context, owner domain.OwnerID, v *library.Video,
	f *scanFoundVideo, probe *library.MediaProbe, opt scanOptions, now string) error {

	discovered := discoveredCandidates(v, f, probe, opt.targetLang)
	existing, err := r.app.Repos.Candidates.ListByVideo(ctx, owner, v.ID)
	if err != nil {
		return err
	}

	// 1. Register candidates.
	scoreByID := map[int64]int{}
	for _, d := range discovered {
		if e := findCandidate(existing, d.cand); e != nil {
			if err := r.refreshCandidate(ctx, e, d.cand, now); err != nil {
				return err
			}
			scoreByID[e.ID] = d.score
			continue
		}
		c := *d.cand
		c.CreatedAt, c.UpdatedAt = now, now
		if err := r.app.Repos.Candidates.Save(ctx, &c); err != nil {
			return err
		}
		// Newly registered this time also counts as "existing", so step 2
		// leaves it alone.
		existing = append(existing, c)
		scoreByID[c.ID] = d.score
	}

	// 1b. Language detection: an external candidate with empty lang and empty
	// title gets its language decided from its source, line by line (detection
	// sits after registration and before the automatic import: autoImport builds
	// sets from the detected language).
	for i := range existing {
		e := &existing[i]
		if _, ok := scoreByID[e.ID]; !ok {
			continue
		}
		if e.Kind != library.TrackKindExternal || e.Lang != "" || e.Title != "" {
			continue
		}
		if err := r.detectCandidateLang(ctx, e, now); err != nil {
			return err
		}
	}

	// 2. Delete the vanished candidates.
	for i := range existing {
		e := &existing[i]
		if _, ok := scoreByID[e.ID]; ok {
			continue
		}
		if e.Kind == library.TrackKindUploaded || (e.Kind == library.TrackKindEmbedded && probe == nil) {
			continue
		}
		if err := r.app.Repos.Candidates.Delete(ctx, owner, e.ID); err != nil {
			return err
		}
	}

	// 3. Automatic import (candidates and sets are re-read from the database:
	// step 2's deletions have taken effect).
	cands, err := r.app.Repos.Candidates.ListByVideo(ctx, owner, v.ID)
	if err != nil {
		return err
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return candidateBefore(&cands[i], scoreByID[cands[i].ID], &cands[j], scoreByID[cands[j].ID])
	})
	return r.autoImport(ctx, owner, v.ID, cands, probe != nil, opt, now)
}

// discoveredCandidate is one candidate discovered by this scan plus its pairing
// score (external via ScoreCandidates; embedded is always 0 — it takes no part
// in file-name pairing and is ordered only by source type and path).
type discoveredCandidate struct {
	cand  *library.SubtitleCandidate
	score int
}

// discoveredCandidates turns the pairing result and the probe result into
// candidate records (not persisted, ID 0). External candidates carry the file
// stats (size/mtime); embedded candidates keep NULL stats — those belong to the
// container file and follow the containing video's change verdict, they are not
// stat'ed separately.
func discoveredCandidates(v *library.Video, f *scanFoundVideo, probe *library.MediaProbe, targetLang string) []discoveredCandidate {
	var out []discoveredCandidate
	if len(f.subs) > 0 {
		pairing := make([]library.Candidate, len(f.subs))
		for i, s := range f.subs {
			pairing[i] = library.Candidate{Filename: filepath.Base(s.path), Lang: s.lang}
		}
		scores := library.ScoreCandidates(library.PairingInput{
			VideoFilename: v.Filename,
			Candidates:    pairing,
			TargetLang:    targetLang,
		})
		for _, sc := range scores {
			sub := f.subs[sc.Index]
			c := &library.SubtitleCandidate{
				OwnerID: v.OwnerID,
				VideoID: v.ID,
				Kind:    library.TrackKindExternal,
				Path:    library.MediaPath(sub.path).Normalize(),
				Format:  extFormat(sub.path),
				Lang:    library.NormalizeLang(sub.lang),
			}
			// No stats when the file is temporarily unreadable: the stats
			// already in the library are not overwritten (otherwise "temporarily
			// unreachable" would be misjudged as "source changed").
			if st, err := os.Stat(sub.path); err == nil {
				size, mtime := st.Size(), st.ModTime().UnixMilli()
				c.Size, c.MtimeMs = &size, &mtime
			}
			out = append(out, discoveredCandidate{cand: c, score: sc.Score})
		}
	}
	if probe != nil {
		for _, stream := range probe.SubtitleStreams {
			si := stream.Index
			format := "ass"
			switch stream.Codec {
			case "subrip", "srt":
				format = "srt"
			case "webvtt":
				format = "vtt"
			}
			out = append(out, discoveredCandidate{cand: &library.SubtitleCandidate{
				OwnerID:     v.OwnerID,
				VideoID:     v.ID,
				Kind:        library.TrackKindEmbedded,
				Path:        v.Path,
				StreamIndex: &si,
				Format:      format,
				Lang:        library.NormalizeLang(stream.Lang),
				Title:       stream.Title,
			}})
		}
	}
	return out
}

// refreshCandidate refreshes an existing candidate with the facts discovered
// this time: Lang / Title are overwritten only with non-empty discovered values
// (an empty value never wipes existing information), Format is overwritten
// outright; a changed file stat of an external candidate sets source_changed
// and refreshes the stats. Candidates carry no user-level facts, so there is
// nothing "not to overwrite" here — the user's calibration lives on the set.
func (r *JobRunner) refreshCandidate(ctx context.Context, e *library.SubtitleCandidate, d *library.SubtitleCandidate, now string) error {
	changed := false
	if d.Lang != "" && e.Lang != d.Lang {
		e.Lang = d.Lang
		changed = true
	}
	if d.Title != "" && e.Title != d.Title {
		e.Title = d.Title
		changed = true
	}
	if e.Format != d.Format {
		e.Format = d.Format
		changed = true
	}
	if d.Size != nil && d.MtimeMs != nil && library.CompareSubtitleFile(e, *d.Size, *d.MtimeMs) == library.VerdictChanged {
		e.Size, e.MtimeMs = d.Size, d.MtimeMs
		e.SourceChanged = true
		changed = true
	}
	if !changed {
		return nil
	}
	e.UpdatedAt = now
	return r.app.Repos.Candidates.Save(ctx, e)
}

// Language-detection markers in the candidate title (see detectCandidateLang).
// The "lang:" prefix tells a detection result apart from an embedded stream's
// title: a title starting with it was written by this system, not by the user
// or ffprobe.
const (
	// detectedTitlePrefix is the "detected" marker prefix. The detection result
	// goes into title rather than a new column: the schema stays untouched, and
	// title was an idle field for external candidates anyway.
	detectedTitlePrefix = "lang:"
	// detectedMultiPrefix marks a multilingual candidate: followed by the
	// language list in descending share order (lang:multi:zh,en).
	detectedMultiPrefix = detectedTitlePrefix + "multi:"
	// detectedUndetected marks a candidate whose language could not be detected
	// (symbols only, ...).
	detectedUndetected = detectedTitlePrefix + "undetected"
	// detectSingleShare is the line-share threshold for "single language": one
	// script's line share >= 80%.
	detectSingleShare = 0.8
	// detectMultiShare is the line-share threshold for "multilingual": two
	// scripts both >= 20% count as bilingual.
	detectMultiShare = 0.2
)

// detectCandidateLang detects the language of an external candidate whose lang
// and title are both empty, in place, and writes the result back to the
// candidate (reading / decoding / parsing all happen outside a transaction; only
// the final candidate Save is a write).
//
// Why detect synchronously during the scan: the language decides how many sets
// are built and what their lang is, and the sets are built in the very next
// step of this scan (autoImport). Not deciding the language here would mean
// building an und set first and then fixing its lang with a follow-up job,
// dealing with index collisions — that self-healing only serves old data; new
// data should never produce it in the first place.
//
// Why by **line share** rather than letter count: in a bilingual "Chinese⏎English"
// cue an English sentence has roughly twice the letters of the Chinese
// characters, so counting letters over the whole file makes Latin dominate —
// 193 bilingual tracks would all be judged en (that is exactly what DetectLangOf
// returns on the whole text). So the language is decided per line (within a
// single line the letters are of one script, DetectLangOf is accurate at this
// granularity, kana correction included), and then shares are counted by
// **lines**: Chinese and English each half, matching the actual composition.
// Undecidable lines (blank, digits / punctuation / ♪ only) are left out of the
// denominator, otherwise subtitles with many effect lines get diluted below
// detection.
//
// Three outcomes:
//   - one language >= 80% → single language: the candidate's Lang is written
//     back and the automatic import builds one set as usual;
//   - exactly two languages both >= 20% → multilingual: Lang stays empty, Title
//     records lang:multi:<a>,<b> (descending share), autoImport builds one set
//     per language;
//   - otherwise → Title records lang:undetected, Lang stays empty, no set.
//
// "Detected" lives in the title: later scans see a non-empty title and skip
// (a single-language candidate has an empty title but a non-empty lang),
// otherwise every scan would read every unknown-language file for nothing. On a
// read / parse failure no marker is written, only a log — the next scan retries.
// Only called for external candidates with both lang and title empty: embedded
// candidates are expensive to extract, their lang is the ffprobe tag (empty →
// und); a non-empty title was written by someone else (ffprobe's stream title)
// and must not be overwritten by a detection result.
func (r *JobRunner) detectCandidateLang(ctx context.Context, e *library.SubtitleCandidate, now string) error {
	data, err := r.readCandidateSource(ctx, e)
	if err != nil {
		r.logWarn("candidate language detection skipped: source unreadable", "candidate", e.ID, "err", err)
		return nil
	}
	text, _, err := r.app.Detector.DetectAndDecode(data)
	if err != nil {
		r.logWarn("candidate language detection skipped: decoding failed", "candidate", e.ID, "err", err)
		return nil
	}
	parsed, err := r.app.Parser.Parse(e.Format, []byte(text))
	if err != nil {
		r.logWarn("candidate language detection skipped: parse failed", "candidate", e.ID, "err", err)
		return nil
	}
	e.Lang, e.Title = detectCandidateLangResult(parsed)
	e.UpdatedAt = now
	return r.app.Repos.Candidates.Save(ctx, e)
}

// detectCandidateLangResult is the pure part of the language detection: it
// decides the language of every line of every cue (DetectLangOf at single-line
// granularity = the dominant script's language, a line with kana is ja — a
// Japanese sentence mixes kanji and kana, counting a single script would split
// Japanese into han and kana halves and misjudge it as a zh/ja pair), then
// counts the line shares per language. Returns the lang and title to write to
// the candidate (non-empty lang = single language; with an empty lang the title
// is the multi / undetected marker).
func detectCandidateLangResult(parsed []indexing.ParsedCue) (lang, title string) {
	counts := map[string]int{}
	total := 0
	for _, pc := range parsed {
		for _, line := range strings.Split(pc.Text, "\n") {
			l := library.DetectLangOf(line)
			if l == "" {
				continue
			}
			counts[l]++
			total++
		}
	}
	if total == 0 {
		return "", detectedUndetected
	}
	// Descending by line count; ties by language tag ascending, so the same file
	// always yields the same detection.
	type share struct {
		lang  string
		lines int
	}
	shares := make([]share, 0, len(counts))
	for l, n := range counts {
		shares = append(shares, share{l, n})
	}
	sort.Slice(shares, func(i, j int) bool {
		if shares[i].lines != shares[j].lines {
			return shares[i].lines > shares[j].lines
		}
		return shares[i].lang < shares[j].lang
	})
	if float64(shares[0].lines)/float64(total) >= detectSingleShare {
		return shares[0].lang, ""
	}
	multi := 0
	for _, sh := range shares {
		if float64(sh.lines)/float64(total) >= detectMultiShare {
			multi++
		}
	}
	if multi == 2 {
		return "", detectedMultiPrefix + shares[0].lang + "," + shares[1].lang
	}
	return "", detectedUndetected
}

// multilingualLangs parses the language list of a multilingual candidate
// (title = lang:multi:<a>,<b>, a has the higher share). Only an empty lang with
// an intact marker counts as multilingual: a non-empty lang wins; a malformed
// marker (a missing item / more than two) was not written by this system and is
// treated as an ordinary candidate.
func multilingualLangs(c *library.SubtitleCandidate) (a, b string, ok bool) {
	if c.Lang != "" {
		return "", "", false
	}
	list, has := strings.CutPrefix(c.Title, detectedMultiPrefix)
	if !has {
		return "", "", false
	}
	a, b, ok = strings.Cut(list, ",")
	if !ok || a == "" || b == "" || strings.Contains(b, ",") {
		return "", "", false
	}
	return a, b, true
}

// candidateLanguages parses a candidate's language list: a multilingual
// candidate returns its two languages in detection order (higher share first);
// any other candidate has just its own lang (empty → und). The caller
// (autoImport) checks the import scope once per language in the list.
func candidateLanguages(c *library.SubtitleCandidate) []string {
	if a, b, ok := multilingualLangs(c); ok {
		return []string{a, b}
	}
	return []string{library.NormalizeLangOrUndetermined(c.Lang)}
}

// candidateBefore is the preference order when several candidates share a
// language and only one set is built: external > uploaded > embedded
// (TrackKind), then the higher pairing score, then format quality (srt/vtt
// before ass/ssa — ASS parsing is degraded, see library.FormatQuality), then
// path lexicographically (embedded candidates share a path, then by stream
// number). Format quality comes before path: otherwise "a.ass" would beat
// "b.srt" on lexicographic order alone.
func candidateBefore(a *library.SubtitleCandidate, scoreA int, b *library.SubtitleCandidate, scoreB int) bool {
	if ra, rb := kindRank(a.Kind), kindRank(b.Kind); ra != rb {
		return ra < rb
	}
	if scoreA != scoreB {
		return scoreA > scoreB
	}
	if qa, qb := library.FormatQuality(a.Format), library.FormatQuality(b.Format); qa != qb {
		return qa < qb
	}
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	return streamIndexOf(a) < streamIndexOf(b)
}

func kindRank(k library.TrackKind) int {
	switch k {
	case library.TrackKindExternal:
		return 0
	case library.TrackKindUploaded:
		return 1
	default:
		return 2
	}
}

func streamIndexOf(c *library.SubtitleCandidate) int {
	if c.StreamIndex == nil {
		return -1
	}
	return *c.StreamIndex
}

// autoImport builds a set (pending) for every in-scope candidate whose language
// has no set yet. cands must already be sorted by candidateBefore. Embedded
// candidates take part only when scan.indexEmbedded is on and there is a probe
// result this time — without a probe result the embedded candidates left in the
// library may long be gone from the file and must not build a set.
// A multilingual candidate (candidateLanguages returning several languages)
// builds one set per in-scope language of the list, all with
// SourceCandidateID pointing at the same candidate; the import scope is decided
// per language (importLanguagesAllows unchanged) — that is what the user wants:
// learning English builds only the English set; under target a bilingual
// candidate builds only the en set, the Chinese set is only built by a rescan
// whose scan.importLanguages covers zh.
// An external candidate with an empty lang that is not multilingual means the
// detection at registration reached no verdict (undetectable, or the read failed
// so detection has not run): no set — an und set is useless for lemmas and for
// learning; wait for the next scan's successful detection. Uploaded and
// embedded candidates do not go through detection; an empty lang is judged as
// und as before (a user upload, or an untagged ffprobe stream, building an und
// set under all is existing behaviour). When the video has no default set yet,
// the first set built here becomes the default (the top-ranked candidate's
// first language — the higher-share one of a multilingual candidate).
func (r *JobRunner) autoImport(ctx context.Context, owner domain.OwnerID, videoID int64,
	cands []library.SubtitleCandidate, haveProbe bool, opt scanOptions, now string) error {

	sets, err := r.app.Repos.Sets.ListByVideo(ctx, owner, videoID)
	if err != nil {
		return err
	}
	hasDefault := hasDefaultSet(sets)
	created := 0
	for i := range cands {
		c := &cands[i]
		if c.Kind == library.TrackKindEmbedded && (!opt.indexEmbedded || !haveProbe) {
			continue
		}
		if _, _, multi := multilingualLangs(c); c.Kind == library.TrackKindExternal && c.Lang == "" && !multi {
			continue
		}
		for _, lang := range candidateLanguages(c) {
			if !importLanguagesAllows(opt.importLangs, lang, opt.targetLang) {
				continue
			}
			if hasSetLang(sets, lang) {
				continue
			}
			s := &library.SubtitleSet{
				OwnerID:           owner,
				VideoID:           videoID,
				Lang:              lang,
				SourceCandidateID: &c.ID,
				ImportState:       library.ImportPending,
				CreatedAt:         now,
				UpdatedAt:         now,
			}
			if !hasDefault && created == 0 {
				s.IsDefault = true
			}
			if err := r.app.Repos.Sets.Save(ctx, s); err != nil {
				return fmt.Errorf("auto import set (lang %s, candidate %d): %w", lang, c.ID, err)
			}
			sets = append(sets, *s)
			created++
		}
	}
	return nil
}

func hasSetLang(sets []library.SubtitleSet, lang string) bool {
	for i := range sets {
		if sets[i].Lang == lang {
			return true
		}
	}
	return false
}

// importLanguagesAllows tells whether a candidate language is within the
// automatic import scope (setting scan.importLanguages).
//
// setting is the raw setting value: target → import the target language and the
// language-unknown candidates; all → import everything; otherwise split by
// comma and compare each item after NormalizeLang (the settings write already
// validated that no item is empty or target / all).
//
// An empty lang (the file name yields no language) is imported under target
// too. A candidate whose lang is empty at registration has already been
// detected in place (see detectCandidateLang: single language written back to
// lang, bilingual recorded as lang:multi), so what autoImport passes in is a
// normalized non-empty tag — und is not imported under target: an external
// candidate whose language cannot be detected builds no set and waits for the
// next successful detection, which is cleaner than landing an und set first and
// changing it. The empty-lang branch only matters to direct callers (the
// function contract is kept). An explicit list does not import the empty
// language: the user wrote a concrete language list, and "undetermined" is not
// in it.
//
// A multilingual candidate is judged per language (autoImport calls this once per
// item of candidateLanguages): under target a bilingual candidate builds only
// the en set — learning English builds only the English set, that is what the
// user wants; the Chinese set is only built by rescanning once with
// scan.importLanguages set to all (or a list that includes zh).
func importLanguagesAllows(setting, lang, targetLang string) bool {
	switch setting {
	case "target":
		return lang == "" || lang == targetLang
	case "all":
		return true
	}
	for _, item := range strings.Split(setting, ",") {
		if l := library.NormalizeLang(item); l != "" && l == lang {
			return true
		}
	}
	return false
}
