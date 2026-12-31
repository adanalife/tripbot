package chatbot

import (
	"context"
	"time"

	onscreensClient "github.com/adanalife/tripbot/pkg/onscreens-client"
)

// Onscreens is the subset of the onscreens-client surface that chatbot
// commands depend on. Tests inject a fake; production uses the
// realOnscreens adapter wired in New().
type Onscreens interface {
	ShowLeaderboard(ctx context.Context, title string, leaderboard [][]string) error
	HideMiddleText(ctx context.Context) error
	ShowMiddleText(ctx context.Context, msg string) error
	ShowTimewarp(ctx context.Context, username string, noBackground bool) error
	MarkTimewarp(ctx context.Context, direction string) error
	ShowReply(ctx context.Context, username, msg string) error
	ShowWeather(ctx context.Context) error
	ShowStateflag(ctx context.Context, state string) error
	SetRotatorVar(ctx context.Context, name, value string, ttl time.Duration) error
}

// showNamedBoard puts a leaderboard of viewer names on the overlay unless the
// no-names switch is on; the command's chat reply lists the board either way.
// The guessr board commands skip it: their rows are wordlist aliases, not
// chosen names. The rotation goes through it whole, guessr picks included.
func (a *App) showNamedBoard(ctx context.Context, title string, rows [][]string) {
	if a.emergency(ctx, noNamesFlagKey) {
		return
	}
	a.Onscreens.ShowLeaderboard(ctx, title, rows)
}

// realOnscreens delegates to a constructed *onscreensClient.Client. The
// concrete Client instance is owned by the App (wired up in New()),
// not read off a package-level global in pkg/onscreens-client.
//
// The NATS mirror lives in the client itself now (it talks to NATS + HTTP
// for every command), so this adapter is a thin pass-through.
type realOnscreens struct {
	c *onscreensClient.Client
}

func (r realOnscreens) ShowLeaderboard(ctx context.Context, title string, lb [][]string) error {
	return r.c.ShowLeaderboard(ctx, title, lb)
}
func (r realOnscreens) HideMiddleText(ctx context.Context) error {
	return r.c.HideMiddleText(ctx)
}
func (r realOnscreens) ShowMiddleText(ctx context.Context, msg string) error {
	return r.c.ShowMiddleText(ctx, msg)
}
func (r realOnscreens) ShowTimewarp(ctx context.Context, username string, noBackground bool) error {
	return r.c.ShowTimewarp(ctx, username, noBackground)
}
func (r realOnscreens) MarkTimewarp(ctx context.Context, direction string) error {
	return r.c.MarkTimewarp(ctx, direction)
}
func (r realOnscreens) ShowReply(ctx context.Context, username, msg string) error {
	return r.c.ShowReply(ctx, username, msg)
}
func (r realOnscreens) ShowWeather(ctx context.Context) error {
	return r.c.ShowWeather(ctx)
}
func (r realOnscreens) ShowStateflag(ctx context.Context, state string) error {
	return r.c.ShowStateflag(ctx, state)
}
func (r realOnscreens) SetRotatorVar(ctx context.Context, name, value string, ttl time.Duration) error {
	return r.c.SetRotatorVar(ctx, name, value, ttl)
}

// milesLeaderTTL outlives three of the job's five-minute ticks, so one missed
// publish doesn't drop the line and a dead bot stops naming a leader within the
// quarter hour.
const milesLeaderTTL = 15 * time.Minute

// PublishMilesLeader is the periodic job behind the rotators' $miles_leader: it
// publishes whoever tops this month's miles board. An empty board, or the
// no-names switch, publishes an empty value instead — which withdraws the name
// at once rather than leaving it on screen until it expires.
func (a *App) PublishMilesLeader(ctx context.Context) {
	leader := ""
	if !a.emergency(ctx, noNamesFlagKey) {
		if rows := a.Scoreboards.TopMiles(ctx, 1); len(rows) > 0 && len(rows[0]) > 0 {
			leader = rows[0][0]
		}
	}
	a.Onscreens.SetRotatorVar(ctx, "miles_leader", leader, milesLeaderTTL)
}
