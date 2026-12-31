package onscreensServer

import (
	"strings"
	"testing"
	"time"

	rot "github.com/adanalife/tripbot/pkg/rotator"
)

// clipVars is a full set of clip data, as handleLocationUpdate builds from a
// location.update it just received.
var clipVars = rot.Vars{
	"location": "Moab, Utah",
	"state":    "Utah",
	"date":     "Thursday June 14, 2018",
	"weather":  "Clear sky, 88°F",
	"sunset":   "8:42 PM",
}

func poolHasText(pool []rot.Message, text string) bool {
	for _, m := range pool {
		if m.Text == text {
			return true
		}
	}
	return false
}

// stageClipData caches vars as of at and clears them when the test ends —
// liveLocation is package-scoped, so a test that left data behind would leak into
// the next one.
func stageClipData(t *testing.T, vars rot.Vars, at time.Time) {
	t.Helper()
	liveLocation.set(vars, at)
	t.Cleanup(func() { liveLocation.set(nil, time.Time{}) })
}

func TestLocationStoreFreshness(t *testing.T) {
	s := &locationStore{}
	now := time.Now()
	s.set(clipVars, now)

	if got := s.snapshot(now); got["location"] != "Moab, Utah" || got["weather"] != "Clear sky, 88°F" {
		t.Errorf("fresh snapshot = %v, want the set values", got)
	}
	if got := s.snapshot(now.Add(locationDataTTL + time.Minute)); got != nil {
		t.Errorf("snapshot past the TTL = %v, want nil (stale)", got)
	}
	if got := (&locationStore{}).snapshot(now); got != nil {
		t.Errorf("an unset store = %v, want nil", got)
	}
}

// The promo corners' live-data lines are written in $variables, so the pool always
// carries them and it's the pick that drops them when the data isn't there. This
// covers them rendering substituted when it is.
func TestPromoRotatorsRenderLiveClipData(t *testing.T) {
	cfg := rotatorConf(platformYouTube, false) // bot-less, so pool() returns the promo set
	stageClipData(t, clipVars, time.Now())

	if got := currentPool(leftRotator(cfg)); !poolHasText(got, "📍 $location") {
		t.Errorf("promo left pool missing the location line: %+v", got)
	}
	if got := currentPool(rightRotator(cfg)); !poolHasText(got, "📅 $date") {
		t.Errorf("promo right pool missing the date line: %+v", got)
	}

	var sawLocation, sawDate bool
	for i := 0; i < 4000 && !(sawLocation && sawDate); i++ {
		if leftRotator(cfg).content() == "📍 Moab, Utah" {
			sawLocation = true
		}
		if rightRotator(cfg).content() == "📅 Thursday June 14, 2018" {
			sawDate = true
		}
	}
	if !sawLocation || !sawDate {
		t.Errorf("expected both live lines to render substituted: location=%v date=%v", sawLocation, sawDate)
	}
}

func TestStaleClipDataDropsTheLiveLines(t *testing.T) {
	cfg := rotatorConf(platformYouTube, false)
	stageClipData(t, clipVars, time.Now().Add(-locationDataTTL-time.Minute))

	for i := 0; i < 2000; i++ {
		if got := leftRotator(cfg).content(); strings.Contains(got, "$") || strings.Contains(got, "Moab") {
			t.Fatalf("stale data leaked into the left corner: %q", got)
		}
		if got := rightRotator(cfg).content(); strings.Contains(got, "$") || strings.Contains(got, "2018") {
			t.Fatalf("stale data leaked into the right corner: %q", got)
		}
	}
}

// An authored line — the console-edited kind, in either pool on any platform —
// resolves the same variables the built-in live lines do.
func TestAuthoredVariableLineRendersOnAnyPlatform(t *testing.T) {
	stageClipData(t, clipVars, time.Now())

	l := leftRotator(rotatorConf(platformTwitch, true))
	l.setCopy(rot.Corner{Messages: []rot.Message{{Text: "$weather in $state, sunset $sunset"}}}, "")

	for i := 0; i < 200; i++ {
		if got := l.content(); got != "Clear sky, 88°F in Utah, sunset 8:42 PM" {
			t.Fatalf("content() = %q, want the substituted line", got)
		}
	}
}

