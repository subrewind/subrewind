// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// MediaDirectoryRepository implements library.MediaDirectoryRepository.
// Transaction-aware: every method takes its executor from conn(ctx, r.db) —
// creating a directory and removing one both run inside application-layer
// transactions, and with the pool capped at 1 connection, going straight to db
// there would deadlock (see tx.go).
type MediaDirectoryRepository struct{ db *sql.DB }

var (
	_ library.MediaDirectoryRepository = (*MediaDirectoryRepository)(nil)
	_ library.VideoRepository          = (*VideoRepository)(nil)
)

// NewMediaDirectoryRepository expects a db opened by Open.
func NewMediaDirectoryRepository(db *sql.DB) *MediaDirectoryRepository {
	return &MediaDirectoryRepository{db: db}
}

// dirCols lists the stored columns of media_directories; the scan order of List /
// Get / scanDir matches it (the derived counts are appended after them).
const dirCols = `id, owner_id, path, host_path_hint, alias, enabled, index_scope, sort_order, created_at, updated_at, scan_started_at, scan_completed_at`

// dirStats are the derived per-directory counts computed at query time: videos
// directly under the directory, cues of sets belonging to those videos, and the
// two unfinished-work counts (sets still pending, cues still without lemmas).
//
// The null-lemma count is restricted to the target language: only that language
// is ever lemmatized (runLemmatize skips every other tag), so counting a cue of
// another language would keep the directory "unfinished" forever and the resume
// button would never go away. The target language is read from user_settings
// here instead of being passed in, so the repository port keeps its shape;
// COALESCE falls back to the same default settings.LoadMap uses when the row is
// missing. settings.Validate accepts only "en" for the key, so a stored value
// can never be empty and turn that fallback into a wrong answer.
var dirStats = fmt.Sprintf(`,
       (SELECT COUNT(*) FROM videos v WHERE v.directory_id = d.id),
       (SELECT COUNT(*) FROM cues c
          JOIN subtitle_sets s ON s.id = c.set_id
          JOIN videos v2 ON v2.id = s.video_id
          WHERE v2.directory_id = d.id),
       (SELECT COUNT(*) FROM subtitle_sets s3
          JOIN videos v3 ON v3.id = s3.video_id
          WHERE v3.directory_id = d.id AND s3.import_state = 'pending'),
       (SELECT COUNT(*) FROM cues c4
          JOIN subtitle_sets s4 ON s4.id = c4.set_id
          JOIN videos v4 ON v4.id = s4.video_id
          WHERE v4.directory_id = d.id
            AND s4.import_state = 'imported'
            AND c4.lemma_text IS NULL
            AND s4.lang = COALESCE((SELECT value FROM user_settings us
                                     WHERE us.owner_id = d.owner_id AND us.key = %q),
                                   %q))`,
	string(settings.KeyTargetLanguage), settings.Defaults[settings.KeyTargetLanguage])

// List returns the owner's directories in (sort_order, id) order with the derived
// statistics filled in.
func (r *MediaDirectoryRepository) List(ctx domain.Context, owner domain.OwnerID) ([]library.MediaDirectory, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx, `
		SELECT d.id, d.owner_id, d.path, d.host_path_hint, d.alias, d.enabled, d.index_scope, d.sort_order, d.created_at, d.updated_at, d.scan_started_at, d.scan_completed_at`+dirStats+`
		FROM media_directories d
		WHERE d.owner_id = ?
		ORDER BY d.sort_order, d.id`, int64(owner))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []library.MediaDirectory
	for rows.Next() {
		d, err := scanDirWithStats(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// Get returns one directory with its derived statistics; domain.ErrNotFound when
// absent or owned by somebody else.
func (r *MediaDirectoryRepository) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.MediaDirectory, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `
		SELECT d.id, d.owner_id, d.path, d.host_path_hint, d.alias, d.enabled, d.index_scope, d.sort_order, d.created_at, d.updated_at, d.scan_started_at, d.scan_completed_at`+dirStats+`
		FROM media_directories d
		WHERE d.id = ? AND d.owner_id = ?`, id, int64(owner))
	return scanDirWithStats(row)
}

// FindByPath looks a directory up by its normalized path; domain.ErrNotFound when
// absent. Used to reject registering the same path twice.
func (r *MediaDirectoryRepository) FindByPath(ctx domain.Context, owner domain.OwnerID, path library.MediaPath) (*library.MediaDirectory, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx,
		`SELECT `+dirCols+` FROM media_directories WHERE owner_id=? AND path=?`,
		int64(owner), string(path.Normalize()))
	d, err := scanDir(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	return d, err
}

