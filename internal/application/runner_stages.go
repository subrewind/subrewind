// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// runReindex is the base indexing stage (import): it processes the sets whose
// import_state = pending. A set that fails to parse is only marked failed (the
// reason goes into import_error); the job is not interrupted. Excluded sets are
// imported like any other — excluded only affects search, not the building of
// the data source.
func (r *JobRunner) runReindex(ctx context.Context, h JobHandle) error {
	owner := domain.OwnerID(h.Owner())
	sets, err := r.listPendingSets(ctx, owner, h.Scope())
	if err != nil {
		return err
	}
	total := len(sets)
	failed := 0
	for i := range sets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s := &sets[i]
		h.SetProgress(float64(i)/float64(total), "parsing "+setLabel(s))
		if err := r.parseSet(ctx, owner, s); err != nil {
			r.logWarn("subtitle set parse failed", "id", s.ID, "err", err)
			// The failed state is persisted on its own (not inside parseSet's
			// transaction: a failure there rolls back, here the failure must be
			// recorded).
			s.ImportState = library.ImportFailed
			s.ImportError = err.Error()
			s.UpdatedAt = nowISO()
			if err := r.app.Repos.Sets.Save(ctx, s); err != nil {
				return err
			}
			failed++
		}
	}
	h.SetProgress(1, reindexDetail(total, failed))
	// The lemma stage is queued even when nothing was imported. A run that was
	// interrupted after the import leaves cues without lemmas behind, and with
	// no pending set left there would be nothing to trigger the catch-up: the
	// directory would stay half-indexed with no button able to finish it.
	if auto, _ := r.autoNext(ctx, owner); auto {
		if _, err := r.app.Jobs.CreateLemmatize(ctx, owner, h.Scope()); err == nil {
			r.logInfo("auto-next: lemmatize queued")
		} else {
			r.logWarn("auto-next: lemmatize not queued", "err", err)
		}
	}
	return nil
}

// reindexDetail is the job's final progress line. A set that fails to parse does
// not fail the job — the reason is in import_error and in the log — so the count
// is reported here rather than in the job's error.
func reindexDetail(total, failed int) string {
	switch {
	case total == 0:
		return "no pending subtitle sets"
	case failed == 0:
		return fmt.Sprintf("imported %d subtitle sets", total)
	default:
		return fmt.Sprintf("imported %d subtitle sets, %d failed", total-failed, failed)
	}
}

