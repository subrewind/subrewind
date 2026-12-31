// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
)

// JobRepository implements indexing.JobRepository. Every method goes through
// conn(ctx, r.db): the pool is capped at 1 connection, so reaching straight for
// db inside a transaction would wait for a connection forever (see tx.go).
type JobRepository struct{ db *sql.DB }

var (
	_ indexing.JobRepository = (*JobRepository)(nil)
	_ indexing.CueRepository = (*CueRepository)(nil)
)

// NewJobRepository expects a db opened by Open.
func NewJobRepository(db *sql.DB) *JobRepository { return &JobRepository{db: db} }

// jobCols lists the columns read for a job; scanJob's order matches it.
const jobCols = `id, owner_id, type, scope, state, progress, detail, error, created_at, started_at, finished_at`

// Create inserts a job and fills its ID.
func (r *JobRepository) Create(ctx domain.Context, j *indexing.Job) error {
	res, err := conn(ctx, r.db).ExecContext(ctx, `INSERT INTO jobs(owner_id, type, scope, state, progress, detail, error, created_at)
		VALUES(?,?,?,?,?,?,?,?)`,
		int64(j.OwnerID), j.Type, nullStr(j.Scope), j.State, nil, nullStr(j.Detail), nullStr(j.Error), j.CreatedAt)
	if err != nil {
		return err
	}
	j.ID, err = res.LastInsertId()
	return err
}

// Get returns the job by ID; domain.ErrNotFound when absent or owned by somebody else.
func (r *JobRepository) Get(ctx domain.Context, owner domain.OwnerID, id int64) (*indexing.Job, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id=? AND owner_id=?`, id, int64(owner))
	return scanJob(row)
}

// List pages through jobs newest first (id < afterID). owner == 0 means "every
// owner": the startup recovery path lists jobs across all users.
func (r *JobRepository) List(ctx domain.Context, owner domain.OwnerID, q indexing.JobQuery, afterID int64, limit int) ([]indexing.Job, error) {
	where := ``
	args := []any{}
	if owner != 0 {
		where += `owner_id = ?`
		args = append(args, int64(owner))
	}
	if q.State != "" {
		if where != "" {
			where += ` AND`
		}
		where += ` state = ?`
		args = append(args, q.State)
	}
	if q.Type != "" {
		if where != "" {
			where += ` AND`
		}
		where += ` type = ?`
		args = append(args, q.Type)
	}
	if where != "" {
		where += ` AND`
	}
	where += ` id < ?`
	args = append(args, afterID)
	rows, err := conn(ctx, r.db).QueryContext(ctx,
		`SELECT `+jobCols+` FROM jobs WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []indexing.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// Update writes the mutable columns back (state machine fields plus progress and
// error). The caller is responsible for having gone through the Job aggregate's
// Mark* methods; the repository does not validate transitions.
func (r *JobRepository) Update(ctx domain.Context, j *indexing.Job) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE jobs SET state=?, progress=?, detail=?, error=?, started_at=?, finished_at=?
		WHERE id=?`,
		j.State, nullFloat(j.Progress), nullStr(j.Detail), nullStr(j.Error),
		nullStr(j.StartedAt), nullStr(j.FinishedAt), j.ID)
	return err
}

// ClaimQueued is the worker's pickup as a compare-and-set: only when the row is
// still queued right now does it become running. RowsAffected == 1 means this
// call won the right to execute; 0 means somebody else got there first (or the
// job was cancelled / interrupted meanwhile) and the caller must back off.
//
// started_at comes from j.StartedAt: the caller first computes the target
// fields on its snapshot with Job.MarkRunning(now) (which also validates the
// snapshot's state); this method only lands them atomically.
func (r *JobRepository) ClaimQueued(ctx domain.Context, j *indexing.Job) (bool, error) {
	res, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE jobs SET state=?, started_at=?
		WHERE id=? AND state=?`,
		indexing.JobRunning, nullStr(j.StartedAt), j.ID, indexing.JobQueued)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// CountActive counts the owner's queued / running jobs of one type; the use
