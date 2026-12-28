// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"errors"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/online"
)

// OnlineRepository implements online.VideoRepository. It is transaction-aware:
// every method takes its executor through conn(ctx, r.db), so a transaction the
// caller passed in via WithTx is used as is; the repository never opens one of
// its own (see tx.go).
type OnlineRepository struct{ db *sql.DB }

var _ online.VideoRepository = (*OnlineRepository)(nil)

// NewOnlineRepository expects a db opened by Open: the cascade in DeleteByID
// relies on the PRAGMA foreign_keys=1 it sets.
func NewOnlineRepository(db *sql.DB) *OnlineRepository { return &OnlineRepository{db: db} }

// onlineVideoCols is where the aggregate's columns come from: identity, part,
// page URL, title and creation time from online_videos; the update time from
// videos (online_videos has no updated_at, and a title change lands in both
// tables, so videos is the authority).
const onlineVideoCols = `o.video_id, o.owner_id, o.platform, o.platform_video_id, o.part, o.page_url, o.title,
	o.created_at, v.updated_at`

const onlineVideoFrom = ` FROM online_videos o JOIN videos v ON v.id = o.video_id`

// FindByIdentity looks up by the identity tuple. Absent → (zero, false, nil):
// the caller decides from that whether to insert or update.
func (r *OnlineRepository) FindByIdentity(ctx domain.Context, owner domain.OwnerID, platform, platformVideoID string, part int) (online.Video, bool, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+onlineVideoCols+onlineVideoFrom+
		` WHERE o.owner_id=? AND o.platform=? AND o.platform_video_id=? AND o.part=?`,
		int64(owner), platform, platformVideoID, part)
	v, err := scanOnlineVideo(row)
	if errors.Is(err, sql.ErrNoRows) {
		return online.Video{}, false, nil
	}
	if err != nil {
		return online.Video{}, false, err
	}
	return v, true, nil
}

// GetByID fetches by id; absent or another owner's → domain.ErrNotFound.
func (r *OnlineRepository) GetByID(ctx domain.Context, owner domain.OwnerID, id int64) (online.Video, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+onlineVideoCols+onlineVideoFrom+
		` WHERE o.video_id=? AND o.owner_id=?`, id, int64(owner))
	v, err := scanOnlineVideo(row)
	if errors.Is(err, sql.ErrNoRows) {
		return online.Video{}, domain.ErrNotFound
	}
	return v, err
}

// List returns every online video of the owner, by ascending id.
func (r *OnlineRepository) List(ctx domain.Context, owner domain.OwnerID) ([]online.Video, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT `+onlineVideoCols+onlineVideoFrom+
		` WHERE o.owner_id=? ORDER BY o.video_id`, int64(owner))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []online.Video
	for rows.Next() {
		v, err := scanOnlineVideo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Save inserts (ID == 0) or updates the title (ID != 0). Timestamps are stamped
// here (the convention is documented on online.NewVideo).
//
// An insert writes two tables: the videos row lets subtitle sets / cues / search
// treat an online video like any other (directory_id and path NULL, filename
// holds the title, state is added); the online_videos row holds the platform
// identity. The two writes must land in one transaction owned by the caller
// (through domain.TxManager.WithTx): when online_videos hits the unique index,
// the videos row that already went in can only be removed by the caller's
// rollback. The repository opens no transaction, so a half row left by an
// out-of-transaction call is the caller breaking the contract.
//
// An update writes only the title twice (videos.filename, online_videos.title)
// and videos.updated_at: the identity is immutable after creation, and neither
// SET nor WHERE mentions an identity column, so an identity changed in memory
// by the caller cannot be written.
// A violation of online_videos_identity → domain.ErrConflict; other constraint
// errors are returned unchanged, not disguised as a conflict.
func (r *OnlineRepository) Save(ctx domain.Context, v *online.Video) error {
	now := isoNowT()
	if v.ID == 0 {
		res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO videos
			(owner_id, directory_id, source, path, filename, state, created_at, updated_at)
			VALUES(?, NULL, ?, NULL, ?, ?, ?, ?)`,
			int64(v.OwnerID), library.SourceOnline, v.Title, library.VideoAdded, now, now)
		if err != nil {
			return mapUniqueConflict(err)
		}
		videoID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO online_videos
			(video_id, owner_id, platform, platform_video_id, part, page_url, title, created_at)
			VALUES(?,?,?,?,?,?,?,?)`,
			videoID, int64(v.OwnerID), v.Platform, v.PlatformVideoID, v.Part, v.PageURL, v.Title, now); err != nil {
			return mapUniqueConflict(err)
		}
		v.ID, v.CreatedAt, v.UpdatedAt = videoID, now, now
		return nil
	}
	if _, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE videos SET filename=?, updated_at=?
		WHERE id=? AND owner_id=?`, v.Title, now, v.ID, int64(v.OwnerID)); err != nil {
		return err
	}
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE online_videos SET title=?
		WHERE video_id=? AND owner_id=?`, v.Title, v.ID, int64(v.OwnerID))
	if err != nil {
		return err
	}
	v.UpdatedAt = now
	return nil
}

// DeleteByID deletes the videos row; online_videos / subtitle_sets / cues go
// with it through the foreign key cascade. A missing id or another owner's
// returns nil (deletion is idempotent). Only source='online' rows are deleted:
// a local video's id must not be removed through this entry point.
func (r *OnlineRepository) DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx,
		`DELETE FROM videos WHERE id=? AND owner_id=? AND source=?`, id, int64(owner), library.SourceOnline)
	return err
}

func scanOnlineVideo(row interface{ Scan(...any) error }) (online.Video, error) {
	var v online.Video
	var title sql.NullString
	err := row.Scan(&v.ID, (*int64)(&v.OwnerID), &v.Platform, &v.PlatformVideoID, &v.Part, &v.PageURL,
		&title, &v.CreatedAt, &v.UpdatedAt)
	if err != nil {
		return online.Video{}, err
	}
	v.Title = title.String
	return v, nil
}
