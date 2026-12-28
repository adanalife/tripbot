package onscreensServer

import (
	"context"
	"time"

	oe "github.com/adanalife/tripbot/pkg/onscreens-events"
	rot "github.com/adanalife/tripbot/pkg/rotator"
)

// sampleEvery paces the sample loop: often enough to replay the timewarp while
// someone is looking, and well inside locationDataTTL.
const sampleEvery = 15 * time.Second

// ShowSample fills every overlay with sample content, through the same
// renderers live content takes, and keeps it up until ctx ends. It is for
// judging the overlays in a browser with no bot, NATS or stream behind them.
func (s *Server) ShowSample(ctx context.Context) {
	s.MiddleText.Show("Try `!location` to see where we are")
	s.GPS.Show("")
	s.GasGauge.Show(renderGasGauge(0.62, "62 of 100 miles funded"))
	s.Leaderboard.Show(renderLeaderboard("December Miles", [][]string{
		{"roadtrip_rachel", "1284.6"},
		{"a_very_long_username_here", "967.2"},
		{"mapfan42", "803.0"},
		{"desertdriver", "411.5"},
		{"nightowl", "96.3"},
		{"firsttimer", "4.1"},
	}))
	s.Reply.Show(renderReply("mapfan42", "We're near Moab, Utah. Try `!guess` to play along, or `!sunset` to see how much daylight is left."))
	s.timewarpNoBackground.Store(true)
	s.timewarpDirection.Store(oe.WarpForward)

	s.refreshSample(time.Now())
	go func() {
		tick := time.NewTicker(sampleEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				s.refreshSample(now)
			}
		}
	}()
}

// refreshSample renews the overlays that age out on their own, and replays the
// timewarp.
func (s *Server) refreshSample(now time.Time) {
	liveLocation.set(rot.Vars{
		"location": "Moab, Utah",
		"state":    "Utah",
		"date":     "May 14, 2018",
		"weather":  "Partly cloudy, 71°F",
		"sunset":   "8:21 PM",
	}, now)
	s.showWeatherUntil(now.Add(2 * sampleEvery))
	s.setMinimap(true, now)
	s.plotMinimap(38.57, -109.55, "Utah", now)
	s.showStateflag("Utah", 2*sampleEvery)
	s.Timewarp.ShowFor("mapfan42", timewarpDuration)
}
