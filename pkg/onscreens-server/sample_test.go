package onscreensServer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Sample mode exists to show every overlay, so one registered without sample
// content would be missing from the page someone is judging.
func TestShowSampleFillsEveryOverlay(t *testing.T) {
	s := newTestServer(t)
	t.Cleanup(func() { liveLocation.set(nil, time.Time{}) })
	s.ShowSample(t.Context())

	rec := httptest.NewRecorder()
	s.onscreensStateHandler(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/onscreens/state.json", nil))
	var got map[string]onscreenView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding state.json: %v", err)
	}
	for slug := range onscreenRegistry {
		if !got[slug].IsShowing {
			t.Errorf("%s: not showing", slug)
		}
		// The GPS icon is a fixed image, with no content of its own.
		if got[slug].Content == "" && slug != SlugGPS {
			t.Errorf("%s: no sample content", slug)
		}
	}
}
