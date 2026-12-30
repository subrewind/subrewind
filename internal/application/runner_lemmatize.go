// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"fmt"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// lemmaBatchSize is how many cues a lemma job fetches at a time. The same as
// lemmatizeLang's batch size: lemmas are per-cue UPDATEs, the batch only decides
// "how often to check cancellation / report progress", and the two jobs should
// not run to two different rhythms.
const lemmaBatchSize = 500

// runLemmatize is the lemma catch-up job: it only computes lemmas for cues whose
// lemma_text IS NULL, never clearing or touching existing lemmas. A non-empty
// scope.directoryIds / scope.videoIds narrows the work to those directories' /
// videos' cues; an empty scope means the whole library.
//
// Differences from rebuild-lemma (both share the same language processor; there
// is no second lemma implementation):
//   - no ClearAllLemma: cues that already have lemmas are left as they are, so
//     the lemmas already written stay valid when the job fails / is cancelled
//     and the next job continues from the remaining NULLs — no full rebuild
//     needed;
//   - no lemmaProcessor identity write: the identity describes "which processor
//     computed the whole library's lemmas"; a partial catch-up changing it
//     would let a few cues computed by the degraded processor drag the whole
//     library's search into degraded mode (identity mismatch → exact). The
//     identity is still maintained by rebuild-lemma; when the language service
//     is unavailable, the lemmas computed here follow the same degraded
//     semantics as rebuild-lemma — the processor's Identity() becomes
//     "fallback" by itself and the query side judges by the existing rules.
//
// Engine-switch protection follows ErrLemmaEngineChanged: a language-service
// crash / recovery mid-job changes the processor's Identity; continuing would
// produce mixed lemmas, so the job fails and the part already written stays (it
// was computed under one identity).
func (r *JobRunner) runLemmatize(ctx context.Context, h JobHandle) error {
	owner := domain.OwnerID(h.Owner())
	scope := h.Scope()
	sett, err := r.app.Settings.LoadMap(ctx, owner)
	if err != nil {
		return err
	}
	targetLang := sett[string(settings.KeyTargetLanguage)]
	for _, tag := range language.Active().Tags() {
		if targetLang != "" && string(tag) != targetLang {
			continue
		}
		proc, ok := language.Active().Get(tag)
		if !ok {
			continue
		}
		// Each language takes its own starting identity: identities of
		// different languages within one job are unrelated.
		if err := r.lemmatizeLangScoped(ctx, h, string(tag), proc, owner, scope); err != nil {
			return err
		}
	}
	// Progress 1 is reported once, after every language is done: a single
	// language's stage reports processed/total within that language, so with
	// several languages the end of one must not push the total progress to 1.
	h.SetProgress(1, "lemmatized")
	return nil
}

// lemmatizeLangScoped computes lemmas for one language's pending cues (the
// single-language stage of lemmatize). The pipeline is exactly the same as
// lemmatizeLang (tokenize → lemmatize → join preferred lemmas → lemma_json →
// UpdateLemma); only the fetch differs: scoped to directories / videos, and no
// whole-library clear is required.
func (r *JobRunner) lemmatizeLangScoped(ctx context.Context, h JobHandle, lang string, proc language.Processor,
	owner domain.OwnerID, scope JobScope) error {
	cs := indexing.CueLemmaScope{Owner: owner, VideoIDs: scope.VideoIDs, DirectoryIDs: scope.DirectoryIDs}
	total, err := r.app.Repos.Cues.CountRemainingLemmaScoped(ctx, lang, cs)
	if err != nil {
		return err
	}
	if total == 0 {
		return nil
	}
	startIdentity := proc.Identity()
	processed := int64(0)
	afterID := int64(0)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The engine identity is compared before every batch (same as
		// lemmatizeLang).
		if cur := proc.Identity(); cur != startIdentity {
			return fmt.Errorf("%w: %s → %s", ErrLemmaEngineChanged, startIdentity, cur)
		}
		cues, err := r.app.Repos.Cues.ListPendingLemmaScoped(ctx, lang, cs, afterID, lemmaBatchSize)
		if err != nil {
			return err
		}
		if len(cues) == 0 {
			break
		}
		for _, c := range cues {
			if err := r.applyLemma(ctx, proc, c); err != nil {
				return err
			}
			afterID = c.ID
			processed++
		}
		h.SetProgress(float64(processed)/float64(total), fmt.Sprintf("lemmatizing %s: %d/%d", lang, processed, total))
	}
	return nil
}

// applyLemma computes the lemmas of one cue and persists them. The same logic as
// lemmatizeLang's loop body: lemma_text takes only each token's preferred lemma
// (the first of the array), preserving the token sequence's adjacency so that
// phrase queries hit in order; the full lemma array goes into lemma_json for
// fine filtering and highlighting.
//
// Why not shared with lemmatizeLang: lemmatizeLang belongs to the rebuild-lemma
// code path, which must not be changed; the tokenization / normalization /
// lemmatization here all go through the passed language.Processor (the same one
// rebuild-lemma takes from language.Active()), so there is no second set of
// rules — change the rules in the processor and both change together.
func (r *JobRunner) applyLemma(ctx context.Context, proc language.Processor, c indexing.Cue) error {
	tokens := proc.Tokenize(c.Text)
	lemmas := proc.Lemmatize(tokens)
	var parts []string
	for _, lm := range lemmas {
		if len(lm.Lemmas) > 0 {
			parts = append(parts, lm.Lemmas[0])
		}
	}
	lemmaText := proc.Normalize(strings.Join(parts, " "))
	lemmaJSON := buildLemmaJSON(lemmas)
	return r.app.Repos.Cues.UpdateLemma(ctx, c.ID, lemmaText, lemmaJSON)
}
