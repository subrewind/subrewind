// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"errors"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/identity"
)

// UserRepository is the SQLite implementation of identity.UserRepository.
type UserRepository struct{ db *sql.DB }

var _ identity.UserRepository = (*UserRepository)(nil)

// NewUserRepository expects a db opened by Open.
func NewUserRepository(db *sql.DB) *UserRepository { return &UserRepository{db: db} }

// Count returns the number of users.
func (r *UserRepository) Count(ctx domain.Context) (int64, error) {
	var n int64
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// ListIDs lists every user id; the rescan scheduler uses it to discover owners.
func (r *UserRepository) ListIDs(ctx domain.Context) ([]int64, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id FROM users`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Save inserts or updates a user depending on whether ID is zero, writing the
// full row. Which columns a caller changed is decided by aggregate methods; the
// repository does not care. Transaction-aware: uses the tx carried in ctx.
//
// created_at / updated_at are stamped here with the Go clock, the same source
// and format as every other table. Aggregate methods do not touch timestamps and
// callers do not pass them: "last modified" is bookkeeping of persistence and is
// produced only by Save. SQLite has no ON UPDATE CURRENT_TIMESTAMP, so the stamp
// is not a database capability but a matter of funneling all writes through this
// single entry point, which keeps the stamp from being missed.
// Updates take a version optimistic lock (WHERE version=?); anyone who wrote the
// row after it was loaded gets their Save rejected.
func (r *UserRepository) Save(ctx domain.Context, u *identity.User) error {
	if u.ID == 0 {
		now := isoNowT()
		row := conn(ctx, r.db).QueryRowContext(ctx, `INSERT INTO users
			(username, password_hash, tokens_revoked_before, created_at, updated_at)
			VALUES(?,?,?,?,?)
			RETURNING id`,
			u.Username, u.PasswordHash, iso(u.TokensRevokedBefore), now, now)
		if err := row.Scan(&u.ID); err != nil {
			return err
		}
		u.CreatedAt, _ = time.Parse(time.RFC3339Nano, now)
		u.UpdatedAt = u.CreatedAt
		return nil
	}
	// WHERE version=? is the entire lock: zero rows matched means someone wrote
	// after the load (sql.ErrNoRows → ErrConflict). RETURNING flushes the
	// persisted version back into u so the in-memory object stays in sync with
	// the database.
	row := conn(ctx, r.db).QueryRowContext(ctx, `UPDATE users SET
		username=?, password_hash=?, tokens_revoked_before=?, updated_at=?, version=version+1
		WHERE id=? AND version=?
		RETURNING updated_at, version`,
		u.Username, u.PasswordHash, iso(u.TokensRevokedBefore), isoNowT(), u.ID, u.Version)
	var updated string
	if err := row.Scan(&updated, &u.Version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrConflict
		}
		return err
	}
	u.UpdatedAt = parseTimeOrZero(updated)
	return nil
}

// GetByUsername looks a user up by username, returning domain.ErrNotFound when
// there is no match. It queries r.db directly, not conn: both read methods are
// only called outside transactions (login, token refresh and current-user all
// run in request context), and with the pool capped at 1 connection, calling
// them inside a transaction would deadlock waiting for a connection. Do not
// make them transaction-aware and call them within one.
func (r *UserRepository) GetByUsername(ctx domain.Context, username string) (*identity.User, error) {
	return scanUser(r.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, tokens_revoked_before, created_at, updated_at, version
		 FROM users WHERE username = ?`, username))
}

// GetByID looks a user up by ID, returning domain.ErrNotFound when there is no
// match. Like GetByUsername it must only be called outside transactions.
func (r *UserRepository) GetByID(ctx domain.Context, id int64) (*identity.User, error) {
	return scanUser(r.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, tokens_revoked_before, created_at, updated_at, version
		 FROM users WHERE id = ?`, id))
}

func scanUser(row *sql.Row) (*identity.User, error) {
	var u identity.User
	var revoked, created, updated string
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &revoked, &created, &updated, &u.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.TokensRevokedBefore = parseTimeOrZero(revoked)
	u.CreatedAt = parseTimeOrZero(created)
	u.UpdatedAt = parseTimeOrZero(updated)
	return &u, nil
}

// parseTimeOrZero leniently parses RFC3339 (with or without the Nano suffix).
func parseTimeOrZero(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
