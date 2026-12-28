// SPDX-License-Identifier: AGPL-3.0-only

// Package search defines the domain concepts of the subtitle search pipeline:
// query parsing, the search specification, and highlighting. It holds no
// aggregate — everything here is a pure query.
package search

import (
	"strconv"
	"strings"

	"github.com/subrewind/subrewind/internal/domain"
)

// Mode is the retrieval strategy: exact matches the normalized text, lemma
// matches the lemmatized index (so "went" finds "go").
type Mode string

const (
	ModeExact Mode = "exact"
	ModeLemma Mode = "lemma"
)

// Segment is one piece of a parsed query: a run of words, or a wildcard.
type Segment struct {
	Words      []string // normalized words of the run
	IsWildcard bool
}

// Query is a parsed search query.
type Query struct {
	Raw         string
	Mode        Mode
	Segments    []Segment
	HasWildcard bool
}

// ParseQuery parses a raw query string. A run of at least three ASCII dots or
// a single ellipsis (…) is a wildcard; leading and trailing wildcards are
// dropped (an "anything before / after" segment constrains nothing). A blank
// query or one made only of wildcards is ErrInvalid.
func ParseQuery(raw string, mode Mode) (*Query, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, domain.ErrInvalid
	}
	tokens := splitWildcard(raw)
	q := &Query{Raw: raw, Mode: mode}
	start := 0
	end := len(tokens)
	if start < end && tokens[start].wildcard {
		start++
	}
	if end > start && tokens[end-1].wildcard {
		end--
	}
	tokens = tokens[start:end]
	if len(tokens) == 0 {
		return nil, domain.ErrInvalid
	}
	for _, t := range tokens {
		if t.wildcard {
			q.Segments = append(q.Segments, Segment{IsWildcard: true})
			q.HasWildcard = true
		} else {
			words := strings.Fields(t.text)
			if len(words) == 0 {
				continue
			}
			q.Segments = append(q.Segments, Segment{Words: words})
		}
	}
	// A wildcard with nothing on either side of it has nothing to anchor to, so
	// it is rejected like a blank query.
	if len(q.Segments) == 0 || (q.HasWildcard && len(q.Segments) == 1) {
		return nil, domain.ErrInvalid
	}
	return q, nil
}

type rawToken struct {
	text     string
	wildcard bool
}

// splitWildcard cuts the input into plain text runs and wildcard markers.
func splitWildcard(raw string) []rawToken {
	var out []rawToken
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, rawToken{text: strings.TrimSpace(cur.String())})
			cur.Reset()
		}
	}
	i := 0
	for i < len(raw) {
		c := raw[i]
		if c == '.' {
			j := i
			for j < len(raw) && raw[j] == '.' {
				j++
			}
			if j-i >= 3 {
				flush()
				out = append(out, rawToken{wildcard: true})
				i = j
				continue
			}
			cur.WriteByte(c)
			i++
			continue
		}
		if c == 0xE2 && i+2 < len(raw) && raw[i+1] == 0x80 && raw[i+2] == 0xA6 {
			// … (U+2026)
			flush()
			out = append(out, rawToken{wildcard: true})
			i += 3
			continue
		}
		cur.WriteByte(c)
		i++
	}
	flush()
	return out
}

// CoarseLimit is the cap on the candidate set: wildcard queries cross-join the
// segments' postings, so they get the tighter cap to keep that step bounded.
func (q *Query) CoarseLimit() int {
	if q.HasWildcard {
		return 2000
	}
	return 5000
}

// Phrase returns the phrase query string for non-wildcard use: all words joined
// by single spaces.
func (q *Query) Phrase() string {
	var words []string
	for _, s := range q.Segments {
		words = append(words, s.Words...)
	}
	return strings.Join(words, " ")
}

// Highlight is one matched range of a hit's text, in UTF-16 code units so it
// lines up with what JavaScript string indexing on the clients sees.
type Highlight struct {
	Start  int `json:"start"`
	Length int `json:"length"`
}

