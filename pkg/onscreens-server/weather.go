package onscreensServer

import (
	"fmt"
	"html"
	"strings"
	"time"

	rot "github.com/adanalife/tripbot/pkg/rotator"
	"github.com/adanalife/tripbot/pkg/weather"
)

// The weather overlay takes a turn rather than sitting on screen: it shows for
// weatherShowFor at the top of every weatherEvery of wall-clock time, so every
// platform's onscreens pod shows it in the same window without sharing state.
var (
	weatherEvery   = 5 * time.Minute
	weatherShowFor = 30 * time.Second
)

// weatherOnTurn reports whether the weather overlay may show at now: inside its
// scheduled window, or inside a turn a !weather opened.
func (s *Server) weatherOnTurn(now time.Time) bool {
	return now.Sub(now.Truncate(weatherEvery)) < weatherShowFor || now.UnixNano() < s.weatherUntil.Load()
}

// showWeatherUntil opens a !weather turn that lasts until t.
func (s *Server) showWeatherUntil(t time.Time) { s.weatherUntil.Store(t.UnixNano()) }

// weatherView renders the clip's conditions as the weather overlay: the
// condition's icon beside the temperature, from the location feed's cached
// "Partly cloudy, 71°F". Hidden while there is no fresh reading, which is also
// what a clip with no GPS fix or a stopped feed leaves behind. A description
// without an icon shows whole, as text. Hidden too when it isn't onTurn.
func weatherView(vars rot.Vars, onTurn bool) onscreenView {
	desc := vars["weather"]
	if desc == "" || !onTurn {
		return onscreenView{}
	}
	icon := weather.Icon(desc)
	_, temp, found := strings.Cut(desc, ", ")
	if icon == "" || !found {
		return onscreenView{Content: html.EscapeString(desc), IsShowing: true}
	}
	return onscreenView{
		Content:   fmt.Sprintf(`<span class="wx-icon">%s</span> %s`, icon, html.EscapeString(temp)),
		IsShowing: true,
	}
}
