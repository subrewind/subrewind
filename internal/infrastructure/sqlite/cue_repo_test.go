// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
)

// Regression: LemmaIndexProgress once fed json_each a comma-joined string, so
// ["en,zh"] was a single element and total/done dropped to zero as soon as a
// second language registered. The list must go through JSON serialization so
// every primary tag is its own element. Languages live on the subtitle set
// (JOIN subtitle_sets) and "und" sets always count toward total.
func TestLemmaIndexProgressMultiLang(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	seedSet(t, db, cueRepo, 1, "en", []string{"hello", "world"}, 0)
	seedSet(t, db, cueRepo, 2, "zh", []string{"你好", "世界"}, 0)
	seedSet(t, db, cueRepo, 3, "und", []string{"plain"}, 0)

	if _, err := db.Exec(`UPDATE cues SET lemma_text='hello!' WHERE set_id=1 AND text='hello'`); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		langs     []language.Tag
		wantTotal int64
		wantDone  int64
	}{
		{"en only", []language.Tag{"en"}, 3, 1},
		{"zh only", []language.Tag{"zh"}, 3, 0},
		{"en+zh", []language.Tag{"en", "zh"}, 5, 1},
		{"unregistered lang", []language.Tag{"ja"}, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			total, done, err := cueRepo.LemmaIndexProgress(context.Background(), tt.langs)
			if err != nil {
				t.Fatal(err)
			}
			if total != tt.wantTotal || done != tt.wantDone {
				t.Errorf("langs=%v: total=%d done=%d, want %d/%d", tt.langs, total, done, tt.wantTotal, tt.wantDone)
			}
		})
	}
}