// case uses it for mutual exclusion.
func (r *JobRepository) CountActive(ctx domain.Context, owner domain.OwnerID, jobType string) (int64, error) {
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs
		WHERE owner_id=? AND type=? AND state IN ('queued','running')`, int64(owner), jobType).Scan(&n)
	return n, err
}

// ListActive lists the owner's queued / running jobs of any of types, id
// ascending. The types are interpolated into the IN list: they are code
// constants chosen by the caller, never user input.
func (r *JobRepository) ListActive(ctx domain.Context, owner domain.OwnerID, types []string) ([]indexing.Job, error) {
	if len(types) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(types)+1)
	args = append(args, int64(owner))
	for _, t := range types {
		args = append(args, t)
	}
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT `+jobCols+` FROM jobs
		WHERE owner_id=? AND type IN (`+strings.Repeat("?,", len(types)-1)+`?) AND state IN ('queued','running')
		ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []indexing.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// UpdateScopeIfUnchanged rewrites scope from expected to next if and only if the
// job is still in flight and its scope still equals expected — one statement
// holding both conditions, RowsAffected == 1 means the merge took effect.
// `scope IS ?` is the NULL-safe comparison: the scope of a full-scan job is
// NULL and `=` is never true for NULL, so `=` would silently never match it.
func (r *JobRepository) UpdateScopeIfUnchanged(ctx domain.Context, id int64, expected, next string) (bool, error) {
	res, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE jobs SET scope=? WHERE id=? AND state IN ('queued','running') AND scope IS ?`,
		nullStr(next), id, nullStr(expected))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// MarkRunningAsInterrupted is startup recovery: the jobs left in flight when
// the process exited become interrupted. In flight covers both running and
// queued — a queued job that never ran has lost its executor just the same
// (see CanTransition on queued → interrupted); leaving it queued would hold the
// mutual-exclusion slot forever.
func (r *JobRepository) MarkRunningAsInterrupted(ctx domain.Context) (int64, error) {
	res, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE jobs SET state=?, finished_at=?, detail='interrupted by restart'
		WHERE state IN (?,?)`, indexing.JobInterrupted, isoNowT(),
		indexing.JobRunning, indexing.JobQueued)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListInterrupted lists every interrupted job across owners, oldest first.
// Startup recovery re-queues them; the list is not owner-scoped because the
// recovery runs once for the whole process, before any request.
func (r *JobRepository) ListInterrupted(ctx domain.Context) ([]indexing.Job, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE state=? ORDER BY id`, indexing.JobInterrupted)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []indexing.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// CountActiveAcrossOwners counts the queued / running jobs of every owner.
// The restore guard is global — a restore replaces every owner's data — so
// unlike CountActive it takes no owner.
func (r *JobRepository) CountActiveAcrossOwners(ctx domain.Context) (int64, error) {
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running')`).Scan(&n)
	return n, err
}

func scanJob(row interface{ Scan(...any) error }) (*indexing.Job, error) {
	var j indexing.Job
	var scope, detail, jobErr, started, finished sql.NullString
	var progress sql.NullFloat64
	err := row.Scan(&j.ID, (*int64)(&j.OwnerID), &j.Type, &scope, &j.State, &progress, &detail, &jobErr,
		&j.CreatedAt, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	j.Scope = scope.String
	j.Detail = detail.String
	j.Error = jobErr.String
	j.StartedAt = started.String
	j.FinishedAt = finished.String
	if progress.Valid {
		p := progress.Float64
		j.Progress = &p
	}
	return &j, nil
}

func nullFloat(p *float64) sql.NullFloat64 {
	if p == nil {
		return sql.NullFloat64{Valid: false}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}

// CueRepository implements indexing.CueRepository. The cues table has two
// writers in this scope — the importer and the lemmatizer — each with its own
// method group; the cues_bu_lemma trigger rejects any update that changes the
// text without clearing the lemma data, so going through the wrong entry point
// is refused by the database.
// Every method goes through conn(ctx, r.db) for the same reason as JobRepository:
// the pool is capped at 1 connection and db inside a transaction would deadlock.
type CueRepository struct{ db *sql.DB }

// NewCueRepository expects a db opened by Open.
func NewCueRepository(db *sql.DB) *CueRepository { return &CueRepository{db: db} }

// cueCols lists the columns read for a cue; scanCue's order matches it. Queries
// that JOIN subtitle_sets must spell the columns out with the c. prefix instead
// (id / created_at exist on both sides).
const cueCols = `id, set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at`

// DeleteBySet removes every cue of a set (importer; the trigger maintains the
// FTS index symmetrically). Transaction-aware: it shares one transaction with
// InsertBatch and the set's imported marker, so a failed import leaves the old
// cues untouched.
func (r *CueRepository) DeleteBySet(ctx domain.Context, setID int64) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `DELETE FROM cues WHERE set_id=?`, setID)
	return err
}

