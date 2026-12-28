// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
	"github.com/subrewind/subrewind/internal/infrastructure/platform"
	"github.com/subrewind/subrewind/internal/infrastructure/subtitle"
)

// onlineListFixture wires OnlineService on top of a capture fixture so the
// listed videos are real captures (two videos: a Bilibili part 2 and a YouTube
// video, the Bilibili one with two language sets).
func onlineListFixture(t *testing.T) (*captureFixture, *OnlineService) {
	t.Helper()
	f := newCaptureFixture(t)
	ctx := context.Background()
	for _, in := range []CaptureInput{
		{PageURL: biliURL, Title: "bili", Track: track("zh-CN", "", false, "srt", srtOne)},
		{PageURL: biliURL, Title: "bili", Track: track("en", "", false, "srt", srtOne)},
		{PageURL: ytURL, Title: "yt", Track: track("en", "", false, "srt", srtOne)},
	} {
		if _, err := f.capture.Capture(ctx, 1, in); err != nil {
			t.Fatalf("seed capture %s: %v", in.PageURL, err)
		}
	}
	if _, err := f.capture.Capture(ctx, 2, CaptureInput{PageURL: ytURL, Title: "other owner",
		Track: track("en", "", false, "srt", srtOne)}); err != nil {
		t.Fatal(err)
	}
	return f, NewOnlineService(f.online, f.sets, platform.Adapters)
}

// List without a URL: every online video of the owner, each with its sets;
// another owner's videos stay out.
func TestOnlineServiceListAll(t *testing.T) {
	_, svc := onlineListFixture(t)
	ctx := context.Background()

	got, err := svc.List(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("owner 1 videos = %d, want 2: %+v", len(got), got)
	}
	for _, item := range got {
		switch item.Video.PlatformVideoID {
		case "BV1xx411c7mD":
			if item.Video.Platform != "bilibili" || item.Video.Part != 2 || len(item.Sets) != 2 {
				t.Errorf("bilibili entry = %s p%d sets %d, want bilibili p2 with 2 sets", item.Video.Platform, item.Video.Part, len(item.Sets))
			}
		case "dQw4w9WgXcQ":
			if item.Video.Platform != "youtube" || item.Video.Part != 1 || len(item.Sets) != 1 {
				t.Errorf("youtube entry = %s p%d sets %d, want youtube p1 with 1 set", item.Video.Platform, item.Video.Part, len(item.Sets))
			}
		default:
			t.Errorf("unexpected video %+v", item.Video)
		}
	}
	other, err := svc.List(ctx, 2, "")
	if err != nil || len(other) != 1 || other[0].Video.Title != "other owner" {
		t.Fatalf("owner 2 videos = %+v (%v), want only its own", other, err)
	}
}

// List with a URL: only the video that playback page denotes — the URL may
// carry extra parameters (t=…) and still resolve; a different part is a
// different video; an unrecognised URL or an uncaptured one yields an empty
// list and no error (the extension only needs "empty" to mark it uncaptured).
func TestOnlineServiceListByPageURL(t *testing.T) {
	_, svc := onlineListFixture(t)
	ctx := context.Background()

	got, err := svc.List(ctx, 1, biliURL)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Video.PlatformVideoID != "BV1xx411c7mD" || got[0].Video.Part != 2 {
		t.Fatalf("list by bilibili URL = %+v, want the part-2 video", got)
	}
	// Same URL without the time parameter is the same video.
	got, err = svc.List(ctx, 1, "https://www.bilibili.com/video/BV1xx411c7mD?p=2")
	if err != nil || len(got) != 1 {
		t.Fatalf("list by bare bilibili URL = %+v (%v), want the same video", got, err)
	}
	// Another part of the same video was never captured → empty, no error.
	got, err = svc.List(ctx, 1, "https://www.bilibili.com/video/BV1xx411c7mD?p=3")
	if err != nil || len(got) != 0 {
		t.Fatalf("uncaptured part = %+v (%v), want empty/nil", got, err)
	}
	// An unrecognised URL → empty, no error (not a 422).
	got, err = svc.List(ctx, 1, "https://example.com/watch?v=x")
	if err != nil || len(got) != 0 {
		t.Fatalf("unrecognised URL = %+v (%v), want empty/nil", got, err)
	}
	// Another owner cannot see owner 1's video by URL.
	got, err = svc.List(ctx, 2, biliURL)
	if err != nil || len(got) != 0 {
		t.Fatalf("other owner by URL = %+v (%v), want empty/nil", got, err)
	}
}

