// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// JobRunner executes the concrete job types (scan / reindex / rebuild-lemma /
// remove-directory / lemmatize).
type JobRunner struct {
	app *App
}

// NewJobRunner: the runner holds App to reach the repositories, infrastructure
// ports and use-case services.
func NewJobRunner(app *App) *JobRunner { return &JobRunner{app: app} }

// JobHandle is the handle of a running job (progress reporting, scope,
// follow-ups).
type JobHandle interface {
	ID() int64
	Type() string
	Owner() int64
	Scope() JobScope
	SetProgress(p float64, detail string)
	// QueueFollowUp registers a follow-up (e.g. auto export after a successful
	// regeneration). It does not create the job now: this job is still running
	// and a same-mutex-group job cannot be created at this point. The Worker
	// delivers it once this job ends as succeeded and the terminal state is
	// persisted; follow-ups of a failed / cancelled job are dropped.
	QueueFollowUp(in JobCreateInput)
}

// Run dispatches to the stage implementation of the job type; an unknown type
// is an error. It only executes: which terminal state the job lands in is decided
// by the caller (the Worker's finalize).
func (r *JobRunner) Run(ctx context.Context, h JobHandle) error {
	switch h.Type() {
	case indexing.JobScan:
		return r.runScan(ctx, h)
	case indexing.JobReindex:
		return r.runReindex(ctx, h)
	case indexing.JobRebuildLemma:
		return r.runRebuildLemma(ctx, h)
	case indexing.JobRemoveDirectory:
		return r.runRemoveDirectory(ctx, h)
	case indexing.JobLemmatize:
		return r.runLemmatize(ctx, h)
	}
	return fmt.Errorf("unknown job type %s", h.Type())
}

// runScan: walk → change verdict → pairing → probe → persist.
func (r *JobRunner) runScan(ctx context.Context, h JobHandle) error {
	owner := domain.OwnerID(h.Owner())
	dirs, err := r.app.Repos.Dirs.List(ctx, owner)
	if err != nil {
		return err
	}
	scope := h.Scope()
	var targets []library.MediaDirectory
	for _, d := range dirs {
		if !d.Enabled {
			continue
		}
		if len(scope.DirectoryIDs) > 0 && !containsInt64(scope.DirectoryIDs, d.ID) {
			continue
		}
		targets = append(targets, d)
	}

	sett, err := r.app.Settings.LoadMap(ctx, owner)
	if err != nil {
		return err
	}
	opt := scanOptions{
		useFP:         sett[string(settings.KeyScanQuickFP)] == "true",
		targetLang:    sett[string(settings.KeyTargetLanguage)],
		importLangs:   sett[string(settings.KeyScanImportLanguages)],
		indexEmbedded: sett[string(settings.KeyScanEmbedded)] == "true",
	}

	var unreachable []string
	for di := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d := &targets[di]
		h.SetProgress(float64(di)/float64(len(targets)), "scanning "+string(d.Path))
		if err := r.markScanStarted(ctx, owner, d); err != nil {
			return err
		}
		found, _, err := scanDirectory(ctx, string(d.Path))
		if err != nil {
			unreachable = append(unreachable, fmt.Sprintf("%s: %v", d.Path, err))
			continue
		}
		if err := r.scanOneDirectory(ctx, h, owner, *d, found, opt); err != nil {
			return err
		}
		if err := r.markScanCompleted(ctx, owner, d); err != nil {
			return err
		}
	}
	if len(unreachable) > 0 {
		// An unreachable directory: no automatic chaining (the user has to deal
		// with it); the job is reported as failed.
		return &ScanPartialError{Unreachable: unreachable}
	}
	// scan.autoNext: after a successful scan go straight to the base indexing
	// stage (requirement §4.3.1).
	if auto, err := r.autoNext(ctx, owner); err == nil && auto {
		if _, err := r.app.Jobs.Create(ctx, owner, JobCreateInput{
			Type:  indexing.JobReindex,
			Scope: JobScope{DirectoryIDs: scope.DirectoryIDs},
		}); err == nil {
			r.logInfo("auto-next: reindex queued after scan")
		} else {
			r.logWarn("auto-next reindex creation failed", "err", err)
		}
	}
	return nil
}

// ScanPartialError: directories unreachable (the job fails, detail lists the
// directories; nothing is marked removed).
type ScanPartialError struct{ Unreachable []string }

func (e *ScanPartialError) Error() string {
	return "unreachable directories: " + strings.Join(e.Unreachable, "; ")
}

// markScanStarted records on the directory that a scan was requested for it.
// Called right before the directory is walked, so a scan that dies half-way
// still leaves the directory reading "unfinished" instead of "never started".
// The timestamp is written only when absent (MarkScanStarted); the directory is
// re-read so the aggregate's state is the stored one and not the runner's
// stale copy from the directory listing.
func (r *JobRunner) markScanStarted(ctx context.Context, owner domain.OwnerID, d *library.MediaDirectory) error {
	if d.ScanStartedAt != "" {
		return nil
	}
	cur, err := r.app.Repos.Dirs.Get(ctx, owner, d.ID)
	if err != nil {
		return err
	}
	cur.MarkScanStarted(nowISO())
	if err := r.app.Repos.Dirs.Update(ctx, cur); err != nil {
		return err
	}
	d.ScanStartedAt = cur.ScanStartedAt
	return nil
}

