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
// transaction and existing versions are never edited. v1 is the account and
// theme base — this project does not reuse any legacy database file, so there
// is no pre-v1 history to carry over; v2 is the media library, subtitles, cues,
// jobs and FTS5 indexes; v3 is the online-video storage; v4 is the directory
// scan timestamps.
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
	// v2 is the final shape of the media library, subtitles, cues, jobs and the
	// FTS5 indexes. All tables are new; v1 tables are not touched.
	`
-- index_scope is a boolean flag stored as 0/1: search only covers videos whose
-- directory has both enabled = 1 and index_scope = 1. Rows of other owners are
-- never reachable: every media query filters by owner_id, and directory_id /
-- video_id reference only ids the same owner can see.
CREATE TABLE media_directories (
  id             INTEGER PRIMARY KEY,
  owner_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  path           TEXT NOT NULL,
  host_path_hint TEXT,
  alias          TEXT,
  enabled        INTEGER NOT NULL DEFAULT 1,
  index_scope    INTEGER NOT NULL DEFAULT 1,
  sort_order     INTEGER NOT NULL DEFAULT 0,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);
CREATE UNIQUE INDEX media_directories_owner_path ON media_directories(owner_id, path);

-- Only local files are indexed. The source column is kept (not dropped) because
-- several code paths still guard on source != 'local'; no other value can be
-- written.
-- state is the scanner's view of the row relative to the file system, not a
-- user-facing status: added / unchanged / changed / moved / removed /
-- unsupported.
CREATE TABLE videos (
  id           INTEGER PRIMARY KEY,
  owner_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  directory_id INTEGER REFERENCES media_directories(id) ON DELETE CASCADE,
  source       TEXT NOT NULL CHECK(source IN ('local')),
  path         TEXT,
  filename     TEXT NOT NULL,
  size         INTEGER,
  mtime_ms     INTEGER,
  fingerprint  TEXT,
  duration_ms  INTEGER,
  container    TEXT,
  video_codec  TEXT,
  audio_codec  TEXT,
  state        TEXT NOT NULL DEFAULT 'added'
               CHECK(state IN ('added','unchanged','changed','moved','removed','unsupported')),
  probe_error  TEXT,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);
CREATE INDEX videos_owner_directory ON videos(owner_id, directory_id);
CREATE INDEX videos_owner_path ON videos(owner_id, path);
CREATE INDEX videos_owner_fingerprint ON videos(owner_id, fingerprint);

-- A candidate is one subtitle source bound to a video. kind 'uploaded' is
-- reserved: nothing writes it today, the slot is kept so user uploads do not
-- need a schema change later.
-- There is deliberately no unique index on (video_id, kind, path, stream_index):
-- the application layer owns candidate identity and resolves duplicates itself.
CREATE TABLE subtitle_candidates (
  id             INTEGER PRIMARY KEY,
  owner_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  video_id       INTEGER NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
  lang           TEXT,
  kind           TEXT NOT NULL CHECK(kind IN ('external','embedded','uploaded')),
  path           TEXT,
  stream_index   INTEGER,
  format         TEXT NOT NULL,
  title          TEXT,
  size           INTEGER,
  mtime_ms       INTEGER,
  source_changed INTEGER NOT NULL DEFAULT 0,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);
CREATE INDEX subtitle_candidates_video ON subtitle_candidates(video_id, lang);

-- A set is the imported, searchable subtitle of one language for one video,
-- derived from one candidate (source_candidate_id). import_state tracks that
-- derivation; excluded rows are hidden from search but keep their cues.
-- At most one set per (video, lang) and at most one default set per video.
CREATE TABLE subtitle_sets (
  id                  INTEGER PRIMARY KEY,
  owner_id            INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  video_id            INTEGER NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
  lang                TEXT NOT NULL,
  source_candidate_id INTEGER REFERENCES subtitle_candidates(id) ON DELETE SET NULL,
  offset_ms           INTEGER NOT NULL DEFAULT 0,
  is_default          INTEGER NOT NULL DEFAULT 0,
  excluded            INTEGER NOT NULL DEFAULT 0,
  import_state        TEXT NOT NULL DEFAULT 'pending'
                      CHECK(import_state IN ('pending','imported','failed')),
  import_error        TEXT,
  imported_at         TEXT,
  created_at          TEXT NOT NULL,
  updated_at          TEXT NOT NULL
);
CREATE UNIQUE INDEX subtitle_sets_video_lang ON subtitle_sets(video_id, lang);
CREATE UNIQUE INDEX subtitle_sets_default ON subtitle_sets(video_id) WHERE is_default = 1;

CREATE TABLE cues (
  id         INTEGER PRIMARY KEY,
  set_id     INTEGER NOT NULL REFERENCES subtitle_sets(id) ON DELETE CASCADE,
  start_ms   INTEGER NOT NULL,
  end_ms     INTEGER NOT NULL,
  text       TEXT NOT NULL,
  lemma_text TEXT,
  lemma_json TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX cues_set_start ON cues(set_id, start_ms, id);

-- Both FTS tables are external-content indexes over cues: the indexed text
-- lives in cues.text / cues.lemma_text, the FTS tables hold only the index.
-- They are kept in sync by the cues triggers below and must be maintained
-- symmetrically (every insert has a matching delete) or the index corrupts.
CREATE VIRTUAL TABLE cue_fts USING fts5(
  text, tokenize = "unicode61 remove_diacritics 2 tokenchars ''''",
  content = 'cues', content_rowid = 'id'
);
CREATE VIRTUAL TABLE cue_lemma_fts USING fts5(
  lemma_text, tokenize = 'unicode61',
  content = 'cues', content_rowid = 'id'
);

CREATE TRIGGER cues_ai AFTER INSERT ON cues BEGIN
  INSERT INTO cue_fts(rowid, text) VALUES (new.id, new.text);
  INSERT INTO cue_lemma_fts(rowid, lemma_text)
    SELECT new.id, new.lemma_text WHERE new.lemma_text IS NOT NULL;
END;

CREATE TRIGGER cues_ad AFTER DELETE ON cues BEGIN
  INSERT INTO cue_fts(cue_fts, rowid, text) VALUES('delete', old.id, old.text);
  INSERT INTO cue_lemma_fts(cue_lemma_fts, rowid, lemma_text)
    SELECT 'delete', old.id, old.lemma_text WHERE old.lemma_text IS NOT NULL;
END;

-- Changing the text of a cue requires clearing lemma_text: the lemmas belong to
-- the previous text and would make lemma search hit the wrong content. The
-- update is rejected up front (BEFORE) instead of silently dropping the index
-- entry in an AFTER trigger: doing the latter leaves a row that still carries a
-- lemma_text with no matching index entry, and the next update tries to delete
-- an entry that does not exist — in external content mode that has been
-- observed to corrupt the index ("database disk image is malformed").
CREATE TRIGGER cues_bu_lemma BEFORE UPDATE OF text ON cues
WHEN old.text IS NOT new.text AND new.lemma_text IS NOT NULL
BEGIN
  SELECT RAISE(ABORT, 'cue text changed without clearing lemma_text');
END;

-- Pure symmetric maintenance: delete the old entry when non-empty, insert the
-- new one when non-empty.
CREATE TRIGGER cues_au AFTER UPDATE OF text, lemma_text ON cues BEGIN
  INSERT INTO cue_fts(cue_fts, rowid, text)
    SELECT 'delete', old.id, old.text WHERE old.text IS NOT new.text;
  INSERT INTO cue_fts(rowid, text)
    SELECT new.id, new.text WHERE old.text IS NOT new.text;
  INSERT INTO cue_lemma_fts(cue_lemma_fts, rowid, lemma_text)
    SELECT 'delete', old.id, old.lemma_text WHERE old.lemma_text IS NOT NULL;
  INSERT INTO cue_lemma_fts(rowid, lemma_text)
    SELECT new.id, new.lemma_text WHERE new.lemma_text IS NOT NULL;
END;

-- scope names what a job applies to (e.g. a directory id or a set id); its
-- format depends on type and is interpreted by the job handler.
CREATE TABLE jobs (
  id          INTEGER PRIMARY KEY,
  owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  type        TEXT NOT NULL CHECK(type IN ('scan','reindex','rebuild-lemma','remove-directory','lemmatize')),
  scope       TEXT,
  state       TEXT NOT NULL DEFAULT 'queued'
              CHECK(state IN ('queued','running','succeeded','failed','cancelled','interrupted')),
  progress    REAL,
  detail      TEXT,
  error       TEXT,
  created_at  TEXT NOT NULL,
  started_at  TEXT,
  finished_at TEXT
);
CREATE INDEX jobs_owner_state ON jobs(owner_id, state, created_at DESC);
`,
	// v3 adds the storage for online videos (schema v3). Three things:
	// 1. online_videos: the platform identity of an online video. One row per
	//    playback page part, pointing at its videos row; a repeated identity
	//    (owner, platform, platform video id, part) is rejected by the unique
	//    index — re-capturing is supposed to update the existing row, so a
	//    duplicate would be a defect, not legitimate data.
	// 2. subtitle_sets gains three display columns: label (track name),
	//    auto_generated (whether the platform marked the track as generated) and
	//    source_lang (the platform's raw tag, e.g. Bilibili ai-zh; lang stays the
	//    normalised system code).
	// 3. videos is rebuilt so that source's CHECK accepts 'online'. SQLite cannot
	//    ALTER a CHECK constraint, hence create new → copy → drop → rename →
	//    recreate the three indexes. jobs is untouched: 'lemmatize' is already
	//    in its CHECK.
	//
	// The DROP TABLE videos below cascades: subtitle_candidates and
	// subtitle_sets both reference videos with ON DELETE CASCADE, and with
	// foreign keys enabled dropping a parent table performs an implicit
	// DELETE FROM videos first — which would wipe every subtitle set and cue.
	// This version is therefore listed in migrationsWithoutFK and runs with
	// foreign keys switched off outside the transaction (PRAGMA foreign_keys is
	// a no-op inside one); Migrate runs PRAGMA foreign_key_check afterwards.
	// The data copy goes to videos_new before the drop, so no row is lost.
	`
CREATE TABLE online_videos (
  video_id          INTEGER PRIMARY KEY REFERENCES videos(id) ON DELETE CASCADE,
  owner_id          INTEGER NOT NULL,
  platform          TEXT NOT NULL,
  platform_video_id TEXT NOT NULL,
  part              INTEGER NOT NULL DEFAULT 1,
  page_url          TEXT NOT NULL,
  title             TEXT,
  created_at        TEXT NOT NULL
);
CREATE UNIQUE INDEX online_videos_identity
  ON online_videos(owner_id, platform, platform_video_id, part);

ALTER TABLE subtitle_sets ADD COLUMN label TEXT;
ALTER TABLE subtitle_sets ADD COLUMN auto_generated INTEGER NOT NULL DEFAULT 0;
ALTER TABLE subtitle_sets ADD COLUMN source_lang TEXT;

CREATE TABLE videos_new (
  id           INTEGER PRIMARY KEY,
  owner_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  directory_id INTEGER REFERENCES media_directories(id) ON DELETE CASCADE,
  source       TEXT NOT NULL CHECK(source IN ('local','online')),
  path         TEXT,
  filename     TEXT NOT NULL,
  size         INTEGER,
  mtime_ms     INTEGER,
  fingerprint  TEXT,
  duration_ms  INTEGER,
  container    TEXT,
  video_codec  TEXT,
  audio_codec  TEXT,
  state        TEXT NOT NULL DEFAULT 'added'
               CHECK(state IN ('added','unchanged','changed','moved','removed','unsupported')),
  probe_error  TEXT,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL
);
INSERT INTO videos_new (id, owner_id, directory_id, source, path, filename, size, mtime_ms, fingerprint,
                        duration_ms, container, video_codec, audio_codec, state, probe_error, created_at, updated_at)
SELECT id, owner_id, directory_id, source, path, filename, size, mtime_ms, fingerprint,
       duration_ms, container, video_codec, audio_codec, state, probe_error, created_at, updated_at
  FROM videos;
DROP TABLE videos;
ALTER TABLE videos_new RENAME TO videos;
CREATE INDEX videos_owner_directory ON videos(owner_id, directory_id);
CREATE INDEX videos_owner_path ON videos(owner_id, path);
CREATE INDEX videos_owner_fingerprint ON videos(owner_id, fingerprint);
`,
	// v4 adds the two scan timestamps on media_directories. They are the only
	// stored part of a directory's scan state: the state itself (never started /
	// unfinished / finished) is derived from them plus two per-directory counts.
	// A stored state column was rejected on purpose — it goes stale exactly when
	// a job is interrupted, which is how a half-built lemma index ended up with
	// nobody left to finish it. Both columns are nullable: NULL means "never
	// happened".
	`
ALTER TABLE media_directories ADD COLUMN scan_started_at TEXT;
ALTER TABLE media_directories ADD COLUMN scan_completed_at TEXT;
`,
}

