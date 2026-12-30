// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"testing"
)

// TestMigrateV3 opens a database that was migrated only up to v2, seeds it with
// the rows a real library has (directories, videos, subtitle candidates, sets,
// cues), then runs the real Migrate up to v3 and checks what v3 promises:
//   - not a single row is lost — the videos rebuild (DROP TABLE videos) must
//     not cascade through subtitle_candidates / subtitle_sets to the cues;
//   - the rebuilt videos table accepts source='online' and still rejects
//     anything outside the whitelist;
//   - online_videos exists with its unique identity index and cascades on
//     video deletion;
//   - subtitle_sets carries the three new columns with the documented defaults;
//   - PRAGMA foreign_key_check reports nothing and foreign keys are on again
//     after Migrate returns.
func TestMigrateV3(t *testing.T) {
	db, err := Open(t.TempDir() + "/v3.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Apply v1 and v2 only, then take the real migration path up to v3.
	if err := migrateToForTest(db, 2); err != nil {
		t.Fatalf("migrate to v2: %v", err)
	}
	seedV2Library(t, db)
	before := snapshotV2Counts(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Migrate applies every version above the current one, so a v2 database
	// ends up at the latest version, not at v3.
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Errorf("user_version = %d, want %d", version, len(migrations))
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != len(migrations) {
		t.Errorf("schema_migrations has %d rows, want %d", rows, len(migrations))
	}

	t.Run("nothing_lost", func(t *testing.T) {
		for table, want := range before {
			var got int
			if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("%s: %d rows after v3, want %d", table, got, want)
			}
		}
		// The FTS index is derived from cues and is not touched by v3: every
		// cue's text is still searchable under its own rowid.
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM cue_fts WHERE cue_fts MATCH 'text'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Errorf("cue_fts matches 'text' on %d rows, want 3 (the index must survive the videos rebuild)", n)
		}
	})

	t.Run("video_rows_intact", func(t *testing.T) {
		// Every column of a video must survive the table rebuild unchanged,
		// including NULL columns and the ones the copy lists explicitly.
		var path, fingerprint sql.NullString
		var directory sql.NullInt64
		var size, mtime, duration sql.NullInt64
		var source, filename, container, videoCodec, audioCodec, state string
		var probeErr sql.NullString
		var created, updated string
		err := db.QueryRow(`SELECT source, path, filename, size, mtime_ms, fingerprint, duration_ms, container,
			video_codec, audio_codec, state, probe_error, created_at, updated_at, directory_id
			FROM videos WHERE id = 1`).
			Scan(&source, &path, &filename, &size, &mtime, &fingerprint, &duration, &container,
				&videoCodec, &audioCodec, &state, &probeErr, &created, &updated, &directory)
		if err != nil {
			t.Fatal(err)
		}
		if source != "local" || path.String != "/media/a.mp4" || filename != "a.mp4" || state != "unchanged" ||
			!directory.Valid || directory.Int64 != 1 || !fingerprint.Valid || fingerprint.String != "fp-a" ||
			!duration.Valid || duration.Int64 != 60000 || container != "mkv" || probeErr.Valid ||
			created != "2026-01-01T00:00:00Z" || updated != "2026-01-02T00:00:00Z" {
			t.Errorf("video 1 did not survive the rebuild intact: source=%s path=%v filename=%s size=%v mtime=%v fp=%v dur=%v container=%s vc=%s ac=%s state=%s probe=%v created=%s updated=%s dir=%v",
				source, path, filename, size, mtime, fingerprint, duration, container, videoCodec, audioCodec, state, probeErr, created, updated, directory)
		}
		// Video 2 has a NULL directory and NULL fingerprint: NULLs must stay NULL.
		if err := db.QueryRow(`SELECT directory_id, fingerprint, path FROM videos WHERE id = 2`).
			Scan(&directory, &fingerprint, &path); err != nil {
			t.Fatal(err)
		}
		if directory.Valid || fingerprint.Valid || path.Valid {
			t.Errorf("video 2 NULL columns changed: directory=%v fingerprint=%v path=%v", directory, fingerprint, path)
		}
	})

	t.Run("videos_indexes_rebuilt", func(t *testing.T) {
		indexes := schemaObjects(t, db, "index")
		for _, name := range []string{"videos_owner_directory", "videos_owner_path", "videos_owner_fingerprint"} {
			found := false
			for _, idx := range indexes {
				if idx == name {
					found = true
				}
			}
			if !found {
				t.Errorf("index %q missing after the videos rebuild; have %v", name, indexes)
			}
		}
		if schemaObjectExists(t, db, "table", "videos_new") {
			t.Error("table videos_new still exists; the rename did not happen")
		}
	})

	t.Run("source_check", func(t *testing.T) {
		if _, err := db.Exec(`INSERT INTO videos(owner_id, directory_id, source, filename, state, created_at, updated_at)
			VALUES(1, NULL, 'online', '【官方双语】GCC 优化入门', 'added', '2026', '2026')`); err != nil {
			t.Errorf("source='online' rejected after v3: %v", err)
		}
		if _, err := db.Exec(`INSERT INTO videos(owner_id, directory_id, source, filename, state, created_at, updated_at)
			VALUES(1, NULL, 'remote', 'x', 'added', '2026', '2026')`); err == nil {
			t.Error("source='remote' must still violate the CHECK constraint")
		}
		if _, err := db.Exec(`INSERT INTO videos(owner_id, directory_id, source, filename, state, created_at, updated_at)
			VALUES(1, NULL, 'online', 'x', 'done', '2026', '2026')`); err == nil {
			t.Error("state='done' must still violate the CHECK constraint")
		}
	})

	t.Run("online_videos", func(t *testing.T) {
		// The 'online' video inserted by source_check has id 4 (autoincrement
		// after the three seeded videos).
		ins := func(videoID int64, owner int, platform, platformVideoID string, part int) error {
			_, err := db.Exec(`INSERT INTO online_videos(video_id, owner_id, platform, platform_video_id, part, page_url, title, created_at)
				VALUES(?, ?, ?, ?, ?, 'https://www.bilibili.com/video/BV1xx411c7mD?p=1', 't', '2026')`,
				videoID, owner, platform, platformVideoID, part)
			return err
		}
		if err := ins(4, 1, "bilibili", "BV1xx411c7mD", 1); err != nil {
			t.Fatalf("insert online_videos: %v", err)
		}
		if err := ins(3, 1, "bilibili", "BV1xx411c7mD", 1); err == nil {
			t.Error("a duplicate (owner, platform, platform_video_id, part) must violate online_videos_identity")
		}
		// A different part is a different video; a different owner is a different row.
		if err := ins(3, 1, "bilibili", "BV1xx411c7mD", 2); err != nil {
			t.Errorf("a different part must be accepted: %v", err)
		}
		// online_videos.video_id references videos(id): an unknown video is rejected.
		if err := ins(999, 1, "youtube", "dQw4w9WgXcQ", 1); err == nil {
			t.Error("online_videos.video_id must reference an existing videos row")
		}
		// Deleting the videos row cascades to online_videos (foreign keys on).
		if _, err := db.Exec(`DELETE FROM videos WHERE id = 3`); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM online_videos`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("online_videos has %d rows after deleting video 3, want 1 (the cascade did not run)", n)
		}
	})

	t.Run("subtitle_sets_columns", func(t *testing.T) {
		cols := tableColumns(t, db, "subtitle_sets")
		for _, c := range []string{"label", "auto_generated", "source_lang"} {
			if !cols[c] {
				t.Errorf("subtitle_sets lacks column %q; has %v", c, cols)
			}
		}
		// Existing rows get the documented defaults: label / source_lang NULL,
		// auto_generated 0.
		var label, sourceLang sql.NullString
		var auto int
		if err := db.QueryRow(`SELECT label, auto_generated, source_lang FROM subtitle_sets WHERE id = 1`).
			Scan(&label, &auto, &sourceLang); err != nil {
			t.Fatal(err)
		}
		if label.Valid || sourceLang.Valid || auto != 0 {
			t.Errorf("pre-v3 set defaults: label=%v auto=%d source_lang=%v, want NULL/0/NULL", label, auto, sourceLang)
		}
		// A new row can carry all three, and auto_generated still defaults to 0.
		if _, err := db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, label, auto_generated, source_lang, created_at, updated_at)
			VALUES(1, 1, 'ja', '自动生成', 1, 'ai-zh', '2026', '2026')`); err != nil {
			t.Fatalf("insert set with the new columns: %v", err)
		}
		if err := db.QueryRow(`SELECT label, auto_generated, source_lang FROM subtitle_sets WHERE video_id = 1 AND lang = 'ja'`).
			Scan(&label, &auto, &sourceLang); err != nil {
			t.Fatal(err)
		}
		if label.String != "自动生成" || auto != 1 || sourceLang.String != "ai-zh" {
			t.Errorf("new columns did not round-trip: label=%q auto=%d source_lang=%q", label.String, auto, sourceLang.String)
		}
	})

	t.Run("integrity", func(t *testing.T) {
		var fk int
		if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if fk != 1 {
			t.Errorf("PRAGMA foreign_keys = %d after Migrate, want 1 (the migration must switch them back on)", fk)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("foreign_key_check reports %d violation(s) after v3", n)
		}
		var integrity string
		if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
			t.Fatal(err)
		}
		if integrity != "ok" {
			t.Errorf("integrity_check = %q, want ok", integrity)
		}
	})

	t.Run("repeatable", func(t *testing.T) {
		// Migrate is idempotent: a second run neither errors nor re-applies v3
		// (which would fail on CREATE TABLE online_videos).
		if err := Migrate(db); err != nil {
			t.Fatalf("second Migrate: %v", err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != len(migrations) {
			t.Errorf("schema_migrations has %d rows after a second Migrate, want %d", rows, len(migrations))
		}
	})
}

// TestMigrateV3RestoresForeignKeysWhenFailing makes sure the without-FK path
// cannot leave the connection with foreign keys disabled: when the migration
// itself fails, Migrate returns the error and foreign keys are on again.
// The failure is provoked on the migration's own DDL: a leftover table named
// videos_new makes CREATE TABLE videos_new fail.
func TestMigrateV3RestoresForeignKeysWhenFailing(t *testing.T) {
	db, err := Open(t.TempDir() + "/v3-fail.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := migrateToForTest(db, 2); err != nil {
		t.Fatalf("migrate to v2: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE videos_new (x INTEGER)`); err != nil {
		t.Fatal(err)
	}

	err = Migrate(db)
	if err == nil {
		t.Fatal("Migrate must fail when CREATE TABLE videos_new fails")
	}
	var fk int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("PRAGMA foreign_keys = %d after a failed v3, want 1 (must be restored on failure too)", fk)
	}
	// The failed migration was rolled back: nothing of v3 is there.
	if schemaObjectExists(t, db, "table", "online_videos") {
		t.Error("online_videos exists after a rolled-back v3")
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Errorf("schema_migrations has %d rows after a rolled-back v3, want 2", rows)
	}
	// Once the obstacle is gone the migration succeeds (the leftover table is
	// dropped by the test, not by the migration).
	if _, err := db.Exec(`DROP TABLE videos_new`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate after removing the obstacle: %v", err)
	}
	if !schemaObjectExists(t, db, "table", "online_videos") {
		t.Error("online_videos missing after the retried v3")
	}
}

// migrateToForTest applies migrations 1..target through runMigration (the
// real path, including the without-FK handling) without going through
// Migrate's schema_migrations bootstrap twice.
func migrateToForTest(db *sql.DB, target int) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return err
	}
	for v := 1; v <= target; v++ {
		if err := runMigration(db, v); err != nil {
			return err
		}
	}
	return nil
}

