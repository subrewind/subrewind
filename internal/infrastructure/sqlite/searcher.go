// SPDX-License-Identifier: AGPL-3.0-only

package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/search"
)

// Searcher implements search.Searcher. The coarse-filter CTE carries no cursor
// condition; the cursor is applied after de-duplication. A window function
// de-duplicates by (video_id, start_ms); rank_fixed is the fixed-point rank and
// the sort order is ascending on it.
type Searcher struct {
	db *sql.DB
}

var _ search.Searcher = (*Searcher)(nil)

// NewSearcher expects a db opened by Open.
func NewSearcher(db *sql.DB) *Searcher { return &Searcher{db: db} }

// searchSQL is the paged query. The only %s is the FTS table name (it cannot be
// a parameter); every other input is a named parameter. The candidates CTE is
// capped by :coarse so a wildcard query's cross join stays bounded; CountCandidates
// reproduces exactly that CTE to tell whether the cap was hit.
//
// The candidates CTE is the only place online_videos is joined: it supplies the
// ingredients of a playback page URL (platform / platform_video_id / part) and
// takes no part in the scope. online_videos.video_id is the primary key, so one
// videos row pairs with at most one row and the LEFT JOIN changes neither the
// candidate set's row count nor the pagination; CountCandidates therefore does
// not need the join.
//
// De-duplication keeps one hit per (video_id, start_ms): several sets of the same
// video may carry the same line (same sentence in two languages, or two tracks of
// one language). The representative is chosen by target language first, then the
// default set, then the lowest set id — a stable, deterministic pick.
const searchSQL = `
WITH candidates AS (
  SELECT c.id, c.set_id, c.start_ms, c.end_ms, c.text,
         v.id AS video_id, v.filename, v.source, v.directory_id,
         s.is_default, s.lang, s.offset_ms,
         d.alias AS dir_alias,
         ov.platform, ov.platform_video_id, ov.part,
         CAST(ROUND(bm25(%s) * 1e6) AS INTEGER) AS rank_fixed
  FROM %s
  JOIN cues c              ON c.id = %s.rowid
  JOIN subtitle_sets s     ON s.id = c.set_id
  JOIN videos v            ON v.id = s.video_id
  LEFT JOIN media_directories d ON d.id = v.directory_id
  LEFT JOIN online_videos ov ON ov.video_id = v.id
  WHERE ` + candidateScopeSQL + `
  ORDER BY rank_fixed ASC, c.id ASC
  LIMIT :coarse
),
deduped AS (
  SELECT *, ROW_NUMBER() OVER (
    PARTITION BY video_id, start_ms
    ORDER BY (lang = :target) DESC, is_default DESC, set_id ASC, id ASC
  ) AS rn
  FROM candidates
)
SELECT id, set_id, start_ms, end_ms, text, video_id, filename, source,
       directory_id, is_default, lang, offset_ms, dir_alias, rank_fixed,
       platform, platform_video_id, part
FROM deduped
WHERE rn = 1
  AND (rank_fixed, id) > (:cursor_rank, :cursor_id)
ORDER BY rank_fixed ASC, id ASC
LIMIT :limit
`

// candidateScopeSQL is the candidate-set scope (after MATCH, before ORDER BY),
// shared verbatim by Search and CountCandidates. Writing it twice invites
// changing one copy and forgetting the other, which makes the truncated verdict
// disagree with the hits Search actually sees.
//
// The table name cannot be a parameter, so the single %s is the FTS table;
// everything else is a named parameter so both callers pass sql.Named and never
// positional values (dirs and filename each appear twice in the conditions).
//
// The scope dimensions and how they divide the work:
//   - admission: an online video is always searchable; a local video must sit in
//     a directory with enabled = 1 and index_scope = 1. Videos of disabled
//     directories are excluded here, independently of any directory restriction.
//   - include_online = 0 additionally excludes online videos. It comes after
//     the admission condition; the two are ANDed, which is what keeps them
//     consistent.
//   - directory restriction constrains local videos only. :dirs is either SQL
//     NULL (no restriction) or a real JSON array consumed by json_each. An online
//     video belongs to no directory (directory_id IS NULL); running it through
//     the IN (...) would be false under every restriction — and the web client's
//     "all selected" default sends every directory id together with
//     includeOnline=true, so online videos would never show up. The condition is
//     therefore "online OR unrestricted OR inside the set".
//   - an explicit empty set (non-nil) is the array `[]`, which json_each expands
//     to nothing: every local video is excluded, online videos stay (unless
//     include_online = 0). That is the "empty scope matches nothing" contract
//     of search.ScopeEmpty, completed by the include_online condition.
const candidateScopeSQL = `%s MATCH :match
    AND s.owner_id = :owner
    AND s.excluded = 0
    AND s.import_state = 'imported'
    AND (v.source = 'online' OR (d.enabled = 1 AND d.index_scope = 1))
    AND (:include_online = 1 OR v.source <> 'online')
    AND (v.source = 'online' OR :dirs IS NULL OR v.directory_id IN (SELECT value FROM json_each(:dirs)))
    AND (:filename IS NULL OR instr(lower(v.filename), lower(:filename)) > 0)`

