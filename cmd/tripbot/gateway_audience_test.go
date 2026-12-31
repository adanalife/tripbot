package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/viewstats"
)

// A non-Twitch instance has no TWITCH_API_URL, so its viewer count has to come
// from its own platform's gateway; read through the Helix client alone it would
// record no audience at all.
func TestUpdateAudienceReadsThePlatformsOwnGateway(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/viewers" {
			t.Errorf("path = %q, want /v1/viewers", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"count":7,"live":true}`))
	}))
	defer gw.Close()

	tb := &Tripbot{cfg: &c.TripbotConfig{Platform: "youtube", YouTubeAPIURL: gw.URL}}
	src := gatewayChatterSource{t: tb}
	src.UpdateAudience()

	want := viewstats.Audience{Count: 7, Live: true, Reported: true}
	if got := src.Audience(); got != want {
		t.Errorf("audience = %+v, want %+v", got, want)
	}
}

func TestUpdateAudienceWithNoGatewayReportsNothing(t *testing.T) {
	tb := &Tripbot{cfg: &c.TripbotConfig{Platform: "youtube"}}
	src := gatewayChatterSource{t: tb}
	src.UpdateAudience()
	if got := src.Audience(); got.Reported {
		t.Errorf("audience = %+v, want unreported", got)
	}
}
