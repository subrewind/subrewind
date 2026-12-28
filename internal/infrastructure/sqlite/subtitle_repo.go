// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"errors"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// SubtitleCandidateRepository implements library.SubtitleCandidateRepository.
// Candidates are read-only records: the scan inserts new ones and deletes the
// vanished ones; there are no per-column updates.
// Transaction-aware: every method takes its executor from conn(ctx, r.db) — the
// scan writes a video's candidates inside one transaction, and with the pool
// capped at 1 connection, going straight to db there would deadlock (see tx.go).
type SubtitleCandidateRepository struct{ db *sql.DB }

// SubtitleSetRepository implements library.SubtitleSetRepository.
type SubtitleSetRepository struct{ db *sql.DB }

var (
	_ library.SubtitleCandidateRepository = (*SubtitleCandidateRepository)(nil)
	_ library.SubtitleSetRepository       = (*SubtitleSetRepository)(nil)
)

// NewSubtitleCandidateRepository expects a db opened by Open.
func NewSubtitleCandidateRepository(db *sql.DB) *SubtitleCandidateRepository {
	return &SubtitleCandidateRepository{db: db}
}

// NewSubtitleSetRepository expects a db opened by Open.
func NewSubtitleSetRepository(db *sql.DB) *SubtitleSetRepository {
	return &SubtitleSetRepository{db: db}
}

// candidateCols lists the columns of subtitle_candidates; scanCandidate's order
// matches it.
const candidateCols = `id, owner_id, video_id, lang, kind, path, stream_index, format, title, size, mtime_ms, source_changed, created_at, updated_at`

// ListByVideo lists every candidate of a video by id.
func (r *SubtitleCandidateRepository) ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleCandidate, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx,
		`SELECT `+candidateCols+` FROM subtitle_candidates WHERE owner_id=? AND video_id=? ORDER BY id`,
		int64(owner), videoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []library.SubtitleCandidate
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// Get returns a candidate by ID; domain.ErrNotFound when absent or owned by
// somebody else.
func (r *SubtitleCandidateRepository) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.SubtitleCandidate, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx,
		`SELECT `+candidateCols+` FROM subtitle_candidates WHERE id=? AND owner_id=?`, id, int64(owner))
	return scanCandidate(row)
}

// Save inserts (ID == 0) or updates the full row.
func (r *SubtitleCandidateRepository) Save(ctx domain.Context, c *library.SubtitleCandidate) error {
	if c.ID == 0 {
		res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO subtitle_candidates
			(owner_id, video_id, lang, kind, path, stream_index, format, title, size, mtime_ms, source_changed, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			int64(c.OwnerID), c.VideoID, nullStr(c.Lang), string(c.Kind), nullStr(string(c.Path)), nullInt(c.StreamIndex),
			c.Format, nullStr(c.Title), nullInt64(c.Size), nullInt64(c.MtimeMs), boolInt(c.SourceChanged), c.CreatedAt, c.UpdatedAt)
		if err != nil {
			return err
		}
		c.ID, err = res.LastInsertId()
		return err
	}
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE subtitle_candidates SET
		video_id=?, lang=?, kind=?, path=?, stream_index=?, format=?, title=?, size=?, mtime_ms=?, source_changed=?, updated_at=?
		WHERE id=? AND owner_id=?`,
		c.VideoID, nullStr(c.Lang), string(c.Kind), nullStr(string(c.Path)), nullInt(c.StreamIndex), c.Format,
		nullStr(c.Title), nullInt64(c.Size), nullInt64(c.MtimeMs), boolInt(c.SourceChanged), c.UpdatedAt,
		c.ID, int64(c.OwnerID))
	return err
}

// Delete removes one candidate. When a set references it, the foreign key sets
// the set's source_candidate_id to NULL; the set and its cues stay.
func (r *SubtitleCandidateRepository) Delete(ctx domain.Context, owner domain.OwnerID, id int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM subtitle_candidates WHERE id=? AND owner_id=?`, id, int64(owner))
	return err
}

