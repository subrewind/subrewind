// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"strings"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// setByID fetches a set's DTO through GET /subtitle-sets (to assert stored state).
func (f *subFixture) setByID(id int64) map[string]any {
	f.t.Helper()
	for _, s := range itemsOf(f.t, f.do("GET", "/api/v1/videos/1/subtitle-sets", nil, http.StatusOK), "items") {
		if int64(s["id"].(float64)) == id {
			return s
		}
	}
	f.t.Fatalf("set %d not found", id)
	return nil
}

// PATCH /subtitle-sets/{setId}: offsetMs / isDefault / excluded apply and are
// echoed; making a set default demotes the video's other default set; a
// non-object body is 422; unknown set 404.
func TestUpdateSet(t *testing.T) {
	f := newSubFixture(t)
	en := f.seedSet("en", f.seedCandidate("en", "/m/v.en.srt"), library.ImportImported, false)
	zh := f.seedSet("zh", f.seedCandidate("zh", "/m/v.zh.srt"), library.ImportImported, false)
	// Neither is default at first; make zh the default so that "making en the
	// default demotes zh" has something to demote.
	f.do("PATCH", "/api/v1/subtitle-sets/"+itoa(zh), map[string]any{"isDefault": true}, http.StatusOK)
	body := f.do("PATCH", "/api/v1/subtitle-sets/"+itoa(en), map[string]any{"offsetMs": 250, "excluded": true, "isDefault": true}, http.StatusOK)
	if body["offsetMs"] != float64(250) || body["excluded"] != true || body["isDefault"] != true {
		t.Fatalf("patched set: %v", body)
	}
	if body["importState"] != "imported" {
		t.Errorf("patch must not touch import fields: %v", body)
	}
	var defaults int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM subtitle_sets WHERE video_id=1 AND is_default=1`).Scan(&defaults); err != nil {
		t.Fatal(err)
	}
	if defaults != 1 {
		t.Errorf("exactly one default set expected after patch, got %d", defaults)
	}
	if f.setByID(en)["isDefault"] != true || f.setByID(zh)["isDefault"] != false {
		t.Errorf("en must be the sole default (zh demoted): en=%v zh=%v", f.setByID(en)["isDefault"], f.setByID(zh)["isDefault"])
	}
	rec, out := doRaw(t, f.s.router, "PATCH", "/api/v1/subtitle-sets/"+itoa(zh), f.token, []byte("[]"))
	if rec.Code != http.StatusUnprocessableEntity || out["code"] != "validation_failed" {
		t.Fatalf("non-object body must 422, got %d %v", rec.Code, out)
	}
	f.do("PATCH", "/api/v1/subtitle-sets/999", map[string]any{"offsetMs": 1}, http.StatusNotFound)
}

// DELETE /subtitle-sets/{setId} → 204; the set and its cues disappear; deleting
// again → 404.
func TestDeleteSet(t *testing.T) {
	f := newSubFixture(t)
	setID := f.seedSet("en", f.seedCandidate("en", "/m/v.en.srt"), library.ImportImported, false)
	f.seedCue(setID, 0, 1000, "line")
	f.do("DELETE", "/api/v1/subtitle-sets/"+itoa(setID), nil, http.StatusNoContent)
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM cues WHERE set_id=?`, setID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("cues must cascade with the set, got %d", n)
	}
	f.do("DELETE", "/api/v1/subtitle-sets/"+itoa(setID), nil, http.StatusNotFound)
}

// GET /videos/{videoId}/subtitles/{setId}.vtt: times are converted with the
// set's offset; not imported → 409; the set belongs to another video → 404.
func TestVTTEndpoint(t *testing.T) {
	f := newSubFixture(t)
	setID := f.seedSet("en", f.seedCandidate("en", "/m/v.en.srt"), library.ImportImported, false)
	f.seedCue(setID, 1000, 2000, "a & b")
	if _, err := f.db.Exec(`UPDATE subtitle_sets SET offset_ms=500 WHERE id=?`, setID); err != nil {
		t.Fatal(err)
	}
	rec := f.getText("/api/v1/videos/1/subtitles/" + itoa(setID) + ".vtt")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/vtt; charset=utf-8" {
		t.Fatalf("vtt: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if text := rec.Body.String(); !strings.Contains(text, "WEBVTT") || !strings.Contains(text, "00:00:01.500 --> 00:00:02.500") || !strings.Contains(text, "a &amp; b") {
		t.Errorf("vtt body = %q", text)
	}
	// The suffix-less URL is accepted too.
	if rec := f.getText("/api/v1/videos/1/subtitles/" + itoa(setID)); rec.Code != http.StatusOK {
		t.Errorf("suffix-less vtt url must work, got %d", rec.Code)
	}
	pending := f.seedSet("zh", f.seedCandidate("zh", "/m/v.zh.srt"), library.ImportPending, false)
	rec, _ = f.request("GET", "/api/v1/videos/1/subtitles/"+itoa(pending)+".vtt", nil)
	if rec.Code != http.StatusConflict {
		t.Errorf("pending set vtt must 409, got %d", rec.Code)
	}
	rec, _ = f.request("GET", "/api/v1/videos/999/subtitles/"+itoa(setID)+".vtt", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("other video must 404, got %d", rec.Code)
	}
	rec, _ = f.request("GET", "/api/v1/videos/1/subtitles/abc.vtt", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("non-numeric setId must 404, got %d", rec.Code)
	}
}
