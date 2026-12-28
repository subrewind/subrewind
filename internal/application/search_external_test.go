// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"net/url"
	"strconv"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/domain/online"
	"github.com/subrewind/subrewind/internal/domain/search"
	infsq "github.com/subrewind/subrewind/internal/infrastructure/sqlite"
)

// fakeBilibili rebuilds the URL the way the production bilibili adapter does
// (this package does not import infrastructure; the format is defined by
// internal/infrastructure/platform, and if the two drift the platform adapter's
// own tests go red first).
type fakeBilibili struct{}

func (*fakeBilibili) Platform() string { return "bilibili" }

func (*fakeBilibili) Parse(string) (online.Ref, bool) { return online.Ref{}, false }

func (*fakeBilibili) PlaybackURL(ref online.Ref, startMs, endMs int) string {
	part := max(ref.Part, 1)
	return "https://www.bilibili.com/video/" + ref.PlatformVideoID +
		"?p=" + strconv.Itoa(part) +
		"&t=" + strconv.Itoa(startMs/1000) +
		"&subrewind_ab=" + strconv.Itoa(startMs) + "," + strconv.Itoa(endMs) +
		"&subrewind_v=" + url.QueryEscape("bilibili:"+ref.PlatformVideoID+":"+strconv.Itoa(part))
}

func (*fakeBilibili) NormalizeLang(s string) (string, bool) { return s, false }

// fakeRegistry holds only bilibili; youtube is deliberately left out to test
// "cannot build → leave empty".
type fakeRegistry struct{ items map[string]online.Adapter }

func (r *fakeRegistry) Parse(string) (online.Ref, string, bool) { return online.Ref{}, "", false }

func (r *fakeRegistry) Get(platform string) (online.Adapter, bool) {
	a, ok := r.items[platform]
	return a, ok
}

// hitSearcher returns preset hits so the use case layer only runs the
// "build the URL" step.
type hitSearcher struct{ hits []search.Hit }

func (h *hitSearcher) Search(context.Context, *search.Query, search.Filter) (search.Result, error) {
	return search.Result{Items: h.hits}, nil
}

func (h *hitSearcher) CountCandidates(context.Context, *search.Query, search.Filter) (int64, error) {
	return 0, nil
}

func externalFixture(t *testing.T, searcher search.Searcher, adapters PlatformRegistry) *SearchService {
	t.Helper()
	db, err := infsq.Open(t.TempDir() + "/external.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := infsq.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'u','h','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	return NewSearchService(searcher, infsq.NewSettingsRepository(db), adapters)
}

var onlineBili = search.Hit{
	VideoID: 3, Source: string(library.SourceOnline), Platform: "bilibili", PlatformVideoID: "BV1xx411c7mD", Part: 2,
	StartMs: 1200, EndMs: 3456, OffsetMs: 1500, Text: "look",
}

// Online hit: the URL carries both kinds of parameter, times = subtitle set
// coordinates + set offset (1200+1500 / 3456+1500), the part passed as is.
func TestSearchFillsExternalURLForOnlineHit(t *testing.T) {
	reg := &fakeRegistry{items: map[string]online.Adapter{
		"bilibili": &fakeBilibili{},
	}}
	svc := externalFixture(t, &hitSearcher{hits: []search.Hit{onlineBili}}, reg)
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(out.Items))
	}
	want := "https://www.bilibili.com/video/BV1xx411c7mD?p=2&t=2&subrewind_ab=2700,4956&subrewind_v=bilibili%3ABV1xx411c7mD%3A2"
	if got := out.Items[0].ExternalURL; got != want {
		t.Fatalf("ExternalURL = %q, want %q", got, want)
	}
}

// A local hit gets no URL; an unregistered platform (youtube) and a missing
// identity column (empty platform / empty video id) are also left empty,
// without an error. The empty platform is registered in this registry on
// purpose: had the registry no adapter for "", the lookup would keep the URL
// empty on its own and the identity guard in fillExternalURLs would go untested.
func TestSearchLeavesExternalURLEmptyWhenNotResolvable(t *testing.T) {
	reg := &fakeRegistry{items: map[string]online.Adapter{
		"bilibili": &fakeBilibili{},
		"":         &fakeBilibili{},
	}}
	hits := []search.Hit{
		{VideoID: 1, Source: string(library.SourceLocal), StartMs: 100, EndMs: 900, Text: "look"},
		onlineBili,
		{VideoID: 4, Source: string(library.SourceOnline), Platform: "youtube", PlatformVideoID: "dQw4w9WgXcQ", Part: 1, StartMs: 100, EndMs: 900, Text: "look"},
		{VideoID: 5, Source: string(library.SourceOnline), Platform: "", PlatformVideoID: "BV1xx411c7m", Part: 1, StartMs: 100, EndMs: 900, Text: "look"},
		{VideoID: 6, Source: string(library.SourceOnline), Platform: "bilibili", PlatformVideoID: "", Part: 1, StartMs: 100, EndMs: 900, Text: "look"},
	}
	svc := externalFixture(t, &hitSearcher{hits: hits}, reg)
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != len(hits) {
		t.Fatalf("got %d items, want %d", len(out.Items), len(hits))
	}
	for i, h := range out.Items {
		wantEmpty := i != 1
		if wantEmpty && h.ExternalURL != "" {
			t.Errorf("item %d (source=%s platform=%q): ExternalURL = %q, want empty", i, h.Source, h.Platform, h.ExternalURL)
		}
		if !wantEmpty && h.ExternalURL == "" {
			t.Errorf("item %d: ExternalURL empty, want a URL", i)
		}
	}
}

// Without an adapter registry (a reduced assembly) no hit gets a URL and
// nothing panics.
func TestSearchExternalURLWithoutRegistry(t *testing.T) {
	svc := externalFixture(t, &hitSearcher{hits: []search.Hit{onlineBili}}, nil)
	out, err := svc.Search(context.Background(), 1, SearchInput{Query: "look", Mode: "exact"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || out.Items[0].ExternalURL != "" {
		t.Fatalf("want 1 hit with empty ExternalURL, got %+v", out.Items)
	}
}