// Filter narrows a search. The scope has two dimensions: DirectoryIDs limits
// the local directory set, IncludeOnline decides whether online videos take
// part. A local video must sit in an enabled directory (the searcher's WHERE
// clause enforces that); an online video belongs to no directory, so the
// directory restriction does not apply to it — whether it shows up is decided
// by IncludeOnline alone.
type Filter struct {
	Owner domain.OwnerID
	Mode  Mode
	// DirectoryIDs: nil means "no directory restriction"; a non-nil empty slice
	// means "restrict to the empty set" (exclude every local video). Both have
	// len == 0, so emptiness must be decided by comparing against nil — a
	// len() == 0 check would silently turn the empty set into "unrestricted"
	// and search everything. That mistake is exactly why ScopeEmpty exists.
	DirectoryIDs []int64
	// IncludeOnline: nil means "default" (online videos included); a pointer to
	// false means "local videos only". It is a pointer on purpose: the zero
	// value of a bool is false, and the Filter literals all over the package
	// omit most fields, so a plain bool would silently switch every one of
	// them to "online excluded". Read it through OnlineIncluded, never
	// dereference it directly.
	IncludeOnline *bool
	Filename      string
	Limit         int
	CursorRank    int64
	CursorID      int64
	TargetLang    string
}

// OnlineIncluded reports whether the filter admits online videos; unspecified
// means included.
func OnlineIncluded(f Filter) bool { return f.IncludeOnline == nil || *f.IncludeOnline }

// ScopeEmpty reports whether the filter's scope can match nothing at all: the
// directory restriction is the empty set and online videos are excluded.
// Callers must treat it as an invalid request (requirement §5.5: an empty
// scope never silently searches everything).
func ScopeEmpty(f Filter) bool {
	return f.DirectoryIDs != nil && len(f.DirectoryIDs) == 0 && !OnlineIncluded(f)
}

// Searcher is the retrieval engine port; the implementation lives in
// infrastructure.
type Searcher interface {
	Search(ctx domain.Context, q *Query, f Filter) (Result, error)
	// CountCandidates returns the size of the candidate set: the use case uses
	// it to tell whether the set hit CoarseLimit (truncated).
	CountCandidates(ctx domain.Context, q *Query, f Filter) (int64, error)
}

// Result is one page of search hits.
type Result struct {
	Items          []Hit
	NextCursorRank int64
	NextCursorID   int64
	HasMore        bool
	Truncated      bool
}

// Hit is one matched cue. SetID is the subtitle set the cue belongs to; cues
// have no ordinal, so their order is (start_ms, id).
type Hit struct {
	CueID          int64
	RankFixed      int64
	VideoID        int64
	VideoFilename  string
	DirectoryAlias string
	DirectoryID    *int64
	SetID          int64
	StartMs        int
	EndMs          int
	Text           string
	Highlights     []Highlight
	Source         string
	OffsetMs       int
	IsDefault      bool
	Lang           string
	// Platform / PlatformVideoID / Part are the online identity of the video
	// (the ingredients of a playback page URL); all zero for a local video. The
	// use case layer decides from them whether a URL can be built.
	Platform        string
	PlatformVideoID string
	Part            int
	// ExternalURL is the playback page URL with the hit's time position,
	// filled by the use case layer; empty when none can be built.
	ExternalURL string
}

// cursorSep separates rank and id inside the packed cursor.
const cursorSep = ":"

// MaxCursorRankSentinel is the first-page cursor: small enough that any bm25
// rank sorts after it.
const MaxCursorRankSentinel = int64(-1) << 62

// EncodeCursorPack packs (rank, id) into the opaque cursor string; the
// interface layer wraps it in base64.
func EncodeCursorPack(rank, id int64) string {
	return strconv.FormatInt(rank, 10) + cursorSep + strconv.FormatInt(id, 10)
}

// DecodeCursorPack undoes EncodeCursorPack; ok is false for any malformed input.
func DecodeCursorPack(s string) (rank, id int64, ok bool) {
	i := strings.IndexByte(s, ':')
	if i < 0 {
		return 0, 0, false
	}
	rank, ok1 := atoi64(s[:i])
	id, ok2 := atoi64(s[i+1:])
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return rank, id, true
}

func atoi64(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
