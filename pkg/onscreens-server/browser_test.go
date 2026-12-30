package onscreensServer

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

func TestOnscreensAssetHandler_GPSAndUnknown(t *testing.T) {
	s := newTestServer(t)
	asset := func(name string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/onscreens/asset/"+name, nil), map[string]string{"name": name})
		s.onscreensAssetHandler(rec, req)
		return rec
	}

	rec := asset(SlugGPS)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" ||
		rec.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(rec.Body.Bytes(), gpsPNG) {
		t.Errorf("gps asset = %d %q, %d bytes; want the embedded PNG, uncached",
			rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	// A text onscreen has a page but no image.
	if got := asset("leaderboard").Code; got != http.StatusNotFound {
		t.Errorf("asset for a slug with no image = %d, want 404", got)
	}
}

func TestOnscreensRenderHandler_UnknownPage(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	req := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/onscreens/render/nope", nil), map[string]string{"name": "nope"})
	s.onscreensRenderHandler(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("render of an unknown page = %d, want 404", rec.Code)
	}
}
