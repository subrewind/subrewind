// SPDX-License-Identifier: AGPL-3.0-only

// Package sqlite provides the SQLite repository implementations and schema
// migrations.
package sqlite

import (
	"database/sql"
	"fmt"
)

// Open opens the database with WAL, foreign_keys and busy_timeout PRAGMAs.
func Open(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// modernc sqlite only establishes the connection on first use, so ping once.
	if err := db.Ping(); err != nil {
		return nil, err
	}
	// A pool of 1 serializes all access and gives a transaction exclusive use
	// (see tx.go).
	db.SetMaxOpenConns(1)
	return db, nil
}

// migrations holds the versioned migrations; each version runs in its own
// transaction and existing versions are never edited. v1 is the final shape of a
// fresh database — this project does not reuse any legacy database file, so
// there is no pre-v1 history to carry over.
var migrations = []string{
	`
CREATE TABLE users (
  id                    INTEGER PRIMARY KEY,
  username              TEXT NOT NULL,
  password_hash         TEXT NOT NULL,
  tokens_revoked_before TEXT NOT NULL DEFAULT '1970-01-01T00:00:00Z',
  version               INTEGER NOT NULL DEFAULT 0,
  created_at            TEXT NOT NULL,
  updated_at            TEXT NOT NULL
);
CREATE UNIQUE INDEX users_username ON users(username);

CREATE TABLE user_settings (
  owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key        TEXT NOT NULL,
  value      TEXT,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (owner_id, key)
);

-- themes stores site-wide appearance themes. The three builtin themes are not
-- inserted here: at migration time no users exist yet and themes belong to an
-- owner, so ThemeService.Seed writes them when the first account is created
-- (idempotent, re-seeds whenever the list is empty).
-- tokens is a JSON object (CSS variable name → 6-digit hex) stored as text;
-- structural validation lives in the domain layer.
-- Names are unique per owner ignoring case. COLLATE NOCASE only folds ASCII,
-- which matches the comparison used by ThemeService.Seed for idempotency:
-- "Sunset" and "sunset" are the same name to a user, and allowing both would
-- show two visually identical rows in the theme picker.
-- builtin marks protected rows: no rename, recolor or delete; the guard is in
-- the application layer, the column is only the marker.
CREATE TABLE themes (
  id         INTEGER PRIMARY KEY,
  owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  mode       TEXT NOT NULL CHECK(mode IN ('light','dark')),
  tokens     TEXT NOT NULL,
  builtin    INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX themes_owner_name ON themes(owner_id, name COLLATE NOCASE);
`,
}

// Migrate runs versioned migrations, recording the version both in the
// schema_migrations table and in PRAGMA user_version. The table lets this
// program tell which versions are still missing; user_version is SQLite's
// built-in marker readable without opening any table, and the reset-password
// command uses it to decide whether the database has been migrated.
func Migrate(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	var current int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	for v := current + 1; v <= len(migrations); v++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[v-1]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration v%d: %w", v, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, datetime('now'))`, v); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration v%d: %w", v, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