// markScanCompleted records on the directory that its walk finished
// successfully. It is written even when the whole job ends failed because
// another directory was unreachable: this directory's files are in the library.
// The directory is re-read for the same reason as markScanStarted.
func (r *JobRunner) markScanCompleted(ctx context.Context, owner domain.OwnerID, d *library.MediaDirectory) error {
	cur, err := r.app.Repos.Dirs.Get(ctx, owner, d.ID)
	if err != nil {
		return err
	}
	cur.MarkScanCompleted(nowISO())
	if err := r.app.Repos.Dirs.Update(ctx, cur); err != nil {
		return err
	}
	d.ScanCompletedAt = cur.ScanCompletedAt
	return nil
}

// scanOptions is the settings snapshot one scan uses (runScan reads it once and
// reuses it per directory).
type scanOptions struct {
	useFP      bool
	targetLang string
	// importLangs is the raw value of scan.importLanguages: target / all / a
	// comma-separated list of language tags. It decides which languages'
	// candidates get a set automatically (see importLanguagesAllows).
	importLangs string
	// indexEmbedded only controls whether embedded candidates take part in the
	// automatic import; the registration of embedded candidates is unaffected.
	indexEmbedded bool
}

// scanOneDirectory processes the discoveries of one directory.
// ffprobe runs on a worker pool (size = ScanConcurrency, default 4); writes
// and pairing stay sequential (SQLite's single-writer model: sequential writes
// avoid lock contention).
func (r *JobRunner) scanOneDirectory(ctx context.Context, h JobHandle, owner domain.OwnerID,
	d library.MediaDirectory, found []scanFoundVideo, opt scanOptions) error {

	now := nowISO()
	dirID := d.ID

	// Phase 1: concurrent probing (ffprobe is the slow operation on network
	// storage).
	probes := make([]*library.MediaProbe, len(found))
	type probeResult struct {
		idx   int
		probe *library.MediaProbe
		err   error
	}
	jobs := make(chan int)
	results := make(chan probeResult, len(found))
	workers := r.app.ScanConcurrency
	if workers > len(found) {
		workers = len(found)
	}
	if workers < 1 {
		workers = 1
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					results <- probeResult{idx: i, err: ctx.Err()}
					continue
				}
				probe, err := r.app.Prober.Probe(ctx, found[i].path)
				results <- probeResult{idx: i, probe: probe, err: err}
			}
		}()
	}
	go func() {
		for i := range found {
			if ctx.Err() != nil {
				break
			}
			jobs <- i
		}
		close(jobs)
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	for res := range results {
		if res.err != nil {
			return res.err
		}
		probes[res.idx] = res.probe
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Phase 2: sequential writes (change verdict + pairing + moved detection).
	// Moved-claim bookkeeping: an old record is claimed at most once (two new
	// files with the same fingerprint: only the first claims it).
	claimed := map[int64]bool{}
	// Paths seen in this scan (moved detection requires the old path not to be
	// seen this time; also reused by the removed verdict).
	seen := map[string]bool{}
	for i := range found {
		seen[found[i].path] = true
	}
	for vi := range found {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f := &found[vi]
		probe := probes[vi]
		h.SetProgress(float64(vi)/float64(len(found)), "indexing "+filepath.Base(f.path))

		existing, err := r.app.Repos.Videos.FindByPath(ctx, owner, library.MediaPath(f.path))
		if err != nil && err != domain.ErrNotFound {
			return err
		}

		// Quick fingerprint (requirement §4.3.5): its job is to recognize a
		// moved file, not to verify content on every rescan. Equal size/mtime
		// counts as unchanged and the file is not read — otherwise every rescan
		// would read 2 MB × N over the whole library. The one exception: the
		// switch is on but the record has no fingerprint yet (old data from
		// before the switch was turned on): read once to backfill, never again.
		var fp string
		if opt.useFP && existing != nil && existing.Fingerprint == "" &&
			existing.Size != nil && *existing.Size == f.sizeOf() &&
			existing.MtimeMs != nil && *existing.MtimeMs == f.mtimeOf() {
			if p, err := quickFingerprintFile(f.path); err != nil {
				r.logWarn("quick fingerprint failed, treating as no fingerprint", "path", f.path, "err", err)
			} else {
				fp = p
			}
		}

		var v *library.Video
		if existing != nil {
			f.existing = existing
			f.videoID = existing.ID
			verdict := library.CompareFile(existing, f.sizeOf(), f.mtimeOf(), fp, opt.useFP)
			if verdict == library.VerdictUnchanged {
				// unchanged: the video itself is not touched (subtitle
				// candidates and sets are synchronized separately, see
				// syncSubtitles).
				v = existing
				v.State = library.VideoUnchanged
				v.UpdatedAt = now
			} else {
				v = existing
				v.State = library.VideoChanged
				v.UpdatedAt = now
			}
		} else {
			// Moved detection (only with the switch on; without a fingerprint
			// nothing can be decided): the library has no record of this path,
			// but there is an old record with "same fingerprint + same size +
			// its path not seen in this scan" → claim the old id and update the
			// path, keeping the subtitle sets and practice segments attached to
			// it.
			// Known trade-off: with the switch off a path change is handled as
			// "delete + add", the old record is marked removed by the removed
			// verdict and its attached data loses its entry point — that is the
			// price of turning the quick fingerprint off.
			if opt.useFP {
				p, err := quickFingerprintFile(f.path)
				if err != nil {
					r.logWarn("quick fingerprint failed, treating as new file", "path", f.path, "err", err)
				} else {
					fp = p
				}
			}
			if fp != "" {
				cand, err := r.findMovedCandidate(ctx, owner, fp, f.sizeOf(), seen, claimed)
				if err != nil && err != domain.ErrNotFound {
					return err
				}
				if cand != nil {
					claimed[cand.ID] = true
					r.logInfo("moved detected", "from", cand.Path, "to", f.path)
					v = cand
					r.applyMoved(ctx, v, dirID, library.MediaPath(f.path).Normalize(), filepath.Base(f.path), now)
				}
			}
			if v == nil {
				v = &library.Video{
					OwnerID:     owner,
					DirectoryID: &dirID,
					Source:      library.SourceLocal,
					Path:        library.MediaPath(f.path).Normalize(),
					Filename:    filepath.Base(f.path),
					State:       library.VideoAdded,
					CreatedAt:   now,
					UpdatedAt:   now,
				}
			}
		}
		v.Filename = filepath.Base(f.path)
		size := f.sizeOf()
		v.Size = &size
		mtime := f.mtimeOf()
		v.MtimeMs = &mtime
		// Fingerprint write-back: a newly computed fingerprint is persisted
		// when the switch is on; when off the existing value is kept (an
		// existing fingerprint is neither overwritten nor cleared — the switch
		// only means "stop computing", not "delete").
		if fp != "" {
			v.Fingerprint = fp
		}
		if probe != nil {
			v.Container = probe.Container
			v.DurationMs = probe.DurationMs
			v.VideoCodec = probe.VideoCodec
			v.AudioCodec = probe.AudioCodec
			v.ProbeError = probe.ProbeError
			if probe.ProbeError != "" && v.State == library.VideoAdded {
				v.State = library.VideoUnsupported
			}
		}
		if err := r.app.Repos.Videos.Save(ctx, v); err != nil {
			return err
		}
		f.videoID = v.ID

		// Subtitle candidates are independent of the video's change verdict: an
		// external subtitle is a separate file that may be added / changed /
		// deleted while the video is unchanged, and embedded streams are
		// registered from the probe result. So there is no early exit on
		// unchanged here: every video goes through the same "register
		// candidates → sync the vanished ones → build sets per the import
		// languages".
		if err := r.syncSubtitles(ctx, owner, v, f, probe, opt, now); err != nil {
			return err
		}
	}
	// Removed verdict: records of this directory that were not seen this time
	// (the directory was confirmed reachable). seen was built before the phase
	// 2 loop (shared with moved detection).
	oldVideos, err := listAllVideosInDir(ctx, r.app.Repos.Videos, owner, d.ID)
	if err != nil {
		return err
	}
	for _, ov := range oldVideos {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !seen[string(ov.Path)] {
			ov.State = library.VideoRemoved
			ov.UpdatedAt = nowISO()
			if err := r.app.Repos.Videos.Save(ctx, &ov); err != nil {
				return err
			}
		}
	}
	return nil
}

func extFormat(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	f, _ := library.SubtitleFormatByExt(ext)
	if f == "" {
		return "srt"
	}
	return f
}

func containsInt64(list []int64, v int64) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (f *scanFoundVideo) sizeOf() int64 {
	if st, err := os.Stat(f.path); err == nil {
		return st.Size()
	}
	return 0
}

func (f *scanFoundVideo) mtimeOf() int64 {
	if st, err := os.Stat(f.path); err == nil {
		return st.ModTime().UnixMilli()
	}
	return 0
}

func listAllVideosInDir(ctx context.Context, repo interface {
	List(ctx domain.Context, owner domain.OwnerID, q library.VideoQuery, cur library.Cursor) ([]library.Video, library.Cursor, error)
}, owner domain.OwnerID, dirID int64) ([]library.Video, error) {
	d := dirID
	var out []library.Video
	cursor := int64(0)
	for {
		vs, next, err := repo.List(ctx, owner, library.VideoQuery{DirectoryID: &d}, library.Cursor{Value: cursor})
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

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (r *JobRunner) logWarn(msg string, args ...any) { r.log(slog.LevelWarn, msg, args...) }
func (r *JobRunner) logInfo(msg string, args ...any) { r.log(slog.LevelInfo, msg, args...) }
func (r *JobRunner) log(level slog.Level, msg string, args ...any) {
	if r.app.logger != nil {
		r.app.logger.Log(context.Background(), level, msg, args...)
	}
}