// includeOnlineArg turns "online videos included?" into the 0/1 the SQL needs;
// unspecified means included.
func includeOnlineArg(f search.Filter) int {
	if search.OnlineIncluded(f) {
		return 1
	}
	return 0
}

// scopeNamedArgs are the named parameters of candidateScopeSQL other than MATCH;
// Search and CountCandidates share them.
func scopeNamedArgs(f search.Filter, dirs, filename any) []any {
	return []any{
		sql.Named("owner", int64(f.Owner)),
		sql.Named("include_online", includeOnlineArg(f)),
		sql.Named("dirs", dirs),
		sql.Named("filename", filename),
	}
}

// matchExprOf gives the FTS table and MATCH expression for a query shape. Search
// and CountCandidates share it so the two candidate sets cannot drift.
func matchExprOf(q *search.Query) (table, match string) {
	if q.HasWildcard {
		// A wildcard query degrades to a NEAR coarse filter (window size below);
		// every word becomes a phrase so it is not read as FTS syntax.
		table = "cue_fts"
		words := collectWords(q)
		terms := make([]string, len(words))
		for i, w := range words {
			terms[i] = `"` + escapePhrase(w) + `"`
		}
		// 16 tokens of slack per wildcard plus the words between them: enough for
		// a short clause, tight enough to keep the cross join small.
		near := 16*countWildcards(q) + len(words) - 1
		if near < 1 {
			near = 1
		}
		match = fmt.Sprintf("NEAR(%s, %d)", strings.Join(terms, " "), near)
		return table, match
	}
	if q.Mode == search.ModeLemma {
		return "cue_lemma_fts", `"` + escapePhrase(q.Phrase()) + `"`
	}
	return "cue_fts", `"` + escapePhrase(q.Phrase()) + `"`
}

// filterArgs gives the directory / filename parameters both queries share.
// dirs must be a real JSON array: the SQL side expands it with json_each, and a
// comma-joined string would be rejected as malformed JSON. A non-nil empty slice
// yields `[]` (restrict to the empty set), which is a different parameter from
// nil (no restriction → SQL NULL).
func filterArgs(f search.Filter) (dirs any, filename any, err error) {
	if f.DirectoryIDs != nil {
		arr, err := json.Marshal(f.DirectoryIDs)
		if err != nil {
			return nil, nil, err
		}
		dirs = string(arr)
	}
	if f.Filename != "" {
		filename = f.Filename
	}
	return dirs, filename, nil
}

