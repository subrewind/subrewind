// SPDX-License-Identifier: AGPL-3.0-only

package httpx

import (
	"net/http"
	"testing"

	"github.com/subrewind/subrewind/internal/domain/library"
)

// importedSet creates an imported en set and returns its id.
func (f *subFixture) importedSet() int64 {
	return f.seedSet("en", f.seedCandidate("en", "/m/v.en.srt"), library.ImportImported, true)
}

// GET /subtitle-sets/{setId}/cues: ordered by (startMs, id); pending set → 409;
// unknown set → 404.
func TestListCues(t *testing.T) {
	f := newSubFixture(t)
	setID := f.importedSet()
	f.seedCue(setID, 3000, 4000, "later")
	first := f.seedCue(setID, 1000, 2000, "earlier")
	body := f.do("GET", "/api/v1/subtitle-sets/"+itoa(setID)+"/cues", nil, http.StatusOK)
	items := itemsOf(t, body, "items")
	if len(items) != 2 || int64(items[0]["id"].(float64)) != first {
		t.Fatalf("cues must be ordered by startMs: %v", items)
	}
	c := items[0]
	if c["setId"] != float64(setID) || c["text"] != "earlier" || c["updatedAt"] == "" {
		t.Errorf("cue fields: %v", c)
	}
	for _, gone := range []string{"ordinal", "contentHash"} {
		if _, ok := c[gone]; ok {
			t.Errorf("cue must not carry %s any more: %v", gone, c)
		}
	}
	pending := f.seedSet("zh", f.seedCandidate("zh", "/m/v.zh.srt"), library.ImportPending, false)
	f.do("GET", "/api/v1/subtitle-sets/"+itoa(pending)+"/cues", nil, http.StatusConflict)
	f.do("GET", "/api/v1/subtitle-sets/999/cues", nil, http.StatusNotFound)
}
