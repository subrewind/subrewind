// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"sort"
	"strings"
	"time"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/indexing"
	"github.com/subrewind/subrewind/internal/domain/language"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/online"
	"github.com/subrewind/subrewind/internal/domain/search"
	"github.com/subrewind/subrewind/internal/domain/settings"
)

// isoNow is the settings write timestamp as a string (RFC3339Nano, taken from
// the injected clock): it is exactly what user_settings.updated_at stores.
func isoNow(clock domain.Clock) string { return clock.Now().Format(time.RFC3339Nano) }

// SettingsService reads and writes cross-device settings.
type SettingsService struct {
	repo  settingsRepo
	clock domain.Clock
	tx    domain.TxManager
	// onChange runs after a successful write. It is injected at wiring time
	// (SetOnChange) rather than in the constructor so the scheduler can depend
	// on the settings repository and this service without a construction cycle.
	onChange func()
}

type settingsRepo interface {
	LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error)
	Put(ctx domain.Context, owner domain.OwnerID, key settings.Key, value string, now string) error
}

// NewSettingsService builds the service; tx is the transaction port and must be
// non-nil — PATCH of several keys relies on it for all-or-nothing writes.
func NewSettingsService(repo settingsRepo, clock domain.Clock, tx domain.TxManager) *SettingsService {
	return &SettingsService{repo: repo, clock: clock, tx: tx}
}

// SetOnChange injects the post-write hook: the rescan scheduler recomputes its
// trigger plan from it, so a changed scan.rescanInterval takes effect from the
// moment it was saved rather than at the next wake-up. The hook is back because
// the scheduler (RescanScheduler.Wake) now consumes it; the earlier migration
// dropped it as dead code before the scheduler existed in this code base.
// Nil is accepted and means "no hook". Call during wiring.
func (s *SettingsService) SetOnChange(fn func()) { s.onChange = fn }

// LoadMap reads all settings, defaults included.
func (s *SettingsService) LoadMap(ctx domain.Context, owner domain.OwnerID) (map[string]string, error) {
	return s.repo.LoadMap(ctx, owner)
}