// Search runs one page of the query. It fetches Limit+1 rows: the extra row only
// decides HasMore, and the cursor is taken from the last row actually returned
// (not from the probe row), so the next page resumes exactly after what the
// client saw. Truncated is left for the application layer, which consults
// CountCandidates.
func (s *Searcher) Search(ctx domain.Context, q *search.Query, f search.Filter) (search.Result, error) {
	table, match := matchExprOf(q)
	dirs, filename, err := filterArgs(f)
	if err != nil {
		return search.Result{}, err
	}
	sqlText := fmt.Sprintf(searchSQL, table, table, table, table)

	limit := f.Limit + 1
	args := append([]any{sql.Named("match", match)}, scopeNamedArgs(f, dirs, filename)...)
	args = append(args,
		sql.Named("target", f.TargetLang),
		sql.Named("coarse", q.CoarseLimit()),
		sql.Named("cursor_rank", f.CursorRank),
		sql.Named("cursor_id", f.CursorID),
		sql.Named("limit", limit),
	)
	rows, err := conn(ctx, s.db).QueryContext(ctx, sqlText, args...)
	if err != nil {
		return search.Result{}, err
	}
	defer func() { _ = rows.Close() }()

	res := search.Result{Items: []search.Hit{}}
	for rows.Next() {
		var h search.Hit
		var dirID sql.NullInt64
		var dirAlias sql.NullString
		var lang sql.NullString
		// The online identity columns come from the LEFT JOIN and are NULL for
		// every local video; a NULL part falls back to 0, which is what tells
		// "no part" apart from part 1.
		var ovPlatform, ovVideoID sql.NullString
		var ovPart sql.NullInt64
		if err := rows.Scan(&h.CueID, &h.SetID, &h.StartMs, &h.EndMs, &h.Text,
			&h.VideoID, &h.VideoFilename, &h.Source, &dirID, &h.IsDefault, &lang, &h.OffsetMs,
			&dirAlias, &h.RankFixed, &ovPlatform, &ovVideoID, &ovPart); err != nil {
			return search.Result{}, err
		}
		// directory_id is NULL only for a video outside any directory (online
		// videos, and local videos of a directory that no longer exists); the
		// column is nullable.
		if dirID.Valid {
			d := dirID.Int64
			h.DirectoryID = &d
		}
		h.DirectoryAlias = dirAlias.String
		h.Lang = lang.String
		h.Platform = ovPlatform.String
		h.PlatformVideoID = ovVideoID.String
		h.Part = int(ovPart.Int64)
		res.Items = append(res.Items, h)
	}
	if err := rows.Err(); err != nil {
		return search.Result{}, err
	}
	res.HasMore = len(res.Items) > f.Limit
	if res.HasMore {
		res.Items = res.Items[:f.Limit]
		res.NextCursorRank = lastRankFixedOfPage(res)
		res.NextCursorID = lastCueIDOfPage(res)
	}
	res.Truncated = false // filled by the application layer from CountCandidates
	return res, nil
}

func lastRankFixedOfPage(res search.Result) int64 { return res.Items[len(res.Items)-1].RankFixed }

func lastCueIDOfPage(res search.Result) int64 { return res.Items[len(res.Items)-1].CueID }

// CountCandidates counts the candidate set (the truncated verdict). It runs
// exactly the candidate CTE of searchSQL — same WHERE (candidateScopeSQL), same
// LIMIT :coarse — otherwise the count describes a different set than Search
// pages through. The media_directories join stays: the scope conditions reference
// d.enabled / d.index_scope, so dropping it would count a different set. bm25 is
// not computed here — only membership in the set matters, not its order. The
// online_videos join is left out on purpose: the scope never references it and
// the join in searchSQL does not change the row count (primary key, one to one),
// so both queries still count the same set.
func (s *Searcher) CountCandidates(ctx domain.Context, q *search.Query, f search.Filter) (int64, error) {
	table, match := matchExprOf(q)
	dirs, filename, err := filterArgs(f)
	if err != nil {
		return 0, err
	}
	var n int64
	args := append([]any{sql.Named("match", match)}, scopeNamedArgs(f, dirs, filename)...)
	args = append(args, sql.Named("coarse", q.CoarseLimit()))
	err = conn(ctx, s.db).QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COUNT(*) FROM (
		  SELECT c.id
		  FROM %s
		  JOIN cues c            ON c.id = %s.rowid
		  JOIN subtitle_sets s   ON s.id = c.set_id
		  JOIN videos v          ON v.id = s.video_id
		  LEFT JOIN media_directories d ON d.id = v.directory_id
		  WHERE `+candidateScopeSQL+`
		  LIMIT :coarse
		)`, table, table, table), args...).Scan(&n)
	return n, err
}

// escapePhrase doubles the double quotes inside an FTS5 phrase.
func escapePhrase(s string) string {
	return strings.ReplaceAll(s, `"`, `""`)
}

func collectWords(q *search.Query) []string {
	var words []string
	for _, s := range q.Segments {
		if !s.IsWildcard {
			words = append(words, s.Words...)
		}
	}
	return words
}

func countWildcards(q *search.Query) int {
	n := 0
	for _, s := range q.Segments {
		if s.IsWildcard {
			n++
		}
	}
	return n
}
