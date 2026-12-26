// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/theme"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ThemeRepository implements theme.Repository. Transaction-aware: every method
// takes its executor from conn(ctx, r.db) because the pool is capped at 1
// connection and reaching straight for db inside a transaction would deadlock
// (see tx.go). The repository never opens transactions itself.
type ThemeRepository struct{ db *sql.DB }

var _ theme.Repository = (*ThemeRepository)(nil)

// NewThemeRepository expects a db opened by Open: the cascade in DeleteByID
// relies on the PRAGMA foreign_keys=1 set there.
func NewThemeRepository(db *sql.DB) *ThemeRepository { return &ThemeRepository{db: db} }

// themeCols lists all columns of themes; scanTheme's order matches it.
const themeCols = `id, owner_id, name, mode, tokens, builtin, created_at, updated_at`

// List returns every theme owned by owner in ascending ID order, i.e. creation
// order with the builtin themes first.
func (r *ThemeRepository) List(ctx domain.Context, owner domain.OwnerID) ([]theme.Theme, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT `+themeCols+
		` FROM themes WHERE owner_id=? ORDER BY id`, int64(owner))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []theme.Theme
	for rows.Next() {
		t, err := scanTheme(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Save inserts (ID==0) or updates the full row (ID!=0), stamping timestamps here
// (see theme.NewTheme for the convention).
//
// Updates locate the row by (id, owner_id): RowsAffected==0 means the ID does
// not exist or belongs to someone else, so domain.ErrNotFound is returned —
// otherwise editing another user's theme would "succeed" while changing nothing.
// An insert hitting the themes_owner_name unique index yields domain.ErrConflict.
func (r *ThemeRepository) Save(ctx domain.Context, t *theme.Theme) error {
	raw, err := json.Marshal(t.Tokens)
	if err != nil {
		return fmt.Errorf("encode theme tokens: %w", err)
	}
	now := isoNowT()
	if t.ID == 0 {
		res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO themes(owner_id, name, mode, tokens, builtin, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?)`, int64(t.OwnerID), t.Name, string(t.Mode), string(raw), boolInt(t.Builtin), now, now)
		if err != nil {
			return mapUniqueConflict(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		t.ID, t.CreatedAt, t.UpdatedAt = id, now, now
		return nil
	}
	res, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE themes SET name=?, mode=?, tokens=?, builtin=?, updated_at=?
		WHERE id=? AND owner_id=?`, t.Name, string(t.Mode), string(raw), boolInt(t.Builtin), now, t.ID, int64(t.OwnerID))
	if err != nil {
		return mapUniqueConflict(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	t.UpdatedAt = now
	return nil
}

// DeleteByID removes one theme. A missing ID or one owned by somebody else also
// returns nil: deletion is idempotent.
func (r *ThemeRepository) DeleteByID(ctx domain.Context, owner domain.OwnerID, id int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM themes WHERE id=? AND owner_id=?`, id, int64(owner))
	return err
}

func scanTheme(row interface{ Scan(...any) error }) (theme.Theme, error) {
	var t theme.Theme
	var mode, raw string
	var builtin int
	// The scan order must match themeCols.
	if err := row.Scan(&t.ID, (*int64)(&t.OwnerID), &t.Name, &mode, &raw, &builtin, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return theme.Theme{}, err
	}
	t.Mode = theme.Mode(mode)
	t.Builtin = builtin != 0
	if err := json.Unmarshal([]byte(raw), &t.Tokens); err != nil {
		return theme.Theme{}, fmt.Errorf("decode theme %d tokens: %w", t.ID, err)
	}
	return t, nil
}

// mapUniqueConflict translates unique-index violations into domain.ErrConflict.
// Matching on the extended result code SQLITE_CONSTRAINT_UNIQUE keeps primary
// key, foreign key and NOT NULL violations out of that mapping: they are a
// different class of problem and are returned unchanged so callers see the real
// cause. The driver enables extended result codes on every connection
// (modernc newConn → extendedResultCodes(true)), so Code() is 2067 rather than
// the primary code 19.
func mapUniqueConflict(err error) error {
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return domain.ErrConflict
	}
	return err
}