// cueInsertChunk is the most cues one INSERT statement carries. Each cue binds
// 8 parameters and SQLite caps a statement at 32766 of them (SQLITE_MAX_VARIABLE_NUMBER
// of the bundled build; above that the statement fails with "too many SQL
// variables"), so the ceiling is 4095 cues. 4000 keeps a margin below it. A two-hour
// lecture or a sentence-wise AI transcript easily exceeds the ceiling, hence the
// chunking: callers hand in the whole batch and never see the limit.
const cueInsertChunk = 4000

// InsertBatch inserts cues in bulk (importer; the trigger maintains the FTS
// index). Transaction-aware for the same reason as DeleteBySet. ID / CreatedAt /
// UpdatedAt are filled by the repository; LemmaText / LemmaJSON are always
// written as NULL — the importer only carries text, lemmas are the lemmatize
// job's derivative.
//
// The batch is split into statements of at most cueInsertChunk cues (see there).
// All chunks run on the executor the ctx carries: inside a transaction they are
// one unit with it, outside they are separate autocommit statements — same as
// the unsplit insert always was. The FTS triggers fire per row, so chunking
// changes nothing for them.
//
// IDs come back through RETURNING: every row reports its own rowid, and the
// backfill relies on no assumption about how SQLite allocates them. Deriving
// first = LastInsertId - (n-1) would be wrong across chunks whenever the
// allocation is not contiguous (another writer, or a concurrent delete of the
// top rowid letting the next insert reuse it).
func (r *CueRepository) InsertBatch(ctx domain.Context, setID int64, cues []indexing.Cue) error {
	if len(cues) == 0 {
		return nil
	}
	now := isoNowT()
	for start := 0; start < len(cues); start += cueInsertChunk {
		end := min(start+cueInsertChunk, len(cues))
		if err := r.insertChunk(ctx, setID, cues[start:end], now); err != nil {
			return err
		}
	}
	return nil
}

