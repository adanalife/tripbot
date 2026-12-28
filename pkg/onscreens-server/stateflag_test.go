package onscreensServer

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/gorilla/mux"
	"github.com/nats-io/nats.go"
)

// The fifty flags are each filed under an abbreviation the bot's state table
// knows, so the name a command reveals finds its flag.
func TestEveryFlagShowsByStateName(t *testing.T) {
	s := newTestServer(t)
	flags, err := stateflagPNGs.ReadDir("assets/stateflags")
	if err != nil {
		t.Fatal(err)
	}
	if len(flags) != 50 {
		t.Errorf("%d flags embedded, want 50", len(flags))
	}
	for _, f := range flags {
		abbrev := strings.TrimSuffix(f.Name(), ".png")
		name := helpers.StateAbbrevToState(abbrev)
		s.Stateflag.Hide()
		s.showStateflag(name, time.Minute)
		if got := s.Stateflag.view(); !got.IsShowing || got.Content != abbrev {
			t.Errorf("%s (%q): %+v, want it showing", f.Name(), name, got)
		}
	}
}

func TestStateflagShow(t *testing.T) {
	s := newTestServer(t)
	asset := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/onscreens/asset/stateflag", nil), map[string]string{"name": SlugStateflag})
		s.onscreensAssetHandler(rec, req)
		return rec
	}
	if got := asset().Code; got != http.StatusNotFound {
		t.Errorf("asset before any show = %d, want 404", got)
	}

	s.handleStateflagShow(&nats.Msg{Data: []byte(`{"state":"Utah"}`)})
	if got := s.Stateflag.view(); !got.IsShowing || got.Content != "ut" {
		t.Errorf("after a show for Utah: %+v, want ut showing", got)
	}
	rec := asset()
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.Len() == 0 {
		t.Errorf("asset = %d %q, %d bytes; want a PNG", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	// A state with no flag leaves the one on screen alone.
	s.handleStateflagShow(&nats.Msg{Data: []byte(`{"state":"../GPS"}`)})
	if got := s.Stateflag.view(); got.Content != "ut" {
		t.Errorf("an unknown state replaced the flag: %+v", got)
	}
}