// listPendingSets collects the sets whose import_state = pending, filtered by
// the job scope (directory / video). The scope is judged by the directory of the
// set's video; videos without a local source (directory_id NULL) and removed
// videos are outside the import scope — the former have no local source, the
// latter's file is gone.
func (r *JobRunner) listPendingSets(ctx context.Context, owner domain.OwnerID, scope JobScope) ([]library.SubtitleSet, error) {
	pending, err := r.app.Repos.Sets.ListPendingImport(ctx, owner)
	if err != nil {
		return nil, err
	}
	if len(scope.DirectoryIDs) == 0 && len(scope.VideoIDs) == 0 {
		return pending, nil
	}
	videos, err := listAllVideos(ctx, r.app.Repos.Videos, owner)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]library.Video, len(videos))
	for _, v := range videos {
		byID[v.ID] = v
	}
	var out []library.SubtitleSet
	for _, s := range pending {
		v, ok := byID[s.VideoID]
		// Defensive: a set whose video has no directory (directory_id NULL) or is
		// removed is not in the import scope.
		if !ok || v.DirectoryID == nil || v.State == library.VideoRemoved {
			continue
		}
		if len(scope.DirectoryIDs) > 0 && !containsInt64(scope.DirectoryIDs, *v.DirectoryID) {
			continue
		}
		if len(scope.VideoIDs) > 0 && !containsInt64(scope.VideoIDs, v.ID) {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// parseSet parses one set's source into cues and writes them (delete old →
// insert → mark).
//
// Reading the file / extracting the stream / decoding / parsing all happen
// **outside** the transaction (slow operations that must not hold SQLite's only
// write connection), so a failure here never touches the old cues; the writes
// afterwards (delete old cues → insert new cues → refresh the candidate stats →
// mark the set imported) share one transaction: any step failing rolls the whole
// thing back, so no half state like "old cues deleted, new ones not inserted"
// or "cues swapped, set still pending" is left behind.
// The transaction granularity is **one set**, not the whole reindex job — the
// job may run for tens of minutes; committing per set leaves the remaining sets
// pending after a crash and the next job continues the import. Do not wrap the
// transaction around the job.
func (r *JobRunner) parseSet(ctx context.Context, owner domain.OwnerID, s *library.SubtitleSet) error {
	if s.SourceCandidateID == nil {
		return fmt.Errorf("subtitle set has no source candidate")
	}
	c, err := r.app.Repos.Candidates.Get(ctx, owner, *s.SourceCandidateID)
	if err != nil {
		return fmt.Errorf("source candidate: %w", err)
	}
	data, err := r.readCandidateSource(ctx, c)
	if err != nil {
		return err
	}
	text, _, err := r.app.Detector.DetectAndDecode(data)
	if err != nil {
		return fmt.Errorf("encoding: %w", err)
	}
	parsed, err := r.app.Parser.Parse(c.Format, []byte(text))
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	cues, dropped := extractCuesForLang(parsed, s.Lang)
	for i := range cues {
		cues[i].SetID = s.ID
	}
	if dropped > 0 {
		r.logInfo("subtitle set import dropped cues without target-script lines",
			"set", s.ID, "lang", s.Lang, "dropped", dropped, "kept", len(cues))
	}
	// A successful import means the source is now consistent with the library:
	// clear source_changed and refresh the file stats (stat outside the
	// transaction), otherwise the next rescan compares the old stats again,
	// judges "source changed" and sets the flag right back.
	refreshed := *c
	refreshed.SourceChanged = false
	if c.Kind != library.TrackKindEmbedded {
		if st, err := os.Stat(string(c.Path)); err == nil {
			size, mtime := st.Size(), st.ModTime().UnixMilli()
			refreshed.Size, refreshed.MtimeMs = &size, &mtime
		}
	}
	now := nowISO()
	return r.app.Repos.Tx.WithTx(ctx, func(tctx context.Context) error {
		if err := r.app.Repos.Cues.DeleteBySet(tctx, s.ID); err != nil {
			return err
		}
		// Lemma fields are left at zero: cues are inserted without lemma data and
		// the lemma jobs fill them in later.
		if err := r.app.Repos.Cues.InsertBatch(tctx, s.ID, cues); err != nil {
			return err
		}
		if c.SourceChanged || !sameStats(c, &refreshed) {
			refreshed.UpdatedAt = now
			if err := r.app.Repos.Candidates.Save(tctx, &refreshed); err != nil {
				return err
			}
		}
		s.ImportState = library.ImportImported
		s.ImportError = ""
		s.ImportedAt = now
		s.UpdatedAt = now
		return r.app.Repos.Sets.Save(tctx, s)
	})
}

// extractCuesForLang extracts the lines of the set's language from the parse
// result: each cue keeps only the lines of LangScript(lang)'s script; a cue that
// ends up empty is dropped and counted. The returned cues carry no SetID; the
// caller fills it in per set.
//
// Why extract per set language: a cue of a bilingual subtitle looks like
// "Chinese⏎English"; the same source builds a zh set (Chinese lines only) and
// an en set (English lines only). The English set only marks "the time ranges
// that have English" — a Chinese-only cue (title, credits) has no English line
// and being dropped whole from the English set is the expected behaviour, not
// data loss.
//
// With lang und / an unknown language the text is written in full: there is no
// target script to extract, and writing everything at least loses no content.
func extractCuesForLang(parsed []indexing.ParsedCue, lang string) (cues []indexing.Cue, dropped int) {
	script := library.LangScript(lang)
	cues = make([]indexing.Cue, 0, len(parsed))
	for _, pc := range parsed {
		text := pc.Text
		if script != library.ScriptUnknown {
			text = library.ExtractScriptLines(pc.Text, script)
			if text == "" {
				dropped++
				continue
			}
		}
		cues = append(cues, indexing.Cue{StartMs: pc.StartMs, EndMs: pc.EndMs, Text: text})
	}
	return cues, dropped
}

// readCandidateSource reads a candidate's raw subtitle bytes: external /
// uploaded read the file directly, embedded extracts the stream from the video.
func (r *JobRunner) readCandidateSource(ctx context.Context, c *library.SubtitleCandidate) ([]byte, error) {
	switch c.Kind {
	case library.TrackKindExternal, library.TrackKindUploaded:
		if c.Path == "" {
			return nil, fmt.Errorf("candidate %d has empty path", c.ID)
		}
		b, err := os.ReadFile(string(c.Path))
		if err != nil {
			return nil, fmt.Errorf("read subtitle: %w", err)
		}
		return b, nil
	case library.TrackKindEmbedded:
		if c.Path == "" || c.StreamIndex == nil {
			return nil, fmt.Errorf("embedded candidate %d needs video path and stream index", c.ID)
		}
		b, err := r.app.Extractor.ExtractSubtitleStream(ctx, string(c.Path), *c.StreamIndex, c.Format)
		if err != nil {
			return nil, fmt.Errorf("extract: %w", err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unknown candidate kind %q", c.Kind)
	}
}

// sameStats tells whether two candidates' file stats are equal (NULL and non-
// NULL count as different).
func sameStats(a, b *library.SubtitleCandidate) bool {
	if (a.Size == nil) != (b.Size == nil) || (a.MtimeMs == nil) != (b.MtimeMs == nil) {
		return false
	}
	if a.Size != nil && *a.Size != *b.Size {
		return false
	}
	if a.MtimeMs != nil && *a.MtimeMs != *b.MtimeMs {
		return false
	}
	return true
}

// setLabel is the set's name in the progress detail (language + id). The source
// candidate is not looked up: a progress string is not worth another read.
func setLabel(s *library.SubtitleSet) string {
	return fmt.Sprintf("%s (set %d)", s.Lang, s.ID)
}

// ErrLemmaEngineChanged: the lemma engine switched in the middle of a lemma
// indexing job (language service crashed → processor degraded). The job fails
// and the lemmaProcessor identity is not updated, so no mixed index is produced
// (first half spaCy lemmas, second half raw text) — and one the consistency
// check could not even detect.
var ErrLemmaEngineChanged = errors.New("lemma engine changed during indexing")

// runRebuildLemma is the lemma indexing stage: clear every lemma → regenerate →
// write the processor identity. Engine-switch protection: see
// ErrLemmaEngineChanged and lemmatizeLang.
func (r *JobRunner) runRebuildLemma(ctx context.Context, h JobHandle) error {
	owner := domain.OwnerID(h.Owner())
	if err := r.app.Repos.Cues.ClearAllLemma(ctx); err != nil {
		return err
	}
	sett, err := r.app.Settings.LoadMap(ctx, owner)
	if err != nil {
		return err
	}
	targetLang := sett[string(settings.KeyTargetLanguage)]
	// The engine identity at the start (a language-service crash mid-job makes
	// the Identity change).
	startIdentity := r.activeIdentity(targetLang)
	for _, tag := range language.Active().Tags() {
		if targetLang != "" && string(tag) != targetLang {
			continue
		}
		proc, ok := language.Active().Get(tag)
		if !ok {
			continue
		}
		if err := r.lemmatizeLang(ctx, h, string(tag), proc, startIdentity); err != nil {
			return err
		}
	}
	if err := r.app.Settings.Put(ctx, owner, settingsKeyLemma, r.activeIdentity(targetLang), nowISO()); err != nil {
		return err
	}
	return nil
}

// activeIdentity returns the identity of lang's current processor; the empty
// string when no processor is registered.
func (r *JobRunner) activeIdentity(lang string) string {
	if proc, ok := language.Active().Get(language.Tag(lang)); ok {
		return proc.Identity()
	}
	return ""
}

func (r *JobRunner) lemmatizeLang(ctx context.Context, h JobHandle, lang string, proc language.Processor, startIdentity string) error {
	total, err := r.app.Repos.Cues.CountRemainingLemma(ctx, lang)
	if err != nil {
		return err
	}
	if total == 0 {
		return nil
	}
	processed := int64(0)
	afterID := int64(0)
	const batchSize = 500
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The engine identity is compared before every batch.
		if cur := proc.Identity(); cur != startIdentity {
			return fmt.Errorf("%w: %s → %s", ErrLemmaEngineChanged, startIdentity, cur)
		}
		cues, err := r.app.Repos.Cues.ListPendingLemma(ctx, lang, afterID, batchSize)
		if err != nil {
			return err
		}
		if len(cues) == 0 {
			break
		}
		for _, c := range cues {
			tokens := proc.Tokenize(c.Text)
			lemmas := proc.Lemmatize(tokens)
			// lemma_text takes only each token's preferred lemma (the first of the
			// array), preserving the token sequence's adjacency so that a phrase
			// query ("l1 l2 …") hits in order; the full lemma array goes into
			// lemma_json for fine filtering and highlighting.
			var parts []string
			for _, lm := range lemmas {
				if len(lm.Lemmas) > 0 {
					parts = append(parts, lm.Lemmas[0])
				}
			}
			lemmaText := proc.Normalize(strings.Join(parts, " "))
			lemmaJSON := buildLemmaJSON(lemmas)
			if err := r.app.Repos.Cues.UpdateLemma(ctx, c.ID, lemmaText, lemmaJSON); err != nil {
				return err
			}
			afterID = c.ID
			processed++
		}
		if processed%500 == 0 {
			h.SetProgress(float64(processed)/float64(total), fmt.Sprintf("lemmatizing %s: %d/%d", lang, processed, total))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
	h.SetProgress(1, fmt.Sprintf("lemmatized %d cues for %s", processed, lang))
	return nil
}

// buildLemmaJSON produces lemma_json (the lemma array per token).
func buildLemmaJSON(lemmas []language.Lemma) string {
	type entry struct {
		T int      `json:"t"`
		L []string `json:"l"`
	}
	entries := make([]entry, len(lemmas))
	for i, lm := range lemmas {
		entries[i] = entry{T: lm.TokenIndex, L: lm.Lemmas}
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// runRemoveDirectory is the directory-removal job: delete the directory's videos
// with their subtitle candidates and sets, then the directory itself; progress
// is reported every 50 videos. The scope must contain exactly one directoryId.
func (r *JobRunner) runRemoveDirectory(ctx context.Context, h JobHandle) error {
	owner := domain.OwnerID(h.Owner())
	scope := h.Scope()
	if len(scope.DirectoryIDs) != 1 {
		return fmt.Errorf("remove-directory needs exactly one directoryId")
	}
	dirID := scope.DirectoryIDs[0]
	videos, err := listAllVideosInDir(ctx, r.app.Repos.Videos, owner, dirID)
	if err != nil {
		return err
	}
	total := len(videos)
	const batch = 50
	for i := 0; i < total; i += batch {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		end := minInt(i+batch, total)
		for _, v := range videos[i:end] {
			if err := r.app.Repos.Sets.DeleteByVideo(ctx, owner, v.ID); err != nil {
				return err
			}
			if err := r.app.Repos.Candidates.DeleteByVideo(ctx, owner, v.ID); err != nil {
				return err
			}
			if _, err := r.app.Repos.Videos.DeleteByID(ctx, owner, v.ID); err != nil {
				return err
			}
		}
		h.SetProgress(float64(end)/float64(maxInt(total, 1)), fmt.Sprintf("removed %d/%d videos", end, total))
	}
	if err := r.app.Repos.Dirs.Delete(ctx, owner, dirID); err != nil {
		return err
	}
	h.SetProgress(1, "removed")
	return nil
}

func (r *JobRunner) autoNext(ctx context.Context, owner domain.OwnerID) (bool, error) {
	m, err := r.app.Settings.LoadMap(ctx, owner)
	if err != nil {
		return false, err
	}
	return m[string(settings.KeyScanAutoNext)] == "true", nil
}

func nowISO() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func listAllVideos(ctx context.Context, repo interface {
	List(ctx domain.Context, owner domain.OwnerID, q library.VideoQuery, cur library.Cursor) ([]library.Video, library.Cursor, error)
}, owner domain.OwnerID) ([]library.Video, error) {
	var out []library.Video
	cursor := int64(0)
	for {
		vs, next, err := repo.List(ctx, owner, library.VideoQuery{}, library.Cursor{Value: cursor})
		if err != nil {
			return nil, err
		}
		out = append(out, vs...)
		if len(vs) == 0 || next.Value <= cursor {
			break
		}
		cursor = next.Value
	}
	return out, nil
}