// A corner whose only line needs data that hasn't arrived shows nothing rather
// than a literal token.
func TestUnresolvedAuthoredLineRendersNothing(t *testing.T) {
	l := leftRotator(rotatorConf(platformTwitch, true))
	l.setCopy(rot.Corner{Messages: []rot.Message{{Text: "$weather right now"}}}, "")

	if got := l.content(); got != "" {
		t.Errorf("content() = %q, want empty with no clip data", got)
	}
}

// The rare line takes variables too, and skips its roll rather than firing on a
// line it can't render — a 1-in-10000 easter egg is not worth spending on a bare
// token.
func TestRareLineSkipsWhenUnresolved(t *testing.T) {
	l := leftRotator(rotatorConf(platformTwitch, true))
	l.setCopy(rot.Corner{Messages: []rot.Message{{Text: "static"}}}, "rare in $state!")

	for i := 0; i < 2000; i++ {
		if got := l.content(); got != "static" {
			t.Fatalf("content() = %q, want only the static line with no clip data", got)
		}
	}
}

// A named value is eligible until its own TTL runs out, merges with the clip
// data, and an empty value withdraws it at once.
func TestRotatorVarsMergeNamedValuesUntilTheyExpire(t *testing.T) {
	now := time.Now()
	stageClipData(t, clipVars, now)
	t.Cleanup(func() { liveVars.set("miles_leader", "", 0, now) })

	liveVars.set("miles_leader", "dana", 15*time.Minute, now)
	got := rotatorVars(now.Add(time.Minute))
	if got["miles_leader"] != "dana" || got["location"] != "Moab, Utah" {
		t.Errorf("fresh vars = %v, want the leader beside the clip data", got)
	}
	// Past the clip TTL but inside the leader's: each expires on its own clock.
	got = rotatorVars(now.Add(10 * time.Minute))
	if got["miles_leader"] != "dana" || got["location"] != "" {
		t.Errorf("vars at +10m = %v, want the leader alone", got)
	}
	if got = rotatorVars(now.Add(15 * time.Minute)); got["miles_leader"] != "" {
		t.Errorf("vars at the TTL = %v, want the leader gone", got)
	}

	liveVars.set("miles_leader", "dana", 15*time.Minute, now)
	liveVars.set("miles_leader", "", 15*time.Minute, now)
	if got = rotatorVars(now); got["miles_leader"] != "" {
		t.Errorf("after an empty value = %v, want the leader withdrawn", got)
	}
}

// The left corner shows the newcomer explainer only while tripbot publishes
// $new_here, with or without a bot; the right corner never carries it.
func TestLeftRotatorExplainsWhileNewHereIsPublished(t *testing.T) {
	const line = "👋 New here?"
	now := time.Now()
	t.Cleanup(func() { liveVars.set("new_here", "", 0, now) })

	for _, platform := range []string{platformTwitch, platformYouTube} {
		cfg := rotatorConf(platform, platform == platformTwitch)
		if poolHasText(currentPool(rightRotator(cfg)), newHereLine.Text) {
			t.Errorf("%s: right pool carries the newcomer line", cfg.Platform)
		}
		left := leftRotator(cfg)
		liveVars.set("new_here", "", 0, now)
		for range 500 {
			if got := left.content(); got == "" || strings.Contains(got, "new_here") {
				t.Fatalf("%s: unpublished, left corner showed %q", cfg.Platform, got)
			}
		}
		liveVars.set("new_here", line, time.Minute, now)
		saw := false
		for i := 0; i < 4000 && !saw; i++ {
			saw = left.content() == line
		}
		if !saw {
			t.Errorf("%s: published, left corner never showed the line", cfg.Platform)
		}
	}
}
