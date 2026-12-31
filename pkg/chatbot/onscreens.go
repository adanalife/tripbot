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

const discordInviteURL = "https://discord.gg/hKvNgZrk52"

// The newcomer copy. The overlay line has to fit the left corner on one line
// (rot.BudgetFor), so it carries no links; chat carries those.
const (
	newHereOverlay = "👋 New here? A 2018 road trip, replaying 24/7"
	newHereChat    = "👋 New here? This is dashcam footage from a year on the road around the US in 2018, replaying 24/7. Come say hi on Discord: " + discordInviteURL
	// newHereGuessHint follows newHereChat where !guess is a command.
	newHereGuessHint = " — and type !guess with a state to play along."
)

// newHereTTL outlives three of PublishNewHere's one-minute ticks: a missed
// publish doesn't blink the line, and a dead bot stops explaining within
// minutes.
const newHereTTL = 3 * time.Minute

// PublishNewHere is the periodic job behind the overlay's $new_here line. The
// line shows while the new-here switch is on; off publishes an empty value,
// which withdraws it at once.
func (a *App) PublishNewHere(ctx context.Context) {
	line := ""
	if a.emergency(ctx, newHereFlagKey) {
		line = newHereOverlay
	}
	a.Onscreens.SetRotatorVar(ctx, "new_here", line, newHereTTL)
}

// SayNewHere is the periodic chat half of the new-here switch: the explainer
// with its links, as a background line a busy send queue may drop.
func (a *App) SayNewHere(ctx context.Context) {
	if !a.emergency(ctx, newHereFlagKey) {
		return
	}
	msg := newHereChat
	if a.Platform == platformTwitch {
		msg += newHereGuessHint
	}
	a.sayBackground(msg)
}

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