// migrationsWithoutFK lists the versions that must run with foreign keys
// switched off, because they DROP a table that other tables reference with
// ON DELETE CASCADE: with foreign keys on, SQLite treats DROP TABLE as an
// implicit DELETE FROM first and the cascades would wipe the child rows.
// PRAGMA foreign_keys is a no-op inside a transaction, so Migrate switches it
// off before db.Begin and back on after commit (see runMigration). The pool is
// capped at one connection (Open), so the PRAGMA lands on the only connection
// there is and cannot race with other work.
var migrationsWithoutFK = map[int]bool{3: true}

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
		if err := runMigration(db, v); err != nil {
			return err
		}
	}
	return nil
}

// runMigration applies migration v in its own transaction and records it. A
// version listed in migrationsWithoutFK runs with foreign keys disabled on the
// connection: switched off before Begin (the PRAGMA is a no-op inside a
// transaction), switched back on after the transaction ends — whether it
// committed or not, so a failed migration never leaves foreign keys off — and
// followed by PRAGMA foreign_key_check, which must return no row.
func runMigration(db *sql.DB, v int) error {
	withoutFK := migrationsWithoutFK[v]
	if withoutFK {
		if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
			return fmt.Errorf("disable foreign keys for migration v%d: %w", v, err)
		}
	}
	err := applyMigration(db, v)
	if withoutFK {
		// Switch foreign keys back on whatever happened above: an error here is
		// reported after the migration's own error, which is the more useful one.
		if _, fkErr := db.Exec(`PRAGMA foreign_keys = ON`); fkErr != nil && err == nil {
			err = fmt.Errorf("re-enable foreign keys after migration v%d: %w", v, fkErr)
		}
		if err == nil {
			if violations, checkErr := foreignKeyViolations(db); checkErr != nil {
				err = fmt.Errorf("foreign_key_check after migration v%d: %w", v, checkErr)
			} else if len(violations) > 0 {
				err = fmt.Errorf("migration v%d left %d foreign key violation(s): %v", v, len(violations), violations)
			}
		}
	}
	return err
}

// applyMigration runs the migration's SQL and its bookkeeping in one
// transaction, rolling back on any error.
func applyMigration(db *sql.DB, v int) error {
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
	return tx.Commit()
}

// foreignKeyViolations returns one entry per row PRAGMA foreign_key_check
// reports, as "table:rowid→parent".
func foreignKeyViolations(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT "table", rowid, parent FROM pragma_foreign_key_check`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var table string
		var rowid sql.NullInt64
		var parent sql.NullString
		if err := rows.Scan(&table, &rowid, &parent); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%s:%d→%s", table, rowid.Int64, parent.String))
	}
	return out, rows.Err()
}