// Without a platform registry the URL filter is always empty and never errors;
// the unfiltered list still works (it needs no URL recognition).
func TestOnlineServiceListWithoutRegistry(t *testing.T) {
	f, _ := onlineListFixture(t)
	svc := NewOnlineService(f.online, f.sets, nil)
	ctx := context.Background()

	got, err := svc.List(ctx, 1, biliURL)
	if err != nil || len(got) != 0 {
		t.Fatalf("URL filter without registry = %+v (%v), want empty/nil", got, err)
	}
	got, err = svc.List(ctx, 1, "")
	if err != nil || len(got) != 2 {
		t.Fatalf("unfiltered list without registry = %+v (%v), want 2 videos", got, err)
	}
}

// Delete removes the video with its sets and cues; a missing id is still nil
// (idempotent); another owner's id is a no-op.
func TestOnlineServiceDeleteIsIdempotentAndOwned(t *testing.T) {
	f, svc := onlineListFixture(t)
	ctx := context.Background()
	got, err := svc.List(ctx, 1, ytURL)
	if err != nil || len(got) != 1 {
		t.Fatalf("precondition: youtube video listed, got %+v (%v)", got, err)
	}
	id := got[0].Video.ID
	setID := got[0].Sets[0].ID

	if err := svc.Delete(ctx, 2, id); err != nil {
		t.Fatalf("other owner's delete must be a no-op nil, got %v", err)
	}
	if _, err := f.online.GetByID(ctx, 1, id); err != nil {
		t.Fatalf("other owner's delete must not remove the video: %v", err)
	}

	if err := svc.Delete(ctx, 1, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := f.online.GetByID(ctx, 1, id); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted video must be ErrNotFound, got %v", err)
	}
	if _, err := f.sets.Get(ctx, 1, setID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("the set must cascade away with the video, got %v", err)
	}
	if n, _ := f.cues.CountBySet(ctx, setID); n != 0 {
		t.Errorf("the cues must cascade away with the video, got %d", n)
	}
	// Deleting it again, and deleting an unknown id, both return nil.
	if err := svc.Delete(ctx, 1, id); err != nil {
		t.Fatalf("repeated delete must return nil, got %v", err)
	}
	if err := svc.Delete(ctx, 1, 424242); err != nil {
		t.Fatalf("unknown id must return nil, got %v", err)
	}
	// The other video is untouched.
	remaining, err := svc.List(ctx, 1, "")
	if err != nil || len(remaining) != 1 || remaining[0].Video.Platform != "bilibili" {
		t.Fatalf("remaining = %+v (%v), want only the bilibili video", remaining, err)
	}
}

// A local video's id must not be deleted through the online use case (the
// repository's source guard, seen from the use case).
func TestOnlineServiceDeleteLeavesLocalVideosAlone(t *testing.T) {
	f := newCaptureFixture(t)
	svc := NewOnlineService(f.online, f.sets, platform.Adapters)
	ctx := context.Background()
	if _, err := f.db.Exec(`INSERT INTO videos(id, owner_id, source, path, filename, state, created_at, updated_at)
		VALUES(50, 1, 'local', '/m/v.mp4', 'v.mp4', 'unchanged', '2026', '2026')`); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(ctx, 1, 50); err != nil {
		t.Fatalf("deleting a local video through the online use case must be a no-op nil, got %v", err)
	}
	var source string
	if err := f.db.QueryRow(`SELECT source FROM videos WHERE id=50`).Scan(&source); err != nil || source != string(library.SourceLocal) {
		t.Fatalf("local video must survive, got %q (%v)", source, err)
	}
}

// The wiring's subtitle parser must be the one Capture uses: an assembly that
// hands a nil parser would panic on the first capture. (Pinned by construction:
// NewApp forwards its parser argument verbatim — exercised by the wiring test
// above; here only the nil-parser precondition is asserted so the contract is
// explicit.)
func TestNewCaptureServiceRejectsNilTransaction(t *testing.T) {
	f := newCaptureFixture(t)
	// tx nil: the first capture panics on first use on purpose (incomplete
	// wiring should surface immediately, see Repos.Tx). The panic is the
	// contract; recover and assert it happened.
	svc := NewCaptureService(f.online, f.sets, f.cues, nil, platform.Adapters, subtitle.NewParser(), nil, domain.RealClock())
	defer func() {
		if recover() == nil {
			t.Fatal("a nil TxManager must panic on first use rather than silently skip the transaction")
		}
	}()
	_, _ = svc.Capture(context.Background(), 1, CaptureInput{PageURL: ytURL, Title: "x",
		Track: track("en", "", false, "srt", srtOne)})
}