// seedV2Library inserts a v2-shaped library: one user, one directory, two
// local videos (one fully probed, one bare), two candidates on video 1, two
// sets (en default, zh excluded) and three cues. This is the data the videos
// rebuild must not touch.
func seedV2Library(t *testing.T, db *sql.DB) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, query)
		}
	}
	const ts = "'2026-01-01T00:00:00Z'"
	exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1, 'u', 'h', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO media_directories(id, owner_id, path, created_at, updated_at) VALUES(1, 1, '/media', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, size, mtime_ms, fingerprint, duration_ms,
		container, video_codec, audio_codec, state, probe_error, created_at, updated_at)
		VALUES(1, 1, 1, 'local', '/media/a.mp4', 'a.mp4', 10, 1000, 'fp-a', 60000, 'mkv', 'h264', 'aac', 'unchanged', NULL,
		'2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z')`)
	exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(2, 1, NULL, 'local', NULL, 'b.mp4', 'added', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, state, created_at, updated_at)
		VALUES(3, 1, 1, 'local', '/media/c.mp4', 'c.mp4', 'changed', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO subtitle_candidates(id, owner_id, video_id, lang, kind, path, format, created_at, updated_at)
		VALUES(1, 1, 1, 'en', 'external', '/media/a.en.srt', 'srt', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO subtitle_candidates(id, owner_id, video_id, lang, kind, path, format, created_at, updated_at)
		VALUES(2, 1, 1, 'zh', 'embedded', NULL, 'ass', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO subtitle_candidates(id, owner_id, video_id, lang, kind, path, format, created_at, updated_at)
		VALUES(3, 1, 2, 'en', 'external', '/media/b.en.srt', 'srt', ` + ts + `, ` + ts + `)`)
	res := execResult(t, db, `INSERT INTO subtitle_sets(owner_id, video_id, lang, source_candidate_id, is_default, import_state, created_at, updated_at)
		VALUES(1, 1, 'en', 1, 1, 'imported', `+ts+`, `+ts+`)`)
	setID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if setID != 1 {
		t.Fatalf("first set id = %d, want 1", setID)
	}
	exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, source_candidate_id, is_default, excluded, import_state, created_at, updated_at)
		VALUES(1, 1, 'zh', 2, 0, 1, 'imported', ` + ts + `, ` + ts + `)`)
	exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, source_candidate_id, import_state, created_at, updated_at)
		VALUES(1, 2, 'en', 3, 'pending', ` + ts + `, ` + ts + `)`)
	for i, text := range []string{"text one", "text two", "text three"} {
		exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at)
			VALUES(1, ?, ?, ?, ?, '[]', `+ts+`, `+ts+`)`, i*1000, i*1000+900, text, text)
	}
}

func execResult(t *testing.T, db *sql.DB, query string, args ...any) sql.Result {
	t.Helper()
	res, err := db.Exec(query, args...)
	if err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
	return res
}

// snapshotV2Counts records the row counts of every table the v3 rebuild could
// damage; the test compares them after the migration.
func snapshotV2Counts(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{"media_directories", "videos", "subtitle_candidates", "subtitle_sets", "cues"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[table] = n
	}
	// Guard against a vacuous test: every seeded table is non-empty.
	for table, n := range out {
		if n == 0 {
			t.Fatalf("seed left %s empty; the no-loss assertions would be vacuous", table)
		}
	}
	return out
}

func tableColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	return cols
}

func schemaObjectExists(t *testing.T, db *sql.DB, objType, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?`, objType, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}