// DeleteByVideo removes every candidate of a video (sets' source_candidate_id
// are set to NULL by the foreign key).
func (r *SubtitleCandidateRepository) DeleteByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM subtitle_candidates WHERE video_id=? AND owner_id=?`, videoID, int64(owner))
	return err
}

func scanCandidate(row interface{ Scan(...any) error }) (*library.SubtitleCandidate, error) {
	var c library.SubtitleCandidate
	var kind string
	var lang, path, title sql.NullString
	var streamIdx sql.NullInt64
	var size, mtime sql.NullInt64
	var changed int
	err := row.Scan(&c.ID, (*int64)(&c.OwnerID), &c.VideoID, &lang, &kind, &path, &streamIdx, &c.Format, &title,
		&size, &mtime, &changed, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.Lang = lang.String
	c.Kind = library.TrackKind(kind)
	c.Path = library.MediaPath(path.String)
	c.Title = title.String
	c.SourceChanged = changed != 0
	// A stream_index of 0 is a real value (the first embedded stream), so the
	// decision is Valid, never "non-zero".
	if streamIdx.Valid {
		si := int(streamIdx.Int64)
		c.StreamIndex = &si
	}
	if size.Valid {
		s := size.Int64
		c.Size = &s
	}
	if mtime.Valid {
		m := mtime.Int64
		c.MtimeMs = &m
	}
	return &c, nil
}

// setCols lists the columns of subtitle_sets; scanSet's order matches it.
const setCols = `id, owner_id, video_id, lang, source_candidate_id, offset_ms, is_default, excluded, import_state, import_error, imported_at, created_at, updated_at, label, auto_generated, source_lang`

// ListByVideo lists every set of a video by id.
func (r *SubtitleSetRepository) ListByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) ([]library.SubtitleSet, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx,
		`SELECT `+setCols+` FROM subtitle_sets WHERE owner_id=? AND video_id=? ORDER BY id`,
		int64(owner), videoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []library.SubtitleSet
	for rows.Next() {
		s, err := scanSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// Get returns a set by ID; domain.ErrNotFound when absent or owned by somebody
// else.
func (r *SubtitleSetRepository) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.SubtitleSet, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx,
		`SELECT `+setCols+` FROM subtitle_sets WHERE id=? AND owner_id=?`, id, int64(owner))
	return scanSet(row)
}

// FindByVideoLang returns the set by its (video_id, lang) unique key;
// domain.ErrNotFound when absent.
func (r *SubtitleSetRepository) FindByVideoLang(ctx domain.Context, owner domain.OwnerID, videoID int64, lang string) (*library.SubtitleSet, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx,
		`SELECT `+setCols+` FROM subtitle_sets WHERE owner_id=? AND video_id=? AND lang=?`, int64(owner), videoID, lang)
	return scanSet(row)
}

// Save inserts (ID == 0) or updates the full row. Transaction-aware: it is used
// both for the several UPDATEs of "make this set the default" (which must land
// together with the demoted siblings) and inside an import (delete old cues →
// insert cues → mark imported) in the same transaction as the cues table.
//
// An insert hitting the (video_id, lang) unique index yields domain.ErrConflict
// — when two requests create the same (video, lang) set concurrently, the
// loser gets that instead of a raw driver error. Other constraint errors are
// returned unchanged.
func (r *SubtitleSetRepository) Save(ctx domain.Context, s *library.SubtitleSet) error {
	if s.ID == 0 {
		res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO subtitle_sets
			(owner_id, video_id, lang, source_candidate_id, offset_ms, is_default, excluded,
			 import_state, import_error, imported_at, created_at, updated_at, label, auto_generated, source_lang)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			int64(s.OwnerID), s.VideoID, s.Lang, nullInt64(s.SourceCandidateID), s.OffsetMs, boolInt(s.IsDefault),
			boolInt(s.Excluded), s.ImportState, nullStr(s.ImportError), nullStr(s.ImportedAt),
			s.CreatedAt, s.UpdatedAt, nullStr(s.Label), boolInt(s.AutoGenerated), nullStr(s.SourceLang))
		if err != nil {
			return mapUniqueConflict(err)
		}
		s.ID, err = res.LastInsertId()
		return err
	}
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE subtitle_sets SET
		video_id=?, lang=?, source_candidate_id=?, offset_ms=?, is_default=?, excluded=?,
		import_state=?, import_error=?, imported_at=?, updated_at=?, label=?, auto_generated=?, source_lang=?
		WHERE id=? AND owner_id=?`,
		s.VideoID, s.Lang, nullInt64(s.SourceCandidateID), s.OffsetMs, boolInt(s.IsDefault), boolInt(s.Excluded),
		s.ImportState, nullStr(s.ImportError), nullStr(s.ImportedAt), s.UpdatedAt,
		nullStr(s.Label), boolInt(s.AutoGenerated), nullStr(s.SourceLang),
		s.ID, int64(s.OwnerID))
	return mapUniqueConflict(err)
}

// Delete removes a set; its cues cascade.
func (r *SubtitleSetRepository) Delete(ctx domain.Context, owner domain.OwnerID, id int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM subtitle_sets WHERE id=? AND owner_id=?`, id, int64(owner))
	return err
}

// DeleteByVideo removes every set of a video; cues cascade.
func (r *SubtitleSetRepository) DeleteByVideo(ctx domain.Context, owner domain.OwnerID, videoID int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM subtitle_sets WHERE video_id=? AND owner_id=?`, videoID, int64(owner))
	return err
}

// ListPendingImport lists the sets whose import_state is pending — the input of
// the reindex job — in id order.
func (r *SubtitleSetRepository) ListPendingImport(ctx domain.Context, owner domain.OwnerID) ([]library.SubtitleSet, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx,
		`SELECT `+setCols+` FROM subtitle_sets WHERE owner_id=? AND import_state=? ORDER BY id`,
		int64(owner), library.ImportPending)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []library.SubtitleSet
	for rows.Next() {
		s, err := scanSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

func scanSet(row interface{ Scan(...any) error }) (*library.SubtitleSet, error) {
	var s library.SubtitleSet
	var source sql.NullInt64
	var importErr, importedAt, label, sourceLang sql.NullString
	var autoGenerated int
	err := row.Scan(&s.ID, (*int64)(&s.OwnerID), &s.VideoID, &s.Lang, &source, &s.OffsetMs, &s.IsDefault, &s.Excluded,
		&s.ImportState, &importErr, &importedAt, &s.CreatedAt, &s.UpdatedAt,
		&label, &autoGenerated, &sourceLang)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if source.Valid {
		id := source.Int64
		s.SourceCandidateID = &id
	}
	s.ImportError = importErr.String
	s.ImportedAt = importedAt.String
	s.Label = label.String
	s.AutoGenerated = autoGenerated != 0
	s.SourceLang = sourceLang.String
	return &s, nil
}
