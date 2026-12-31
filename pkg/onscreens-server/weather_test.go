package onscreensServer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	rot "github.com/adanalife/tripbot/pkg/rotator"
)

func TestWeatherView(t *testing.T) {
	cases := map[string]onscreenView{
		"":                             {},
		"Partly cloudy, 71°F":          {Content: `<span class="wx-icon">⛅</span> 71°F`, IsShowing: true},
		"Unknown conditions, 71°F":     {Content: "Unknown conditions, 71°F", IsShowing: true},
		"Thunderstorm with hail, 34°F": {Content: `<span class="wx-icon">⛈️</span> 34°F`, IsShowing: true},
	}
	for desc, want := range cases {
		if got := weatherView(rot.Vars{"weather": desc}, true); got != want {
			t.Errorf("weatherView(%q) = %+v, want %+v", desc, got, want)
		}
	}
	if got := weatherView(nil, true); got.IsShowing {
		t.Errorf("weatherView(nil) shows: %+v", got)
	}
	if got := weatherView(rot.Vars{"weather": "Partly cloudy, 71°F"}, false); got.IsShowing {
		t.Errorf("weatherView shows off its turn: %+v", got)
	}
}

// The overlay is on turn for weatherShowFor at the top of each weatherEvery,
// and for weatherShowFor after a !weather wherever that lands.
func TestWeatherOnTurn(t *testing.T) {
	s := newTestServer(t)
	top := time.Date(2026, 11, 30, 12, 5, 0, 0, time.UTC)
	mid := top.Add(weatherEvery / 2)
	for _, tc := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"top of the window", top, true},
		{"last moment of the turn", top.Add(weatherShowFor - time.Nanosecond), true},
		{"turn over", top.Add(weatherShowFor), false},
		{"mid-window", mid, false},
	} {
		if got := s.weatherOnTurn(tc.at); got != tc.want {
			t.Errorf("%s: weatherOnTurn(%s) = %v, want %v", tc.name, tc.at, got, tc.want)
		}
	}

	s.showWeatherUntil(mid.Add(weatherShowFor))
	if !s.weatherOnTurn(mid) {
		t.Error("a !weather turn doesn't show the overlay mid-window")
	}
	if s.weatherOnTurn(mid.Add(weatherShowFor)) {
		t.Error("a !weather turn outlasts weatherShowFor")
	}
}

// state.json carries the weather overlay while the clip data is fresh and
// hides it once the feed has gone quiet past locationDataTTL.
func TestStateHandlerWeather(t *testing.T) {
	// Always on turn, so the read below doesn't depend on the wall clock.
	every, showFor := weatherEvery, weatherShowFor
	weatherShowFor = weatherEvery
	t.Cleanup(func() { weatherEvery, weatherShowFor = every, showFor })
	s := newTestServer(t)
	read := func() onscreenView {
		t.Helper()
		rec := httptest.NewRecorder()
		s.onscreensStateHandler(rec, httptest.NewRequest(http.MethodGet, "/onscreens/state.json", nil))
		var got map[string]onscreenView
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decoding state.json: %v", err)
		}
		return got[SlugWeather]
	}

	stageClipData(t, clipVars, time.Now())
	if got := read(); !got.IsShowing || got.Content != `<span class="wx-icon">☀️</span> 88°F` {
		t.Errorf("fresh weather = %+v", got)
	}
	stageClipData(t, clipVars, time.Now().Add(-locationDataTTL-time.Second))
	if got := read(); got.IsShowing {
		t.Errorf("stale weather still shows: %+v", got)
	}
}
