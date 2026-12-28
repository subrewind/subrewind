// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"strings"
	"testing"
)

// mediaFixture opens a fresh database in a temp dir and runs every migration.
func mediaFixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(t.TempDir() + "/media.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

// ftsShadowSuffixes are the shadow tables FTS5 creates for every virtual table
// (cue_fts_data, cue_fts_idx, ...). They are implementation detail, not schema.
var ftsShadowSuffixes = []string{"_config", "_data", "_docsize", "_idx"}

// isFtsShadow reports whether name is one of an FTS5 table's shadow tables.
func isFtsShadow(name string) bool {
	for _, suffix := range ftsShadowSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// schemaObjects returns the names of schema objects of the given type, sorted
// by name so the result can be compared as a set. FTS5 shadow tables are
// excluded.
func schemaObjects(t *testing.T, db *sql.DB, kind string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = ? ORDER BY name`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		if kind == "table" && isFtsShadow(n) {
			continue
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

// The null helpers define the "absent" convention the media repositories rely
// on: empty string / nil pointer become NULL, never an empty string or 0. This
// matters for lemma_text in particular: the cues_bu_lemma trigger tests
// IS NOT NULL, so an empty string would be treated as "has lemma" and block
// legitimate text updates.
func TestNullHelpers(t *testing.T) {
	if got := nullStr(""); got.Valid {
		t.Errorf("nullStr(\"\") = %+v, want invalid (NULL)", got)
	}
	if got := nullStr("x"); !got.Valid || got.String != "x" {
		t.Errorf("nullStr(\"x\") = %+v, want valid \"x\"", got)
	}

	if got := nullInt64(nil); got.Valid {
		t.Errorf("nullInt64(nil) = %+v, want invalid (NULL)", got)
	}
	v := int64(7)
	if got := nullInt64(&v); !got.Valid || got.Int64 != 7 {
		t.Errorf("nullInt64(&7) = %+v, want valid 7", got)
	}

	if got := nullInt(nil); got.Valid {
		t.Errorf("nullInt(nil) = %+v, want invalid (NULL)", got)
	}
	n := 3
	if got := nullInt(&n); !got.Valid || got.Int64 != 3 {
		t.Errorf("nullInt(&3) = %+v, want valid 3", got)
	}
	// A zero value is a real value, not NULL: a stream_index of 0 is an
	// embedded stream and must round-trip as 0.
	zero := 0
	if got := nullInt(&zero); !got.Valid || got.Int64 != 0 {
		t.Errorf("nullInt(&0) = %+v, want valid 0 (not NULL)", got)
	}

	// The convention is what the trigger actually enforces: writing an empty
	// string into lemma_text is rejected on a text change, writing NULL is
	// allowed.
	db := mediaFixture(t)
	setID := mediaSeed(t, db)
	res, err := db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at)
		VALUES(?, 0, 1000, 'a', ?, ?, '2026', '2026')`, setID, nullStr(""), nullStr(""))
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE cues SET text = 'b' WHERE id = ?`, id); err != nil {
		t.Errorf("text change with lemma stored as NULL must be allowed: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at)
		VALUES(?, 0, 1000, 'a', ?, ?, '2026', '2026')`, setID, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE cues SET text = 'b' WHERE lemma_text = ''`); err == nil {
		t.Error("text change with lemma_text stored as '' must be rejected by cues_bu_lemma")
	}
}

// mediaSeed inserts the rows a cue needs: one user, one directory, one video,
// one candidate, one set. It returns the set id.
func mediaSeed(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u1','h','2026','2026')`,
		`INSERT INTO media_directories(id, owner_id, path, created_at, updated_at) VALUES(1, 1, '/media', '2026', '2026')`,
		`INSERT INTO videos(id, owner_id, directory_id, source, path, filename, created_at, updated_at)
		   VALUES(1, 1, 1, 'local', '/media/a.mp4', 'a.mp4', '2026', '2026')`,
		`INSERT INTO subtitle_candidates(id, owner_id, video_id, lang, kind, path, format, created_at, updated_at)
		   VALUES(1, 1, 1, 'en', 'external', '/media/a.en.srt', 'srt', '2026', '2026')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	res, err := db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, source_candidate_id, created_at, updated_at)
		VALUES(1, 1, 'en', 1, '2026', '2026')`)
	if err != nil {
		t.Fatal(err)
	}
	setID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return setID
}