// insertChunk inserts one statement's worth of cues and fills their ID / SetID /
// CreatedAt / UpdatedAt. The ids are read in row order: SQLite returns the
// RETURNING rows in the order the VALUES list produced them.
func (r *CueRepository) insertChunk(ctx domain.Context, setID int64, cues []indexing.Cue, now string) error {
	var sb strings.Builder
	sb.WriteString(`INSERT INTO cues(set_id, start_ms, end_ms, text, lemma_text, lemma_json, created_at, updated_at) VALUES `)
	args := make([]any, 0, len(cues)*8)
	for i, c := range cues {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("(?,?,?,?,?,?,?,?)")
		args = append(args, setID, c.StartMs, c.EndMs, c.Text, nil, nil, now, now)
	}
	sb.WriteString(` RETURNING id`)
	// QueryContext, not ExecContext: the result of Exec has no way to read the
	// returned rows.
	rows, err := conn(ctx, r.db).QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	i := 0
	for rows.Next() {
		if i >= len(cues) {
			break
		}
		if err := rows.Scan(&cues[i].ID); err != nil {
			return err
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != len(cues) {
		return fmt.Errorf("insert cues for set %d: %d of %d rows returned an id", setID, i, len(cues))
	}
	for i := range cues {
		cues[i].SetID = setID
		cues[i].CreatedAt = now
		cues[i].UpdatedAt = now
	}
	return nil
}

// Get returns a cue by ID; domain.ErrNotFound when absent.
func (r *CueRepository) Get(ctx domain.Context, id int64) (*indexing.Cue, error) {
	row := conn(ctx, r.db).QueryRowContext(ctx, `SELECT `+cueCols+` FROM cues WHERE id=?`, id)
	return scanCue(row)
}

// ListBySet lists every cue of a set ordered by (start_ms, id) — there is no
// ordinal, so this is the only cue order.
func (r *CueRepository) ListBySet(ctx domain.Context, setID int64) ([]indexing.Cue, error) {
	rows, err := conn(ctx, r.db).QueryContext(ctx,
		`SELECT `+cueCols+` FROM cues WHERE set_id=? ORDER BY start_ms, id`, setID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []indexing.Cue
	for rows.Next() {
		c, err := scanCue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// CountBySet counts the cues of a set.
func (r *CueRepository) CountBySet(ctx domain.Context, setID int64) (int64, error) {
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM cues WHERE set_id=?`, setID).Scan(&n)
	return n, err
}

// UpdateLemma writes one cue's lemma data (lemmatizer). It does not touch text,
// so cues_bu_lemma never fires; cues_au swaps the old index entry for the new.
func (r *CueRepository) UpdateLemma(ctx domain.Context, id int64, lemmaText, lemmaJSON string) error {
	_, err := conn(ctx, r.db).ExecContext(ctx, `UPDATE cues SET lemma_text=?, lemma_json=? WHERE id=?`,
		lemmaText, lemmaJSON, id)
	return err
}

// ClearAllLemma clears every lemma datum (rebuild-lemma; the trigger deletes the
// FTS entries symmetrically). The WHERE covers both columns: a row whose
// lemma_text is already NULL but lemma_json is not must be cleared too, and a
// row that already has both NULL is left alone so the trigger need not run for
// it (an update firing cues_au with no change still rewrites the index entry).
func (r *CueRepository) ClearAllLemma(ctx domain.Context) error {
	_, err := conn(ctx, r.db).ExecContext(ctx,
		`UPDATE cues SET lemma_text=NULL, lemma_json=NULL WHERE lemma_text IS NOT NULL OR lemma_json IS NOT NULL`)
	return err
}

// ListPendingLemma lists the cues still lacking a lemma (lemmatizer): the cues
// of sets whose language is lang, id ascending, paged by afterID. The language
// lives on the subtitle set, hence the JOIN.
func (r *CueRepository) ListPendingLemma(ctx domain.Context, lang string, afterID int64, limit int) ([]indexing.Cue, error) {
	// Each column needs the c. prefix: id / created_at exist on both sides of the JOIN.
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT c.id, c.set_id, c.start_ms, c.end_ms, c.text,
		c.lemma_text, c.lemma_json, c.created_at, c.updated_at FROM cues c
		JOIN subtitle_sets s ON s.id = c.set_id
		WHERE c.id > ? AND c.lemma_text IS NULL AND s.lang = ?
		ORDER BY c.id LIMIT ?`, afterID, lang, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []indexing.Cue
	for rows.Next() {
		c, err := scanCue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// CountRemainingLemma counts the cues of lang sets still lacking a lemma; same
// scope as ListPendingLemma.
func (r *CueRepository) CountRemainingLemma(ctx domain.Context, lang string) (int64, error) {
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM cues c
		JOIN subtitle_sets s ON s.id = c.set_id
		WHERE c.lemma_text IS NULL AND s.lang = ?`, lang).Scan(&n)
	return n, err
}

// ListPendingLemmaScoped is ListPendingLemma limited to cues whose video lies
// inside scope (used by lemmatize). The zero scope yields the same result as
// the unscoped query (the extra JOIN on videos changes no rows). The cursor is
// still the cue id: the scope does not change within one job, so paging by id
// neither skips nor repeats.
func (r *CueRepository) ListPendingLemmaScoped(ctx domain.Context, lang string, scope indexing.CueLemmaScope, afterID int64, limit int) ([]indexing.Cue, error) {
	where, args := lemmaScopeWhere(scope, "c.lemma_text IS NULL AND s.lang = ? AND c.id > ?", lang, afterID)
	args = append(args, limit)
	rows, err := conn(ctx, r.db).QueryContext(ctx, `SELECT c.id, c.set_id, c.start_ms, c.end_ms, c.text,
		c.lemma_text, c.lemma_json, c.created_at, c.updated_at FROM cues c
		JOIN subtitle_sets s ON s.id = c.set_id
		JOIN videos v ON v.id = s.video_id
		WHERE `+where+`
		ORDER BY c.id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []indexing.Cue
	for rows.Next() {
		c, err := scanCue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// CountRemainingLemmaScoped is CountRemainingLemma limited to scope; same scope
// as ListPendingLemmaScoped.
func (r *CueRepository) CountRemainingLemmaScoped(ctx domain.Context, lang string, scope indexing.CueLemmaScope) (int64, error) {
	where, args := lemmaScopeWhere(scope, "c.lemma_text IS NULL AND s.lang = ?", lang)
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM cues c
		JOIN subtitle_sets s ON s.id = c.set_id
		JOIN videos v ON v.id = s.video_id
		WHERE `+where, args...).Scan(&n)
	return n, err
}

// lemmaScopeWhere appends the CueLemmaScope conditions to base: owner,
// videoIds and directoryIds are ANDed when more than one is set. The returned
// args already include baseArgs, in placeholder order.
func lemmaScopeWhere(scope indexing.CueLemmaScope, base string, baseArgs ...any) (string, []any) {
	where := base
	args := baseArgs
	if scope.Owner != 0 {
		where += ` AND v.owner_id = ?`
		args = append(args, int64(scope.Owner))
	}
	if len(scope.VideoIDs) > 0 {
		where += ` AND v.id IN (` + strings.Repeat("?,", len(scope.VideoIDs)-1) + `?)`
		for _, id := range scope.VideoIDs {
			args = append(args, id)
		}
	}
	if len(scope.DirectoryIDs) > 0 {
		where += ` AND v.directory_id IN (` + strings.Repeat("?,", len(scope.DirectoryIDs)-1) + `?)`
		for _, id := range scope.DirectoryIDs {
			args = append(args, id)
		}
	}
	return where, args
}

// CountTotal counts every cue.
func (r *CueRepository) CountTotal(ctx domain.Context) (int64, error) {
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM cues`).Scan(&n)
	return n, err
}

// CountByDirectory counts the cues under a directory (directory listing
// statistics), via subtitle_sets → videos.
func (r *CueRepository) CountByDirectory(ctx domain.Context, owner domain.OwnerID, directoryID int64) (int64, error) {
	var n int64
	err := conn(ctx, r.db).QueryRowContext(ctx, `SELECT COUNT(*) FROM cues c
		JOIN subtitle_sets s ON s.id = c.set_id
		JOIN videos v ON v.id = s.video_id
		WHERE v.owner_id=? AND v.directory_id=?`, int64(owner), directoryID).Scan(&n)
	return n, err
}

// LemmaIndexProgress returns the lemma index progress: total is the number of
// cues whose set language is in langs (or "und"), done is how many of those have
// lemma_text filled. One aggregate query so the handshake stays cheap.
//
// langs is serialized with json.Marshal before being fed to json_each: a
// hand-built string would be one element ("en,zh" instead of "en" and "zh"),
// which historically zeroed the counts as soon as a second language registered.
func (r *CueRepository) LemmaIndexProgress(ctx domain.Context, langs []language.Tag) (total int64, done int64, err error) {
	arr, err := json.Marshal(langs)
	if err != nil {
		return 0, 0, err
	}
	row := conn(ctx, r.db).QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN c.lemma_text IS NOT NULL THEN 1 ELSE 0 END), 0)
		FROM cues c
		JOIN subtitle_sets s ON s.id = c.set_id
		WHERE s.lang IN (SELECT value FROM json_each(?)) OR s.lang = 'und'`, string(arr))
	err = row.Scan(&total, &done)
	return total, done, err
}

func scanCue(row interface{ Scan(...any) error }) (*indexing.Cue, error) {
	var c indexing.Cue
	var lemmaText, lemmaJSON sql.NullString
	err := row.Scan(&c.ID, &c.SetID, &c.StartMs, &c.EndMs, &c.Text, &lemmaText, &lemmaJSON, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.LemmaText = lemmaText.String
	c.LemmaJSON = lemmaJSON.String
	return &c, nil
}