// Create inserts a directory and fills its ID. The path is stored normalized so
// FindByPath and the (owner_id, path) unique index see one canonical form.
func (r *MediaDirectoryRepository) Create(ctx domain.Context, d *library.MediaDirectory) error {
	res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO media_directories
		(owner_id, path, host_path_hint, alias, enabled, index_scope, sort_order, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)`,
		int64(d.OwnerID), string(d.Path.Normalize()), nullStr(d.HostPathHint), nullStr(d.Alias),
		boolInt(d.Enabled), boolInt(d.IndexScope), d.SortOrder, d.CreatedAt, d.UpdatedAt)
	if err != nil {
		return mapUniqueConflict(err)
	}
	d.ID, err = res.LastInsertId()
	return err
}

// Update writes the mutable columns back — the user-editable ones plus the two
// scan timestamps, so the aggregate has a single write entry and no per-column
// update method. Path is immutable (it is the identity the user registered) and
// the derived counts are not stored.
func (r *MediaDirectoryRepository) Update(ctx domain.Context, d *library.MediaDirectory) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE media_directories SET
		host_path_hint=?, alias=?, enabled=?, index_scope=?, sort_order=?, updated_at=?,
		scan_started_at=?, scan_completed_at=? WHERE id=? AND owner_id=?`,
		nullStr(d.HostPathHint), nullStr(d.Alias), boolInt(d.Enabled), boolInt(d.IndexScope),
		d.SortOrder, d.UpdatedAt, nullStr(d.ScanStartedAt), nullStr(d.ScanCompletedAt),
		d.ID, int64(d.OwnerID))
	return err
}

// Delete removes the directory row; videos go with it through ON DELETE CASCADE
// and cues follow their sets.
func (r *MediaDirectoryRepository) Delete(ctx domain.Context, owner domain.OwnerID, id int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM media_directories WHERE id=? AND owner_id=?`, id, int64(owner))
	return err
}

func scanDir(row interface{ Scan(...any) error }) (*library.MediaDirectory, error) {
	var d library.MediaDirectory
	var hostPath, alias, scanStarted, scanCompleted sql.NullString
	err := row.Scan(&d.ID, (*int64)(&d.OwnerID), &d.Path, &hostPath, &alias, &d.Enabled, &d.IndexScope,
		&d.SortOrder, &d.CreatedAt, &d.UpdatedAt, &scanStarted, &scanCompleted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.HostPathHint = hostPath.String
	d.Alias = alias.String
	d.ScanStartedAt = scanStarted.String
	d.ScanCompletedAt = scanCompleted.String
	return &d, nil
}

// scanDirWithStats reads a directory row followed by the four derived counts of
// dirStats; a *sql.Row that matches nothing yields domain.ErrNotFound.
func scanDirWithStats(row interface{ Scan(...any) error }) (*library.MediaDirectory, error) {
	var d library.MediaDirectory
	var hostPath, alias, scanStarted, scanCompleted sql.NullString
	err := row.Scan(&d.ID, (*int64)(&d.OwnerID), &d.Path, &hostPath, &alias, &d.Enabled, &d.IndexScope,
		&d.SortOrder, &d.CreatedAt, &d.UpdatedAt, &scanStarted, &scanCompleted,
		&d.VideoCount, &d.CueCount, &d.PendingSets, &d.NullLemmaCues)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d.HostPathHint = hostPath.String
	d.Alias = alias.String
	d.ScanStartedAt = scanStarted.String
	d.ScanCompletedAt = scanCompleted.String
	return &d, nil
}

// VideoRepository implements library.VideoRepository. Transaction-aware for the
// same reason as MediaDirectoryRepository: the scan saves videos and their
// candidates inside one transaction per video.
type VideoRepository struct{ db *sql.DB }

// NewVideoRepository expects a db opened by Open.
func NewVideoRepository(db *sql.DB) *VideoRepository { return &VideoRepository{db: db} }

// videoCols lists the columns of videos; scanVideo's order matches it.
const videoCols = `id, owner_id, directory_id, source, path, filename, size, mtime_ms, fingerprint,
	duration_ms, container, video_codec, audio_codec, state, probe_error, created_at, updated_at`

// Get returns a video by ID; domain.ErrNotFound when absent or owned by somebody else.
func (r *VideoRepository) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.Video, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+videoCols+` FROM videos WHERE id=? AND owner_id=?`, id, int64(owner))
	return scanVideo(row)
}

// FindByPath returns the local video at a normalized path; domain.ErrNotFound when
// absent. The path is normalized before the lookup so a trailing slash does not
// turn the same directory into a miss.
func (r *VideoRepository) FindByPath(ctx domain.Context, owner domain.OwnerID, path library.MediaPath) (*library.Video, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+videoCols+` FROM videos WHERE owner_id=? AND path=? AND source='local'`,
		int64(owner), string(path.Normalize()))
	return scanVideo(row)
}

// FindByFingerprint returns the first local video with the given fingerprint
// (the moved-file verdict); domain.ErrNotFound when absent.
func (r *VideoRepository) FindByFingerprint(ctx domain.Context, owner domain.OwnerID, fp string) (*library.Video, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+videoCols+` FROM videos
		WHERE owner_id=? AND fingerprint=? AND source='local' ORDER BY id LIMIT 1`, int64(owner), fp)
	return scanVideo(row)
}

// List pages through videos by id (id > cursor). The page size is fixed at 100;
// the returned cursor is the last id of the page, so an empty page returns the
// cursor it was given.
func (r *VideoRepository) List(ctx domain.Context, owner domain.OwnerID, q library.VideoQuery, cur library.Cursor) ([]library.Video, library.Cursor, error) {
	where := `owner_id = ?`
	args := []any{int64(owner)}
	if q.DirectoryID != nil {
		where += ` AND directory_id = ?`
		args = append(args, *q.DirectoryID)
	}
	if q.Path != "" {
		where += ` AND path = ?`
		args = append(args, string(q.Path.Normalize()))
	}
	if q.Source != "" {
		where += ` AND source = ?`
		args = append(args, q.Source)
	}
	where += ` AND id > ?`
	args = append(args, cur.Value)
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT `+videoCols+` FROM videos WHERE `+where+` ORDER BY id LIMIT 100`, args...)
	if err != nil {
		return nil, library.Cursor{}, err
	}
	defer func() { _ = rows.Close() }()
	var out []library.Video
	last := cur.Value
	for rows.Next() {
		v, err := scanVideo(rows)
		if err != nil {
			return nil, library.Cursor{}, err
		}
		out = append(out, *v)
		last = v.ID
	}
	return out, library.Cursor{Value: last}, rows.Err()
}