// Patch validates and writes settings, returning the full map. Unregistered
// keys are rejected with ErrInvalid (HTTP 422).
//
// All keys are written inside one transaction, so a mid-way failure leaves no
// partial write. The hook and the read-back both run after commit: the hook
// must only fire once the write is durable (the scheduler reads the database),
// and the read-back is the post-commit snapshot.
func (s *SettingsService) Patch(ctx domain.Context, owner domain.OwnerID, m map[string]string) (map[string]string, error) {
	for k, v := range m {
		key := settings.Key(k)
		if !settings.Writable(key) {
			return nil, domain.ErrInvalid
		}
		if !settings.Validate(key, v) {
			return nil, domain.ErrInvalid
		}
	}
	now := isoNow(s.clock)
	err := s.tx.WithTx(ctx, func(tctx domain.Context) error {
		for k, v := range m {
			if err := s.repo.Put(tctx, owner, settings.Key(k), v, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.onChange != nil {
		s.onChange()
	}
	return s.repo.LoadMap(ctx, owner)
}

// Put writes one key without the PATCH whitelist: the lemma rebuild job stores
// the processor identity under the read-only lemmaProcessor key this way.
func (s *SettingsService) Put(ctx domain.Context, owner domain.OwnerID, key settings.Key, value string, now string) error {
	return s.repo.Put(ctx, owner, key, value, now)
}

// SystemService serves the handshake info.
type SystemService struct {
	users    userCountRepo
	settings settingsRepo
	cues     lemmaProgressRepo
}

// lemmaProgressRepo reports the lemma index progress; the cue repository
// implements it.
type lemmaProgressRepo interface {
	LemmaIndexProgress(ctx domain.Context, langs []language.Tag) (total int64, done int64, err error)
}

type userCountRepo interface {
	Count(ctx domain.Context) (int64, error)
}

// NewSystemService builds the handshake use case. cues may be nil: the lemma
// index progress is then left at the zero values with LemmaIndexKnown false.
func NewSystemService(users userCountRepo, settings settingsRepo, cues lemmaProgressRepo) *SystemService {
	return &SystemService{users: users, settings: settings, cues: cues}
}

// SystemInfo is the domain shape of the handshake response.
type SystemInfo struct {
	ContractVersion  string
	ServerVersion    string
	UserBootstrapped bool
	// Languages lists the registered language processors (the registry's tags),
	// sorted.
	Languages []string
	// LemmaProcessor is the identity stored under the lemmaProcessor setting:
	// the processor the lemma index was built with. Empty = never built. It is
	// per-user (the setting lives in user_settings), so only InfoFor fills it.
	LemmaProcessor string
	// LemmaProcessorMismatch is true when the live processor of the target
	// language differs from LemmaProcessor: the lemma index no longer matches
	// the processor, so lemma search is degraded to exact. Per-user as well.
	LemmaProcessorMismatch bool
	// LemmaIndexTotal / LemmaIndexDone count the cues needing lemmatization
	// under the registered languages and how many are done; the web client shows
	// a percentage from them while the index is being built.
	LemmaIndexTotal int64
	LemmaIndexDone  int64
	// LemmaIndexKnown is false when no progress information is available (no
	// registered language or no cue repository); with no cues at all it is true
	// and the counts are 0/0.
	LemmaIndexKnown bool
}

// ServerVersion is the server version: a hardcoded package constant, not
// injected via ldflags; bump it here by hand when releasing.
const ServerVersion = "0.1.0"

// ContractVersion is the API contract version: a hardcoded package constant,
// matching api/openapi.yaml's info.version.
const ContractVersion = "1.5.0"

// Info assembles the owner-independent handshake info. Languages lists every
// registered language processor (the registry decides, not a hardcoded list).
// A fresh slice is returned every call, so callers mutating it cannot pollute
// later responses.
//
// The lemma index progress is a global figure (cues of every owner under the
// registered languages) and is queried by primary tag (cue.lang stores the
// primary tag, see language.TrimTag), only when at least one language is
// registered; a query error leaves the progress unknown rather than failing the
// handshake.
//
// The endpoint is on the public surface and a bad token still gets through as
// owner 0 (the login page must open), so nothing here may depend on an owner.
// The per-user lemma processor fields are filled by InfoFor.
func (s *SystemService) Info(ctx domain.Context) (*SystemInfo, error) {
	n, err := s.users.Count(ctx)
	if err != nil {
		return nil, err
	}
	langs := language.Active().Tags()
	info := &SystemInfo{
		ContractVersion:  ContractVersion,
		ServerVersion:    ServerVersion,
		UserBootstrapped: n > 0,
	}
	for _, t := range langs {
		info.Languages = append(info.Languages, string(t))
	}
	sort.Strings(info.Languages)
	mainTags := make([]language.Tag, 0, len(langs))
	for _, t := range langs {
		mainTags = append(mainTags, language.TrimTag(t))
	}
	if len(mainTags) > 0 && s.cues != nil {
		total, done, err := s.cues.LemmaIndexProgress(ctx, mainTags)
		if err == nil {
			info.LemmaIndexTotal, info.LemmaIndexDone, info.LemmaIndexKnown = total, done, true
		}
	}
	return info, nil
}

// InfoFor is Info plus the per-user lemma processor fields: LemmaProcessor (the
// stored identity) and LemmaProcessorMismatch (the live processor of the
// target language differs from it). Both come from the user's settings, which
// is why they are not part of the owner-independent Info. A settings read error
// leaves them at their zero values rather than failing the handshake.
func (s *SystemService) InfoFor(ctx domain.Context, owner domain.OwnerID) (*SystemInfo, error) {
	info, err := s.Info(ctx)
	if err != nil {
		return nil, err
	}
	m, err := s.settings.LoadMap(ctx, owner)
	if err != nil {
		return info, nil
	}
	info.LemmaProcessor = m[string(settingsKeyLemma)]
	target := m[string(settings.KeyTargetLanguage)]
	if proc, ok := language.Active().Get(language.Tag(target)); ok && target != "" {
		info.LemmaProcessorMismatch = info.LemmaProcessor != "" && info.LemmaProcessor != proc.Identity()
	}
	return info, nil
}

// CueService reads the cues of a subtitle set.
type CueService struct {
	cues cueReadRepo
	sets setReadRepo
}

type cueReadRepo interface {
	ListBySet(ctx domain.Context, setID int64) ([]indexing.Cue, error)
	CountBySet(ctx domain.Context, setID int64) (int64, error)
}

// setReadRepo is the read-only subtitle set lookup: the use cases check
// ownership and import state through it before touching cues.
type setReadRepo interface {
	Get(ctx domain.Context, owner domain.OwnerID, id int64) (*library.SubtitleSet, error)
}

// NewCueService builds the cue read use case; sets is only used to check the
// set's ownership and import state before listing its cues.
func NewCueService(cues cueReadRepo, sets setReadRepo) *CueService {
	return &CueService{cues: cues, sets: sets}
}

// ListBySet lists every cue of a set; a set that is not imported yet returns
// ErrConflict (the cues are being replaced).
func (s *CueService) ListBySet(ctx domain.Context, owner domain.OwnerID, setID int64) ([]indexing.Cue, error) {
	set, err := s.sets.Get(ctx, owner, setID)
	if err != nil {
		return nil, err
	}
	if set.ImportState != library.ImportImported {
		return nil, domain.ErrConflict
	}
	return s.cues.ListBySet(ctx, setID)
}

// SearchService runs a search: it decides whether lemma matching has to degrade
// to exact, normalizes the query, runs the engine, then does the wildcard
// filtering and the highlighting on the hits, and builds the playback page URL
// of online hits.
type SearchService struct {
	searcher search.Searcher
	settings settingsRepo
	// adapters may be nil: no online hit then gets a URL (ExternalURL stays
	// empty). Production wiring must supply it.
	adapters PlatformRegistry
}

// NewSearchService builds the search use case; settings supplies targetLanguage
// and lemmaProcessor for the degradation decision. adapters builds the playback
// page URL of online hits and may be nil.
func NewSearchService(searcher search.Searcher, settings settingsRepo, adapters PlatformRegistry) *SearchService {
	return &SearchService{searcher: searcher, settings: settings, adapters: adapters}
}

// SearchInput is one search request. An empty Mode means lemma; when the live
// processor differs from the one the index was built with the search degrades
// to exact and says so via LemmaDegraded.
//
// Scope follows search.Filter's convention: DirectoryIDs nil = no directory
// restriction, a non-nil empty slice = restricted to the empty set;
// IncludeOnline nil = default (online videos included). The interface layer
// translates "parameter absent / explicitly empty" into these shapes; the use
// case only knows the shapes, not URL parameters.
type SearchInput struct {
	Query         string
	Mode          string
	DirectoryIDs  []int64
	IncludeOnline *bool
	Filename      string
	Limit         int
	Cursor        string
}

// SearchOutput is one page of search results (DTO shape).
type SearchOutput struct {
	Items         []search.Hit
	NextCursor    string
	Truncated     bool
	LemmaDegraded bool
}

// queryTokens flattens a non-wildcard query's words into one token slice for a
// single processor.Lemmatize call, together with the (segment, word) position
// each token came from so the lemmas can be written back in place.
func queryTokens(q *search.Query) (segIdx, wordIdx []int, tokens []language.Token) {
	for i, seg := range q.Segments {
		for j, w := range seg.Words {
			segIdx = append(segIdx, i)
			wordIdx = append(wordIdx, j)
			tokens = append(tokens, language.Token{Text: w})
		}
	}
	return segIdx, wordIdx, tokens
}

// Search runs one search and returns the page's hits plus the next-page cursor
// (empty NextCursor when there is no next page).
func (s *SearchService) Search(ctx domain.Context, owner domain.OwnerID, in SearchInput) (*SearchOutput, error) {
	sett, err := s.settings.LoadMap(ctx, owner)
	if err != nil {
		return nil, err
	}
	targetLang := sett[string(settings.KeyTargetLanguage)]
	processorID := sett[string(settingsKeyLemma)]

	mode := search.Mode(in.Mode)
	if mode == "" {
		mode = search.ModeLemma
	}

	// Lemma degradation: no processor for the target language, no index identity
	// stored, or a processor other than the one that built the index — in all
	// three cases lemma matching would silently miss hits, so exact semantics
	// are used and the response says so.
	lemmaDegraded := false
	proc, procOK := language.Active().Get(language.Tag(targetLang))
	if mode == search.ModeLemma {
		if !procOK || processorID == "" || proc.Identity() != processorID {
			lemmaDegraded = true
			mode = search.ModeExact
		}
	}

	q, err := search.ParseQuery(in.Query, mode)
	if err != nil {
		return nil, err
	}

	// Query-side normalization. The three branches deliberately differ: a
	// non-wildcard lemma query is lemmatized to the preferred lemma (the index
	// side stored lemmas), a non-wildcard exact query is only lowercased by
	// foldQuery, and a wildcard query is normalized (case + accent fold) even in
	// exact mode because the coarse filter runs on the normalized column.
	//
	// The lemma branch asks the processor for every query word in ONE batch:
	// a Lemmatize call is a language-service round trip, and one call per word
	// made the search latency grow with the query length.
	if !q.HasWildcard {
		if mode == search.ModeLemma {
			segIdx, wordIdx, tokens := queryTokens(q)
			lemmas := proc.Lemmatize(tokens)
			// Lemmatize answers one entry per input token (as-is on the degraded
			// path); index by TokenIndex so order never matters.
			preferred := make([]string, len(tokens))
			for _, l := range lemmas {
				if l.TokenIndex >= 0 && l.TokenIndex < len(tokens) && len(l.Lemmas) > 0 {
					preferred[l.TokenIndex] = l.Lemmas[0]
				}
			}
			for k, w := range tokens {
				p := preferred[k]
				if p == "" {
					p = w.Text
				}
				q.Segments[segIdx[k]].Words[wordIdx[k]] = proc.Normalize(p)
			}
		} else {
			for i, seg := range q.Segments {
				for j, w := range seg.Words {
					seg.Words[j] = foldQuery(w)
				}
				q.Segments[i] = seg
			}
		}
	} else if procOK {
		for i, seg := range q.Segments {
			for j, w := range seg.Words {
				seg.Words[j] = proc.Normalize(w)
			}
			q.Segments[i] = seg
		}
	}

	cursorRank, cursorID := search.MaxCursorRankSentinel, int64(0)
	if in.Cursor != "" {
		r, id, ok := decodeCursor(in.Cursor)
		if !ok {
			return nil, domain.ErrInvalid
		}
		cursorRank, cursorID = r, id
	}

	f := search.Filter{
		Owner:         owner,
		Mode:          mode,
		DirectoryIDs:  in.DirectoryIDs,
		IncludeOnline: in.IncludeOnline,
		Filename:      in.Filename,
		Limit:         in.Limit,
		CursorRank:    cursorRank,
		CursorID:      cursorID,
		TargetLang:    targetLang,
	}
	// An empty scope is an invalid request, not "search everything": the scope
	// is the user's explicit selection (requirement §5.5), and treating it as
	// unrestricted would make the checkbox state disagree with what ran. It is
	// rejected before the searcher is touched.
	if search.ScopeEmpty(f) {
		return nil, domain.ErrInvalid
	}

	res, err := s.searcher.Search(ctx, q, f)
	if err != nil {
		return nil, err
	}

	// Truncated means the candidate set hit the coarse cap.
	truncated := false
	if n, err := s.searcher.CountCandidates(ctx, q, f); err == nil {
		truncated = n >= int64(q.CoarseLimit())
	}

	// Wildcard queries must be refined (the coarse filter only constrains each
	// segment); every query gets its highlights.
	highlightAndFilter(q, &res, mode, targetLang)

	fillExternalURLs(s.adapters, res.Items)

	out := &SearchOutput{
		Items:         res.Items,
		Truncated:     truncated,
		LemmaDegraded: lemmaDegraded,
	}
	if res.HasMore {
		out.NextCursor = encodeCursor(res.NextCursorRank, res.NextCursorID)
	}
	return out, nil
}

// foldQuery is the exact-mode query fold: lowercase only. It intentionally does
// NOT strip accents, unlike the processor's Normalize: the exact FTS index is
// unicode61-folded on the indexing side, and a query that additionally dropped
// accents would turn "café" into "cafe" and match cue text that never contained
// the unaccented form. The two sides are kept as they are on purpose; do not
// "unify" them without re-indexing.
func foldQuery(w string) string {
	return strings.ToLower(w)
}

// fillExternalURLs builds the playback page URL (with start and end time) of
// the online hits (requirement §5.6).
//
// Time basis: a cue's start/end are in the subtitle set's coordinates and only
// become playback times after the set offset is added; the adapter receives
// playback times and does not care about offsets. When no URL can be built (no
// adapter registry, platform not registered, identity columns missing) the URL
// is left empty — no error and no half-built address: the web client already
// has a "no URL" branch, and the hit itself must still be returned. Local
// videos are not touched.
func fillExternalURLs(adapters PlatformRegistry, items []search.Hit) {
	if adapters == nil {
		return
	}
	for i := range items {
		h := &items[i]
		if h.Source != string(library.SourceOnline) || h.Platform == "" || h.PlatformVideoID == "" {
			continue
		}
		adapter, ok := adapters.Get(h.Platform)
		if !ok {
			continue
		}
		h.ExternalURL = adapter.PlaybackURL(online.Ref{PlatformVideoID: h.PlatformVideoID, Part: h.Part},
			h.StartMs+h.OffsetMs, h.EndMs+h.OffsetMs)
	}
}

// decodeCursor / encodeCursor wrap the packed (rank, id) in base64. The cursor
// is opaque to clients, which only echo it back.
func decodeCursor(s string) (int64, int64, bool) {
	raw, err := b64Decode(s)
	if err != nil {
		return 0, 0, false
	}
	return search.DecodeCursorPack(string(raw))
}

func encodeCursor(rank, id int64) string {
	return b64Encode([]byte(search.EncodeCursorPack(rank, id)))
}

// StreamService serves the original media file.
type StreamService struct {
	videos videoReadRepo
}

// NewStreamService builds the original-file use case.
func NewStreamService(videos videoReadRepo) *StreamService {
	return &StreamService{videos: videos}
}

// StreamSource is the source of one media stream: the path to open and the
// file name used to infer the Content-Type.
type StreamSource struct {
	Path string
	// Name is the file name for the Content-Type guess (need not be the on-disk
	// name).
	Name string
	// ModTime feeds Last-Modified from the stored mtime.
	ModTime time.Time
}

// Open opens the original file (online videos are ErrNotFound). It neither
// decides playability nor converts anything: a client that decodes the file
// streams it as the original tier, everything else goes through the window
// sessions of PlaybackService.
func (s *StreamService) Open(ctx domain.Context, owner domain.OwnerID, videoID int64) (*library.Video, StreamSource, error) {
	v, err := s.videos.Get(ctx, owner, videoID)
	if err != nil {
		return nil, StreamSource{}, err
	}
	if v.Source != library.SourceLocal || v.Path == "" {
		return nil, StreamSource{}, domain.ErrNotFound
	}
	return v, StreamSource{Path: string(v.Path), Name: v.Filename, ModTime: libraryMtime(v)}, nil
}

// libraryMtime returns the stored mtime, or the zero time when none is recorded
// (ServeContent then sends no Last-Modified).
func libraryMtime(v *library.Video) time.Time {
	if v.MtimeMs == nil {
		return time.Time{}
	}
	return time.UnixMilli(*v.MtimeMs)
}

// VTTService renders WebVTT.
type VTTService struct {
	cues   cueReadRepo
	sets   setReadRepo
	videos videoReadRepo
}

// NewVTTService builds the VTT use case; videos only checks that the video exists
// and belongs to the owner (the set is fetched by setID separately).
func NewVTTService(cues cueReadRepo, sets setReadRepo, videos videoReadRepo) *VTTService {
	return &VTTService{cues: cues, sets: sets, videos: videos}
}

// Build renders the WebVTT text of a subtitle set; cue times are shifted by the
// set's offset_ms and clamped at zero.
func (s *VTTService) Build(ctx domain.Context, owner domain.OwnerID, videoID, setID int64) (string, error) {
	if _, err := s.videos.Get(ctx, owner, videoID); err != nil {
		return "", err
	}
	set, err := s.sets.Get(ctx, owner, setID)
	if err != nil {
		return "", err
	}
	if set.VideoID != videoID {
		return "", domain.ErrNotFound
	}
	// A set that is not imported is having its cues replaced; serving a
	// half-written set would give the player a track that does not match.
	if set.ImportState != library.ImportImported {
		return "", domain.ErrConflict
	}
	cues, err := s.cues.ListBySet(ctx, setID)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString("WEBVTT\n\n")
	for _, c := range cues {
		start := c.StartMs + set.OffsetMs
		end := c.EndMs + set.OffsetMs
		if start < 0 {
			start = 0
		}
		if end < 0 {
			end = 0
		}
		sb.WriteString(formatVTTTime(start))
		sb.WriteString(" --> ")
		sb.WriteString(formatVTTTime(end))
		sb.WriteString("\n")
		for _, line := range strings.Split(c.Text, "\n") {
			sb.WriteString(escapeVTTText(line))
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

// escapeVTTText turns & < > into HTML entities: cue text is parsed as HTML, so
// unescaped markup would be injected.
func escapeVTTText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func formatVTTTime(ms int) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3600000
	ms -= h * 3600000
	m := ms / 60000
	ms -= m * 60000
	s := ms / 1000
	ms -= s * 1000
	return itoa2(h) + ":" + itoa2(m) + ":" + itoa2(s) + "." + itoa3(ms)
}

func itoa2(v int) string {
	if v < 10 {
		return "0" + string(rune('0'+v))
	}
	return string(rune('0'+v/10)) + string(rune('0'+v%10))
}

func itoa3(v int) string {
	b := []byte{'0', '0', '0'}
	i := 2
	for v > 0 && i >= 0 {
		b[i] = byte('0' + v%10)
		v /= 10
		i--
	}
	return string(b)
}
