// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// SettingsRepository stores cross-device settings.
type SettingsRepository struct{ db *sql.DB }

var _ settings.SettingsRepository = (*SettingsRepository)(nil)

// NewSettingsRepository expects a db opened by Open.
func NewSettingsRepository(db *sql.DB) *SettingsRepository { return &SettingsRepository{db: db} }

// LoadMap returns all settings for an owner as a flat key→value map, with
// defaults pre-filled as the fallback (settings.DefaultsFor: the factory
// default, or the deployment's URL for tts.url / language.url when one was
// injected). Stored rows overlay the defaults — including a stored "", which
// is how a user turns off a service the deployment pre-configured.
// Transaction-aware: the executor comes from conn(ctx, r.db) because the pool
// is capped at 1 connection and going straight to db inside a transaction
// would wait forever (see tx.go). No caller does that today, but PATCH
// settings writes several keys in one transaction and someone reading there
// someday would deadlock.
func (r *SettingsRepository) LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT key, value FROM user_settings WHERE owner_id=?`, int64(owner))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	m := map[string]string{}
	for k := range settings.Defaults {
		m[string(k)] = settings.DefaultsFor(k)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		m[k] = v
	}
	return m, rows.Err()
}

// Put writes one key. Transaction-aware: PATCH writes several keys in a single
// transaction so no partial write is left behind (see tx.go).
func (r *SettingsRepository) Put(ctx domain.Context, owner domain.OwnerID, key settings.Key, value string, now string) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO user_settings(owner_id, key, value, updated_at)
		VALUES(?,?,?,?)
		ON CONFLICT(owner_id, key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		int64(owner), string(key), value, now)
	return err
}