// ftsCount counts the rows an FTS table returns for a MATCH expression.
func ftsCount(t *testing.T, db *sql.DB, table, expr string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE `+table+` MATCH ?`, expr).Scan(&n); err != nil {
		t.Fatalf("%s MATCH %q: %v", table, expr, err)
	}
	return n
}

// cueRow reads a cue's text and lemma_text (NULL rendered as "<null>"), to
// assert that the row and the indexes agree.
func cueRow(t *testing.T, db *sql.DB, id int64) (text, lemma string) {
	t.Helper()
	if err := db.QueryRow(`SELECT text, COALESCE(lemma_text, '<null>') FROM cues WHERE id=?`, id).Scan(&text, &lemma); err != nil {
		t.Fatalf("read cue %d: %v", id, err)
	}
	return text, lemma
}

func assertIntegrity(t *testing.T, db *sql.DB) {
	t.Helper()
	var integrity string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatal(err)
	}
	if integrity != "ok" {
		t.Fatalf("integrity_check = %q, want ok", integrity)
	}
}

// Trigger symmetry through the repository's own entry points: after every
// write the row's text / lemma_text and both FTS indexes must say the same
// thing, and the database must stay intact. Each subtest continues from the
// previous one's state (preconditions are asserted, not arranged).
func TestCueRepositoryKeepsIndexesInSync(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", []string{"alpha beta"}, 0)

	cues, err := cueRepo.ListBySet(ctx, 1)
	if err != nil || len(cues) != 1 {
		t.Fatalf("precondition: 1 cue, got %d (%v)", len(cues), err)
	}
	id := cues[0].ID

	t.Run("insert_batch_indexes_text_only", func(t *testing.T) {
		if ftsCount(t, db, "cue_fts", "alpha") != 1 {
			t.Fatalf("text index must have 1 row after InsertBatch, got %d", ftsCount(t, db, "cue_fts", "alpha"))
		}
		if ftsCount(t, db, "cue_lemma_fts", "alpha") != 0 {
			t.Fatal("lemma index must be empty after InsertBatch (lemma written as NULL)")
		}
		if _, lemma := cueRow(t, db, id); lemma != "<null>" {
			t.Fatalf("lemma must be NULL after InsertBatch, got %q", lemma)
		}
	})

	t.Run("update_lemma", func(t *testing.T) {
		if err := cueRepo.UpdateLemma(ctx, id, "alpha!", "{}"); err != nil {
			t.Fatal(err)
		}
		if _, lemma := cueRow(t, db, id); lemma != "alpha!" {
			t.Fatalf("lemma = %q, want alpha!", lemma)
		}
		if ftsCount(t, db, "cue_lemma_fts", "alpha") != 1 {
			t.Fatal("lemma index must have exactly 1 row after UpdateLemma")
		}
		if ftsCount(t, db, "cue_fts", "alpha") != 1 {
			t.Fatal("UpdateLemma must not touch the text index")
		}
		// Updating again swaps the entry instead of accumulating.
		if err := cueRepo.UpdateLemma(ctx, id, "alpha!!", "{}"); err != nil {
			t.Fatal(err)
		}
		if ftsCount(t, db, "cue_lemma_fts", "alpha") != 1 {
			t.Fatalf("lemma index must not accumulate on re-update, got %d", ftsCount(t, db, "cue_lemma_fts", "alpha"))
		}
		got, err := cueRepo.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.LemmaText != "alpha!!" || got.LemmaJSON != "{}" {
			t.Fatalf("Get must return the stored lemma, got %+v", got)
		}
	})

	t.Run("text_change_with_lemma_kept_is_rejected", func(t *testing.T) {
		// The repository has no editor in this scope, so the violating update is
		// issued as raw SQL: the trigger is the database's guarantee and must
		// hold no matter which path writes.
		if _, lemma := cueRow(t, db, id); lemma != "alpha!!" {
			t.Fatalf("precondition: lemma set by previous step, got %q", lemma)
		}
		_, err := db.Exec(`UPDATE cues SET text='gamma delta' WHERE id=?`, id)
		if err == nil {
			t.Fatal("changing text while keeping lemma must be rejected by cues_bu_lemma")
		}
		if !strings.Contains(err.Error(), "cue text changed without clearing lemma_text") {
			t.Fatalf("unexpected error: %v", err)
		}
		if text, lemma := cueRow(t, db, id); text != "alpha beta" || lemma != "alpha!!" {
			t.Fatalf("rejected update must leave the row untouched, got (%q, %q)", text, lemma)
		}
		if ftsCount(t, db, "cue_fts", "gamma") != 0 || ftsCount(t, db, "cue_fts", "alpha") != 1 {
			t.Fatal("rejected update must leave the text index untouched")
		}
		if ftsCount(t, db, "cue_lemma_fts", "alpha") != 1 {
			t.Fatal("rejected update must leave the lemma index untouched")
		}
		// ABORT rolls back only the statement; the connection stays usable.
		assertIntegrity(t, db)
	})

	t.Run("delete_by_set_clears_both_indexes", func(t *testing.T) {
		if ftsCount(t, db, "cue_lemma_fts", "alpha") != 1 {
			t.Fatal("precondition: lemma index has a row to delete")
		}
		if err := cueRepo.DeleteBySet(ctx, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := cueRepo.Get(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("deleted cue must read as ErrNotFound, got %v", err)
		}
		var textRows, lemmaRows int
		if err := db.QueryRow(`SELECT COUNT(*) FROM cue_fts`).Scan(&textRows); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM cue_lemma_fts`).Scan(&lemmaRows); err != nil {
			t.Fatal(err)
		}
		if textRows != 0 || lemmaRows != 0 {
			t.Fatalf("after deleting the only cue: cue_fts=%d cue_lemma_fts=%d, want 0/0", textRows, lemmaRows)
		}
		assertIntegrity(t, db)
	})
}

