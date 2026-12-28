// SPDX-License-Identifier: AGPL-3.0-only

package platform

import "github.com/subrewind/subrewind/internal/domain/online"

// Adapters holds every platform adapter. Adding a platform = adding one
// online.Adapter implementation and listing it below.
var Adapters = NewRegistry(NewBilibili(), NewYouTube())

// Registry holds adapters by platform name while keeping the order they were
// passed in. Read-only after construction; no locking.
type Registry struct {
	byPlatform map[string]online.Adapter
	ordered    []online.Adapter
}

// NewRegistry builds a registry from the given adapters; when two share a
// platform name the later one wins, and the order is that of first appearance.
func NewRegistry(items ...online.Adapter) *Registry {
	r := &Registry{byPlatform: make(map[string]online.Adapter, len(items))}
	for _, a := range items {
		if _, seen := r.byPlatform[a.Platform()]; !seen {
			r.ordered = append(r.ordered, a)
		}
		r.byPlatform[a.Platform()] = a
	}
	return r
}

// Get returns the adapter of a platform; false when it is not registered.
func (r *Registry) Get(platform string) (online.Adapter, bool) {
	a, ok := r.byPlatform[platform]
	return a, ok
}

// All lists every adapter in registration order.
func (r *Registry) All() []online.Adapter {
	return append([]online.Adapter(nil), r.ordered...)
}

// Parse tries every adapter in registration order and returns the first
// platform that recognises the URL together with its Ref; false when none does.
// The two platforms' domains do not overlap, so normally the order does not
// matter; it is kept only to make the behaviour predictable.
func (r *Registry) Parse(pageURL string) (online.Ref, string, bool) {
	for _, a := range r.ordered {
		if ref, ok := a.Parse(pageURL); ok {
			return ref, a.Platform(), true
		}
	}
	return online.Ref{}, "", false
}
