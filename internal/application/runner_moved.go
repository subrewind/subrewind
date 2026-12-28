// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// findMovedCandidate looks for an old record a newly discovered file (no record
// of this path in the library) can claim (moved detection, requirement
// §4.3.5). Only called with the quick fingerprint switch on — without a
// fingerprint nothing can be decided; with the switch off a path change is
// always handled as "delete + add" (known trade-off: the sets / practice
// segments on the old record lose their link).
//
// Claim conditions (all must hold):
//   - the old record's fingerprint equals the current fingerprint;
//   - the old record's size equals the current size (the fingerprint covers only
//     head and tail; a different size means a different file);
//   - the old record's path is not in the seen set of this scan (otherwise it
//     is a coexisting copy, not a move);
//   - the old record has not been claimed yet in this scan (each old record is
//     claimed at most once).
func (r *JobRunner) findMovedCandidate(ctx context.Context, owner domain.OwnerID, fp string, size int64,
	seen map[string]bool, claimed map[int64]bool) (*library.Video, error) {

	if fp == "" {
		return nil, domain.ErrNotFound
	}
	cand, err := r.app.Repos.Videos.FindByFingerprint(ctx, owner, fp)
	if err != nil {
		return nil, err
	}
	if cand.Size == nil || *cand.Size != size {
		// Same fingerprint but different size: same head and tail, different
		// whole (e.g. a different cut) — not a move.
		return nil, domain.ErrNotFound
	}
	if seen[string(cand.Path)] {
		return nil, domain.ErrNotFound
	}
	if claimed[cand.ID] {
		return nil, domain.ErrNotFound
	}
	return cand, nil
}

// applyMoved claims the old record for the new path (the old id is kept, so the
// subtitle sets and practice segments attached to it are not lost).
func (r *JobRunner) applyMoved(ctx context.Context, v *library.Video, dirID int64, path library.MediaPath,
	filename string, now string) {
	v.DirectoryID = &dirID
	v.Path = path
	v.Filename = filename
	v.State = library.VideoMoved
	v.UpdatedAt = now
}