// insertCue inserts one cue. An empty lemmaText means "no lemma yet" and is
// stored as NULL, which is how the repositories write it (nullStr) and what
// the triggers and the lemmatizer's `lemma_text IS NULL` filter expect.
func insertCue(t *testing.T, db *sql.DB, setID int64, text, lemmaText string) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO cues(set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at)
		VALUES(?, 0, 1000, ?, ?, ?, '2026', '2026')`, setID, text, nullStr(lemmaText), nullStr(lemmaText))
	if err != nil {
		t.Fatalf("insert cue: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// ftsMatches counts the rows the FTS table returns for a query restricted to
// one rowid. A cue whose text is in the index matches its own rowid; a cue
// that was removed from the index does not.
func ftsMatches(t *testing.T, db *sql.DB, table, column string, rowid int64, term string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE `+table+` MATCH ? AND rowid = ?`,
		column+":"+term, rowid).Scan(&n); err != nil {
		t.Fatalf("query %s: %v", table, err)
	}
	return n
}

// TestMigrateCreatesMediaSchema checks the shape of a fresh database after
// every migration (currently v3): the tables, the FTS5 external-content
// indexes, the triggers and the indexes the repositories rely on. The
// version-specific additions of v3 (online_videos, the three subtitle_sets
// columns, the videos CHECK) are covered by TestMigrateV3.
func TestMigrateCreatesMediaSchema(t *testing.T) {
	db := mediaFixture(t)

	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Errorf("user_version = %d, want %d", version, len(migrations))
	}

	tables := schemaObjects(t, db, "table")
	wantTables := []string{
		"cue_fts", "cue_lemma_fts", "cues", "jobs", "media_directories", "online_videos",
		"schema_migrations", "subtitle_candidates", "subtitle_sets", "themes",
		"user_settings", "users", "videos",
	}
	if strings.Join(tables, ",") != strings.Join(wantTables, ",") {
		t.Errorf("tables = %v, want %v", tables, wantTables)
	}

	// The FTS tables are listed as tables in sqlite_master; make sure they are
	// really external-content FTS5 tables over cues rather than ordinary ones.
	// Whitespace in the stored DDL is collapsed before matching.
	for _, name := range []string{"cue_fts", "cue_lemma_fts"} {
		var sqlText string
		if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = ?`, name).Scan(&sqlText); err != nil {
			t.Fatal(err)
		}
		flat := strings.Join(strings.Fields(sqlText), "")
		if !strings.Contains(flat, "USINGfts5(") || !strings.Contains(flat, "content='cues'") || !strings.Contains(flat, "content_rowid='id'") {
			t.Errorf("%s is not an external-content FTS5 table over cues: %s", name, sqlText)
		}
	}
	// The tokenizers differ on purpose: cue_fts keeps apostrophes inside tokens
	// and folds diacritics for user queries; cue_lemma_fts indexes normalized
	// lemmas and needs neither.
	var cueDDL, lemmaDDL string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'cue_fts'`).Scan(&cueDDL); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'cue_lemma_fts'`).Scan(&lemmaDDL); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cueDDL, `tokenize = "unicode61 remove_diacritics 2 tokenchars ''''"`) {
		t.Errorf("cue_fts tokenizer changed: %s", cueDDL)
	}
	if !strings.Contains(lemmaDDL, `tokenize = 'unicode61'`) {
		t.Errorf("cue_lemma_fts tokenizer changed: %s", lemmaDDL)
	}

	triggers := schemaObjects(t, db, "trigger")
	wantTriggers := []string{"cues_ad", "cues_ai", "cues_au", "cues_bu_lemma"}
	if strings.Join(triggers, ",") != strings.Join(wantTriggers, ",") {
		t.Errorf("triggers = %v, want %v", triggers, wantTriggers)
	}

	// Every index the media repositories rely on must exist, including the
	// partial unique index on the default set.
	indexes := schemaObjects(t, db, "index")
	for _, name := range []string{
		"media_directories_owner_path",
		"videos_owner_directory", "videos_owner_path", "videos_owner_fingerprint",
		"online_videos_identity",
		"subtitle_candidates_video",
		"subtitle_sets_video_lang", "subtitle_sets_default",
		"cues_set_start",
		"jobs_owner_state",
	} {
		found := false
		for _, idx := range indexes {
			if idx == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("index %q missing; have %v", name, indexes)
		}
	}
}

// The CHECK constraints are part of the contract: the media repositories rely
// on the database rejecting out-of-whitelist values.
func TestMigrateCheckConstraints(t *testing.T) {
	db := mediaFixture(t)
	mediaSeed(t, db)

	insertVideo := func(source, state string) error {
		_, err := db.Exec(`INSERT INTO videos(owner_id, directory_id, source, filename, state, created_at, updated_at)
			VALUES(1, 1, ?, 'x', ?, '2026', '2026')`, source, state)
		return err
	}
	if err := insertVideo("local", "unchanged"); err != nil {
		t.Errorf("source=local state=unchanged rejected: %v", err)
	}
	// 'online' is the source of an extension-captured video (schema v3); it
	// has no directory, but the CHECK only guards the value.
	if err := insertVideo("online", "added"); err != nil {
		t.Errorf("source=online state=added rejected: %v", err)
	}
	for _, state := range []string{"added", "changed", "moved", "removed", "unsupported"} {
		if err := insertVideo("local", state); err != nil {
			t.Errorf("state=%s rejected: %v", state, err)
		}
	}
	if err := insertVideo("remote", "added"); err == nil {
		t.Error("source='remote' must violate the CHECK constraint")
	}
	if err := insertVideo("local", "done"); err == nil {
		t.Error("state='done' must violate the CHECK constraint")
	}

	insertJob := func(typ, state string) error {
		_, err := db.Exec(`INSERT INTO jobs(owner_id, type, state, created_at) VALUES(1, ?, ?, '2026')`, typ, state)
		return err
	}
	for _, typ := range []string{"scan", "reindex", "rebuild-lemma", "remove-directory", "lemmatize"} {
		if err := insertJob(typ, "queued"); err != nil {
			t.Errorf("job type %s rejected: %v", typ, err)
		}
	}
	for _, typ := range []string{"regenerate", "export-subtitle", "cut-reference", "transcode"} {
		if err := insertJob(typ, "queued"); err == nil {
			t.Errorf("job type %s must violate the CHECK constraint", typ)
		}
	}
	if err := insertJob("scan", "paused"); err == nil {
		t.Error("job state 'paused' must violate the CHECK constraint")
	}

	for _, kind := range []string{"external", "embedded", "uploaded"} {
		_, err := db.Exec(`INSERT INTO subtitle_candidates(owner_id, video_id, lang, kind, format, created_at, updated_at)
			VALUES(1, 1, 'de', ?, 'srt', '2026', '2026')`, kind)
		if err != nil {
			t.Errorf("candidate kind %s rejected: %v", kind, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO subtitle_candidates(owner_id, video_id, lang, kind, format, created_at, updated_at)
		VALUES(1, 1, 'fr', 'burned-in', 'srt', '2026', '2026')`); err == nil {
		t.Error("candidate kind 'burned-in' must violate the CHECK constraint")
	}

	// One set per (video, lang) and one default per video.
	if _, err := db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, created_at, updated_at)
		VALUES(1, 1, 'en', '2026', '2026')`); err == nil {
		t.Error("a second 'en' set for the same video must violate subtitle_sets_video_lang")
	}
	if _, err := db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, is_default, created_at, updated_at)
		VALUES(1, 1, 'de', 1, '2026', '2026')`); err != nil {
		t.Fatalf("first default set: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, is_default, created_at, updated_at)
		VALUES(1, 1, 'fr', 1, '2026', '2026')`); err == nil {
		t.Error("a second default set for the same video must violate subtitle_sets_default")
	}
	if _, err := db.Exec(`INSERT INTO subtitle_sets(owner_id, video_id, lang, import_state, created_at, updated_at)
		VALUES(1, 1, 'ja', 'indexed', '2026', '2026')`); err == nil {
		t.Error("import_state 'indexed' must violate the CHECK constraint")
	}
}

func TestCueTriggersMaintainFtsIndexes(t *testing.T) {
	db := mediaFixture(t)
	setID := mediaSeed(t, db)

	// Insert: both indexes get an entry.
	id := insertCue(t, db, setID, "hello world", "hello world")
	if n := ftsMatches(t, db, "cue_fts", "text", id, "hello"); n != 1 {
		t.Errorf("cue_fts matches after insert = %d, want 1", n)
	}
	if n := ftsMatches(t, db, "cue_lemma_fts", "lemma_text", id, "world"); n != 1 {
		t.Errorf("cue_lemma_fts matches after insert = %d, want 1", n)
	}

	// Changing the text without clearing lemma_text is rejected.
	_, err := db.Exec(`UPDATE cues SET text = 'goodbye world' WHERE id = ?`, id)
	if err == nil {
		t.Fatal("changing text while lemma_text is set must fail")
	}
	if !strings.Contains(err.Error(), "cue text changed without clearing lemma_text") {
		t.Errorf("err = %v, want 'cue text changed without clearing lemma_text'", err)
	}
	var text string
	if err := db.QueryRow(`SELECT text FROM cues WHERE id = ?`, id).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if text != "hello world" {
		t.Errorf("rejected update must leave the row untouched, text = %q", text)
	}

	// Changing the text and clearing lemma_text succeeds; cue_fts reflects the
	// new text and cue_lemma_fts no longer has the row.
	if _, err := db.Exec(`UPDATE cues SET text = 'goodbye world', lemma_text = NULL, lemma_json = NULL WHERE id = ?`, id); err != nil {
		t.Fatalf("update with lemma cleared: %v", err)
	}
	if n := ftsMatches(t, db, "cue_fts", "text", id, "goodbye"); n != 1 {
		t.Errorf("cue_fts matches for new text = %d, want 1", n)
	}
	if n := ftsMatches(t, db, "cue_fts", "text", id, "hello"); n != 0 {
		t.Errorf("cue_fts still matches the old text: %d, want 0", n)
	}
	if n := ftsMatches(t, db, "cue_lemma_fts", "lemma_text", id, "world"); n != 0 {
		t.Errorf("cue_lemma_fts matches after clearing lemma = %d, want 0", n)
	}

	// Setting lemma_text later (text unchanged) is allowed and indexes it.
	if _, err := db.Exec(`UPDATE cues SET lemma_text = 'goodbye world', lemma_json = 'goodbye world' WHERE id = ?`, id); err != nil {
		t.Fatalf("set lemma_text: %v", err)
	}
	if n := ftsMatches(t, db, "cue_lemma_fts", "lemma_text", id, "goodbye"); n != 1 {
		t.Errorf("cue_lemma_fts matches after setting lemma = %d, want 1", n)
	}

	// Delete: both indexes are clean.
	if _, err := db.Exec(`DELETE FROM cues WHERE id = ?`, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := ftsMatches(t, db, "cue_fts", "text", id, "goodbye"); n != 0 {
		t.Errorf("cue_fts matches after delete = %d, want 0", n)
	}
	if n := ftsMatches(t, db, "cue_lemma_fts", "lemma_text", id, "goodbye"); n != 0 {
		t.Errorf("cue_lemma_fts matches after delete = %d, want 0", n)
	}
}

// A cue that never had lemma_text must not break insert, update or delete: the
// triggers only touch cue_lemma_fts when the value is non-empty.
func TestCueTriggersWithoutLemma(t *testing.T) {
	db := mediaFixture(t)
	setID := mediaSeed(t, db)

	id := insertCue(t, db, setID, "plain cue", "")
	if n := ftsMatches(t, db, "cue_fts", "text", id, "plain"); n != 1 {
		t.Errorf("cue_fts matches after insert = %d, want 1", n)
	}
	if n := ftsMatches(t, db, "cue_lemma_fts", "lemma_text", id, "plain"); n != 0 {
		t.Errorf("cue_lemma_fts matches without lemma = %d, want 0", n)
	}
	if _, err := db.Exec(`UPDATE cues SET text = 'edited cue' WHERE id = ?`, id); err != nil {
		t.Fatalf("text change without lemma must be allowed: %v", err)
	}
	if n := ftsMatches(t, db, "cue_fts", "text", id, "edited"); n != 1 {
		t.Errorf("cue_fts matches for edited text = %d, want 1", n)
	}
	if _, err := db.Exec(`DELETE FROM cues WHERE id = ?`, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := ftsMatches(t, db, "cue_fts", "text", id, "edited"); n != 0 {
		t.Errorf("cue_fts matches after delete = %d, want 0", n)
	}
}

// Migrating an already-migrated database is a no-op: no error, no second copy
// of any object, no extra schema_migrations row.
func TestMigrateIsRepeatable(t *testing.T) {
	db := mediaFixture(t)
	before := schemaObjects(t, db, "table")
	for range 2 {
		if err := Migrate(db); err != nil {
			t.Fatalf("second Migrate: %v", err)
		}
	}
	if after := schemaObjects(t, db, "table"); strings.Join(after, ",") != strings.Join(before, ",") {
		t.Errorf("tables changed after re-running Migrate: %v -> %v", before, after)
	}
	var rows, version int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != len(migrations) {
		t.Errorf("schema_migrations has %d rows, want %d", rows, len(migrations))
	}
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Errorf("user_version = %d, want %d", version, len(migrations))
	}
}
