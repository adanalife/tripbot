package onscreensServer

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/helpers"
	oe "github.com/adanalife/tripbot/pkg/onscreens-events"
	"github.com/nats-io/nats.go"
)

// stateflagPNGs holds one flag per state, named by lowercase two-letter
// abbreviation (assets/stateflags/README.txt has the source).
//
//go:embed assets/stateflags/*.png
var stateflagPNGs embed.FS

// stateflagShowFor is how long a stateflag.show keeps the flag up.
var stateflagShowFor = 10 * time.Second

// showStateflag puts state's flag up for dur. state is a full name or a
// two-letter abbreviation; one with no flag (a territory, a typo) shows
// nothing and leaves whatever is up alone.
func (s *Server) showStateflag(state string, dur time.Duration) {
	abbrev := strings.ToLower(helpers.StateToStateAbbrev(state))
	if abbrev == "" {
		abbrev = strings.ToLower(strings.TrimSpace(state))
	}
	if _, err := fs.Stat(stateflagPNGs, "assets/stateflags/"+abbrev+".png"); err != nil {
		slog.Warn("stateflag: no flag for state", "state", state)
		return
	}
	s.Stateflag.ShowFor(abbrev, dur)
}

func (s *Server) handleStateflagShow(m *nats.Msg) {
	var ev oe.StateflagShow
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		slog.Error("nats: decode stateflag.show", "err", err, "subject", m.Subject)
		return
	}
	s.showStateflag(ev.State, stateflagShowFor)
}
