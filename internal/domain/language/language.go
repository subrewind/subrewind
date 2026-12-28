// SPDX-License-Identifier: AGPL-3.0-only

// Package language defines the per-language processor port and the process-wide
// registry. Tokenization must iterate by grapheme cluster (implementations use
// rivo/uniseg), never by rune: a combining mark or an emoji sequence is one
// character to the user and must not be split into separate tokens.
package language

import "sync"

// Tag is a BCP-47 language tag.
type Tag string

// Token is one tokenized unit. Start and Length are its range in the original
// text, counted in UTF-16 code units so highlights line up with client-side
// string indexing.
type Token struct {
	Text   string
	Start  int // UTF-16 offset
	Length int // UTF-16 length
}

// Lemma maps one token to its lemmas — one to many, since "gonna" lemmatizes
// to [go, to].
type Lemma struct {
	TokenIndex int
	Lemmas     []string
}

// Processor is the tokenization, normalization and lemmatization of one
// language; implementations live in infrastructure.
type Processor interface {
	Tag() Tag
	// Identity identifies the processor (tag + version); it is what gets
	// written to the user_settings.lemmaProcessor setting.
	Identity() string
	Tokenize(text string) []Token
	// Normalize folds case and accents; indexing and querying both go through
	// it so the two sides agree on what "equal" means.
	Normalize(text string) string
	Lemmatize(tokens []Token) []Lemma
}

// Registry looks processors up by tag. Both the indexing side and the query
// side obtain engines only through Active(); nothing may bypass it, otherwise
// the two sides could run different processor versions and the index would
// silently stop matching.
type Registry struct {
	mu    sync.RWMutex
	items map[Tag]Processor
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry { return &Registry{items: map[Tag]Processor{}} }

// Register adds a processor, replacing any earlier one for the same tag.
func (r *Registry) Register(p Processor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[p.Tag()] = p
}

// Get returns the processor registered under tag; false if none is.
func (r *Registry) Get(tag Tag) (Processor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.items[tag]
	return p, ok
}

// Tags lists every registered tag, in no particular order.
func (r *Registry) Tags() []Tag {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tag, 0, len(r.items))
	for t := range r.items {
		out = append(out, t)
	}
	return out
}

// defaultRegistry is the process-wide registry; Active() is the only way to
// reach it.
var (
	defaultRegistry = NewRegistry()
	activeMu        sync.RWMutex
)

// SetDefaultRegistry replaces the process-wide registry; called once at wiring
// time.
func SetDefaultRegistry(r *Registry) {
	activeMu.Lock()
	defaultRegistry = r
	activeMu.Unlock()
}

// Active returns the process-wide registry: the single source of processors
// for indexing and querying alike.
func Active() *Registry {
	activeMu.RLock()
	defer activeMu.RUnlock()
	return defaultRegistry
}

// TrimTag reduces a BCP-47 tag to its primary subtag (zh-Hans → zh) for coarse
// matching.
func TrimTag(tag Tag) Tag {
	for i, c := range tag {
		if c == '-' {
			return tag[:i]
		}
	}
	return tag
}