// After ClearAllLemma: lemma is NULL in every row, the lemma index is empty and
// the text index is untouched.
func TestCueClearAllLemma(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", []string{"one two", "three four"}, 0)
	cues, err := cueRepo.ListBySet(ctx, 1)
	if err != nil || len(cues) != 2 {
		t.Fatalf("precondition: 2 cues, got %d (%v)", len(cues), err)
	}
	for _, c := range cues {
		if err := cueRepo.UpdateLemma(ctx, c.ID, c.Text+"!", "{}"); err != nil {
			t.Fatal(err)
		}
	}
	if ftsCount(t, db, "cue_lemma_fts", "two") != 1 || ftsCount(t, db, "cue_lemma_fts", "four") != 1 {
		t.Fatal("precondition: lemma index has both rows")
	}
	if err := cueRepo.ClearAllLemma(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := cueRepo.CountRemainingLemma(ctx, "en"); err != nil || n != 2 {
		t.Fatalf("after ClearAllLemma remaining=%d (err %v), want 2", n, err)
	}
	if ftsCount(t, db, "cue_lemma_fts", "two") != 0 || ftsCount(t, db, "cue_lemma_fts", "four") != 0 {
		t.Fatal("lemma index must be empty after ClearAllLemma")
	}
	if ftsCount(t, db, "cue_fts", "two") != 1 {
		t.Fatal("ClearAllLemma must not touch the text index")
	}
	for _, c := range cues {
		if _, lemma := cueRow(t, db, c.ID); lemma != "<null>" {
			t.Fatalf("cue %d lemma = %q, want NULL after ClearAllLemma", c.ID, lemma)
		}
	}
	assertIntegrity(t, db)
}

// The WHERE of ClearAllLemma must cover both columns: a row whose lemma_text is
// NULL but lemma_json is set still has to be cleared, otherwise the stale JSON
// survives a rebuild and the lemmatizer (which filters on lemma_text IS NULL)
// never revisits it.
func TestCueClearAllLemmaCoversLemmaJSONOnly(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", []string{"json only"}, 0)
	// lemma_json set, lemma_text NULL: the shape a half-written lemma leaves.
	if _, err := db.Exec(`UPDATE cues SET lemma_json='{"orphan":1}' WHERE set_id=1`); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.ClearAllLemma(ctx); err != nil {
		t.Fatal(err)
	}
	var jsonLeft int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cues WHERE lemma_json IS NOT NULL`).Scan(&jsonLeft); err != nil {
		t.Fatal(err)
	}
	if jsonLeft != 0 {
		t.Fatalf("ClearAllLemma must clear lemma_json when lemma_text is already NULL, %d rows left", jsonLeft)
	}
}

// ListPendingLemma filters by the set's language and pages by id; CountRemainingLemma
// shares the scope.
func TestCueListPendingLemmaBySetLang(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", []string{"e1", "e2", "e3"}, 0)
	seedSet(t, db, cueRepo, 2, "zh", []string{"z1"}, 0)

	cues, _ := cueRepo.ListBySet(ctx, 1)
	if err := cueRepo.UpdateLemma(ctx, cues[0].ID, "e1!", "{}"); err != nil {
		t.Fatal(err)
	}
	page1, err := cueRepo.ListPendingLemma(ctx, "en", 0, 1)
	if err != nil || len(page1) != 1 || page1[0].Text != "e2" {
		t.Fatalf("page 1 = %+v (%v), want [e2]", page1, err)
	}
	page2, err := cueRepo.ListPendingLemma(ctx, "en", page1[0].ID, 10)
	if err != nil || len(page2) != 1 || page2[0].Text != "e3" {
		t.Fatalf("page 2 = %+v (%v), want [e3]", page2, err)
	}
	if n, err := cueRepo.CountRemainingLemma(ctx, "en"); err != nil || n != 2 {
		t.Fatalf("remaining en = %d (%v), want 2", n, err)
	}
	if n, err := cueRepo.CountRemainingLemma(ctx, "zh"); err != nil || n != 1 {
		t.Fatalf("remaining zh = %d (%v), want 1", n, err)
	}
	if n, err := cueRepo.CountTotal(ctx); err != nil || n != 4 {
		t.Fatalf("total = %d (%v), want 4", n, err)
	}
}

// The IDs InsertBatch backfills must be the real rowids: callers use them as
// entity keys. A block of cues is inserted first so the batch under test does
// not start at rowid 1 — without AUTOINCREMENT SQLite reuses the high-water
// mark, so only a still-present row pushes the next id up.
func TestCueInsertBatchFillsIDs(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	// Two cues under a scratch set on video 2 (dodges the (video, lang) unique
	// index of set 1); they stay, so the next rowid is 3, not 1.
	addVideo(t, db, 2)
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, created_at, updated_at)
		VALUES(9, 1, 2, 'en', '2026', '2026')`); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(ctx, 9, []indexing.Cue{
		{StartMs: 0, EndMs: 1, Text: "scratch 1"},
		{StartMs: 2, EndMs: 3, Text: "scratch 2"},
	}); err != nil {
		t.Fatal(err)
	}

	seedSet(t, db, cueRepo, 1, "en", nil, 0)
	cues := []indexing.Cue{
		{StartMs: 0, EndMs: 10, Text: "a"},
		{StartMs: 20, EndMs: 30, Text: "b"},
		{StartMs: 40, EndMs: 50, Text: "c"},
	}
	if err := cueRepo.InsertBatch(ctx, 1, cues); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT id, text FROM cues WHERE set_id=1 ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var wantIDs []int64
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			t.Fatal(err)
		}
		wantIDs = append(wantIDs, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(wantIDs) != len(cues) {
		t.Fatalf("got %d rows, want %d", len(wantIDs), len(cues))
	}
	if wantIDs[0] != 3 {
		t.Fatalf("precondition: first rowid = %d, want 3 (two scratch rows precede it)", wantIDs[0])
	}
	for i, c := range cues {
		if c.ID != wantIDs[i] {
			t.Fatalf("cue %d backfilled ID = %d, db rowid = %d", i, c.ID, wantIDs[i])
		}
		if c.SetID != 1 || c.CreatedAt == "" || c.UpdatedAt == "" {
			t.Fatalf("InsertBatch must fill SetID/CreatedAt/UpdatedAt, got %+v", c)
		}
	}
	// Each backfilled ID must read back its own cue.
	for i, c := range cues {
		got, err := cueRepo.Get(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Text != cues[i].Text {
			t.Fatalf("Get(%d) = %q, want %q (backfilled id points at the wrong row)", c.ID, got.Text, cues[i].Text)
		}
	}
}

func TestCueInsertBatchEmpty(t *testing.T) {
	_, cueRepo, _ := searchFixture(t)
	if n, _ := cueRepo.CountTotal(context.Background()); n != 0 {
		t.Fatalf("precondition: no cues, got %d", n)
	}
	if err := cueRepo.InsertBatch(context.Background(), 1, nil); err != nil {
		t.Fatalf("empty batch must be a no-op, got %v", err)
	}
	if n, _ := cueRepo.CountTotal(context.Background()); n != 0 {
		t.Fatalf("empty batch must insert nothing, got %d", n)
	}
}

// dbCueIDs reads (id, text) of a set's cues ordered by id, the ground truth the
// backfilled IDs are checked against.
func dbCueIDs(t *testing.T, db *sql.DB, setID int64) (ids []int64, texts []string) {
	t.Helper()
	rows, err := db.Query(`SELECT id, text FROM cues WHERE set_id=? ORDER BY id`, setID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		texts = append(texts, text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids, texts
}

// One InsertBatch above the SQLite variable limit (8 parameters per cue, so a
// single-statement insert fails from 4096 cues on with "too many SQL
// variables"). Every cue must land, each backfilled ID must be that cue's real
// rowid (text round-trips through Get), and the FTS trigger must have indexed
// the tail of the batch as well as the head — the chunks past the first are
// exactly what a naive split would drop.
func TestCueInsertBatchExceedsVariableLimit(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", nil, 0)
	// 3 full chunks plus a remainder, so the last chunk is partial too.
	const n = 2*cueInsertChunk + 37
	cues := make([]indexing.Cue, n)
	for i := range cues {
		cues[i] = indexing.Cue{StartMs: i * 10, EndMs: i*10 + 5, Text: fmt.Sprintf("line %d", i)}
	}
	if err := cueRepo.InsertBatch(ctx, 1, cues); err != nil {
		t.Fatalf("InsertBatch of %d cues: %v", n, err)
	}
	ids, texts := dbCueIDs(t, db, 1)
	if len(ids) != n {
		t.Fatalf("rows = %d, want %d", len(ids), n)
	}
	if len(setOfIDs(ids)) != n {
		t.Fatalf("backfilled ids must be distinct, got %d unique of %d", len(setOfIDs(ids)), n)
	}
	for i, c := range cues {
		if c.ID != ids[i] || c.Text != texts[i] {
			t.Fatalf("cue %d: backfilled id %d / text %q, db row %d / %q", i, c.ID, c.Text, ids[i], texts[i])
		}
		if c.SetID != 1 || c.CreatedAt == "" || c.UpdatedAt == "" {
			t.Fatalf("cue %d not stamped: %+v", i, c)
		}
	}
	// The ids are real keys: reading the last cue by its backfilled id must
	// return the last cue (a contiguous-ids shortcut would point elsewhere).
	last := cues[n-1]
	got, err := cueRepo.Get(ctx, last.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != last.Text {
		t.Fatalf("Get(%d) = %q, want %q", last.ID, got.Text, last.Text)
	}
	// FTS: a word only the tail carries.
	if ftsCount(t, db, "cue_fts", fmt.Sprintf("%d", n-1)) != 1 {
		t.Fatalf("the cue past the variable limit must be in the text index, got %d hits", ftsCount(t, db, "cue_fts", fmt.Sprintf("%d", n-1)))
	}
	if cnt, err := cueRepo.CountBySet(ctx, 1); err != nil || cnt != n {
		t.Fatalf("CountBySet = %d (%v), want %d", cnt, err, n)
	}
	assertIntegrity(t, db)
}

func setOfIDs(ids []int64) map[int64]struct{} {
	m := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		m[id] = struct{}{}
	}
	return m
}

// The id backfill must survive a rowid allocation that is not what a
// high-water-mark assumption predicts. Before the batch the top rowid is
// deleted (no AUTOINCREMENT, so SQLite hands that rowid to the next insert)
// and the batch spans two chunks. The rows still come out contiguous here —
// one statement cannot interleave with itself — so this case does not
// distinguish the chunked implementation from the old single statement; it
// pins that the chunking never derives ids across chunk boundaries from
// LastInsertId arithmetic, which would be wrong the moment another writer
// (or a freed rowid) sits between two chunks.
func TestCueInsertBatchIDsWithFreedTopRowid(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", nil, 0)
	// Two scratch rows under another set (video 2, dodging the (video, lang)
	// unique index); the higher one is deleted so its rowid is freed.
	addVideo(t, db, 2)
	if _, err := db.Exec(`INSERT INTO subtitle_sets(id, owner_id, video_id, lang, created_at, updated_at)
		VALUES(9, 1, 2, 'en', '2026', '2026')`); err != nil {
		t.Fatal(err)
	}
	if err := cueRepo.InsertBatch(ctx, 9, []indexing.Cue{{StartMs: 0, EndMs: 1, Text: "scratch a"}, {StartMs: 2, EndMs: 3, Text: "scratch b"}}); err != nil {
		t.Fatal(err)
	}
	var freed int64
	if err := db.QueryRow(`SELECT id FROM cues WHERE text='scratch b'`).Scan(&freed); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM cues WHERE id=?`, freed); err != nil {
		t.Fatal(err)
	}

	const n = cueInsertChunk + 5
	cues := make([]indexing.Cue, n)
	for i := range cues {
		cues[i] = indexing.Cue{StartMs: i * 10, EndMs: i*10 + 5, Text: fmt.Sprintf("line %d", i)}
	}
	if err := cueRepo.InsertBatch(ctx, 1, cues); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
	// Precondition: the first row really took the freed rowid, so the ids do
	// not start at freed + 1 and the allocation is not what a high-water-mark
	// assumption would predict.
	if cues[0].ID != freed {
		t.Fatalf("precondition: first cue should reuse the freed rowid %d, got %d", freed, cues[0].ID)
	}
	ids, texts := dbCueIDs(t, db, 1)
	if len(ids) != n {
		t.Fatalf("rows of set 1 = %d, want %d", len(ids), n)
	}
	for i, c := range cues {
		if c.ID != ids[i] || c.Text != texts[i] {
			t.Fatalf("cue %d: backfilled id %d, db row %d (%q)", i, c.ID, ids[i], texts[i])
		}
	}
	// The chunk boundary specifically: the first row of the second chunk.
	got, err := cueRepo.Get(ctx, cues[cueInsertChunk].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != cues[cueInsertChunk].Text {
		t.Fatalf("Get(%d) = %q, want %q (chunk boundary id points at the wrong row)", cues[cueInsertChunk].ID, got.Text, cues[cueInsertChunk].Text)
	}
}

// ListBySet orders by (start_ms, id): insertion order is deliberately shuffled;
// equal start_ms goes by id (= insertion order).
func TestCueListBySetOrdering(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", nil, 0)
	cues := []indexing.Cue{
		{StartMs: 3000, EndMs: 3100, Text: "third"},
		{StartMs: 1000, EndMs: 1500, Text: "first"},
		{StartMs: 1000, EndMs: 1200, Text: "second"}, // same start_ms, larger id → after first
		{StartMs: 2000, EndMs: 2100, Text: "fourth"},
	}
	if err := cueRepo.InsertBatch(ctx, 1, cues); err != nil {
		t.Fatal(err)
	}
	got, err := cueRepo.ListBySet(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, c := range got {
		texts = append(texts, c.Text)
	}
	want := []string{"first", "second", "fourth", "third"}
	if strings.Join(texts, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", texts, want)
	}
	if n, err := cueRepo.CountBySet(ctx, 1); err != nil || n != int64(len(want)) {
		t.Fatalf("CountBySet = %d (%v), want %d", n, err, len(want))
	}
}

// DeleteBySet and InsertBatch share a transaction: when the batch fails the old
// cues must still be there. With the pool capped at 1 connection this also
// proves both methods take the executor from the ctx.
func TestCueReimportRollsBackAtomically(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	seedSet(t, db, cueRepo, 1, "en", []string{"old one", "old two"}, 0)
	tx := NewTxManager(db)
	err := tx.WithTx(ctx, func(tctx domain.Context) error {
		if err := cueRepo.DeleteBySet(tctx, 1); err != nil {
			return err
		}
		if n, _ := cueRepo.CountBySet(tctx, 1); n != 0 {
			t.Fatalf("inside the tx the old cues must be gone, got %d", n)
		}
		// A set id that does not exist violates cues.set_id's foreign key, so the
		// insert fails after the delete already ran.
		if err := cueRepo.InsertBatch(tctx, 999999, []indexing.Cue{{StartMs: 0, EndMs: 1, Text: "never lands"}}); err == nil {
			t.Fatal("precondition: inserting a cue under a missing set must fail")
		}
		return errors.New("abort reimport")
	})
	if err == nil {
		t.Fatal("WithTx must propagate the error")
	}
	got, err := cueRepo.ListBySet(ctx, 1)
	if err != nil || len(got) != 2 || got[0].Text != "old one" {
		t.Fatalf("rollback must restore the old cues, got %+v (%v)", got, err)
	}
	if ftsCount(t, db, "cue_fts", "old") != 2 {
		t.Fatal("rollback must restore the text index entries too")
	}
	assertIntegrity(t, db)
}

// CountByDirectory counts via subtitle_sets → videos and isolates by owner.
func TestCueCountByDirectory(t *testing.T) {
	_, cueRepo, db := searchFixture(t)
	ctx := context.Background()
	const ts = "2026-01-01T00:00:00Z"
	if _, err := db.Exec(`INSERT INTO media_directories(id, owner_id, path, enabled, index_scope, created_at, updated_at)
		VALUES(2, 1, '/media2', 1, 1, ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	seedLocalVideo(t, db, 2, 2)
	seedSet(t, db, cueRepo, 1, "en", []string{"a", "b"}, 0)
	seedSetOn(t, db, cueRepo, 2, 2, "en", "other dir cue", 0)
	n, err := cueRepo.CountByDirectory(ctx, 1, 1)
	if err != nil || n != 2 {
		t.Fatalf("CountByDirectory(1) = %d (%v), want 2", n, err)
	}
	n, err = cueRepo.CountByDirectory(ctx, 1, 2)
	if err != nil || n != 1 {
		t.Fatalf("CountByDirectory(2) = %d (%v), want 1", n, err)
	}
	n, err = cueRepo.CountByDirectory(ctx, 2, 1)
	if err != nil || n != 0 {
		t.Fatalf("other owner CountByDirectory = %d (%v), want 0", n, err)
	}
	n, err = cueRepo.CountTotal(ctx)
	if err != nil || n != 3 {
		t.Fatalf("CountTotal = %d (%v), want 3", n, err)
	}
}