// Save inserts (ID == 0) or updates the full row. Which columns the caller
// changed is decided by the scan; the repository writes them all.
func (r *VideoRepository) Save(ctx domain.Context, v *library.Video) error {
	if v.ID == 0 {
		res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO videos
			(owner_id, directory_id, source, path, filename, size, mtime_ms, fingerprint,
			 duration_ms, container, video_codec, audio_codec, state, probe_error, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			int64(v.OwnerID), nullInt64(v.DirectoryID), v.Source, nullStr(string(v.Path)), v.Filename,
			nullInt64(v.Size), nullInt64(v.MtimeMs), nullStr(v.Fingerprint), nullInt64(v.DurationMs),
			nullStr(v.Container), nullStr(v.VideoCodec), nullStr(v.AudioCodec), v.State,
			nullStr(v.ProbeError), v.CreatedAt, v.UpdatedAt)
		if err != nil {
			return err
		}
		v.ID, err = res.LastInsertId()
		return err
	}
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE videos SET
		directory_id=?, path=?, filename=?, size=?, mtime_ms=?, fingerprint=?, duration_ms=?,
		container=?, video_codec=?, audio_codec=?, state=?, probe_error=?, updated_at=?
		WHERE id=? AND owner_id=?`,
		nullInt64(v.DirectoryID), nullStr(string(v.Path)), v.Filename, nullInt64(v.Size), nullInt64(v.MtimeMs),
		nullStr(v.Fingerprint), nullInt64(v.DurationMs), nullStr(v.Container), nullStr(v.VideoCodec),
		nullStr(v.AudioCodec), v.State, nullStr(v.ProbeError), v.UpdatedAt, v.ID, int64(v.OwnerID))
	return err
}

// DeleteByDirectory removes every video under a directory (directory removal);
// candidates and sets cascade, cues follow their sets. Returns the number of
// videos removed.
func (r *VideoRepository) DeleteByDirectory(ctx domain.Context, owner domain.OwnerID, directoryID int64) (int64, error) {
	res, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM videos WHERE directory_id=? AND owner_id=?`,
		directoryID, int64(owner))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteByID removes one video (candidate / set / cue cascade). Returns the
// number of videos removed.
func (r *VideoRepository) DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) (int64, error) {
	res, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM videos WHERE id=? AND owner_id=?`, id, int64(owner))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanVideo(row interface{ Scan(...any) error }) (*library.Video, error) {
	var v library.Video
	var path, fp, container, vc, ac, probeErr sql.NullString
	var dirID sql.NullInt64
	var size64, mtime64, dur64 sql.NullInt64
	err := row.Scan(&v.ID, (*int64)(&v.OwnerID), &dirID, &v.Source, &path, &v.Filename, &size64, &mtime64, &fp,
		&dur64, &container, &vc, &ac, &v.State, &probeErr, &v.CreatedAt, &v.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if dirID.Valid {
		d := dirID.Int64
		v.DirectoryID = &d
	}
	if size64.Valid {
		s := size64.Int64
		v.Size = &s
	}
	if mtime64.Valid {
		m := mtime64.Int64
		v.MtimeMs = &m
	}
	if dur64.Valid {
		d := dur64.Int64
		v.DurationMs = &d
	}
	v.Path = library.MediaPath(path.String)
	v.Fingerprint = fp.String
	v.Container = container.String
	v.VideoCodec = vc.String
	v.AudioCodec = ac.String
	v.ProbeError = probeErr.String
	return &v, nil
}
