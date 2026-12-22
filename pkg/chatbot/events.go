package chatbot

import (
	"context"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/events"
)

// Events records viewer-lifecycle events to the append-only events table —
// the durable history behind "when was this viewer subscribed" and "where did
// these miles come from". Tests inject a fake; production uses realEvents.
//
// The table is append-only by design, so a recorded event is never revised —
// nothing updates or deletes a row. The writers return their error rather than
// logging: a lost event is a hole in that history, and the caller is the one
// that knows whether it can say so in chat. The reads at the bottom answer
// from that same history, and swallow their errors instead: a command asking
// what a viewer has done can fall back on "nothing yet".
type Events interface {
	// Follow records that a viewer followed the channel — the rows behind
	// any "followers gained" count. Follow and Subscribe both carry the clip
	// on screen when the notice arrived.
	Follow(ctx context.Context, username string, airing events.Airing) error
	Subscribe(ctx context.Context, username string, airing events.Airing) error
	Unsubscribe(ctx context.Context, username string) error
	// Raided records an incoming raid landing on the airing clip — the
	// confounder any per-clip audience metric has to control for, since the
	// raiders arrive on whatever happens to be on screen.
	Raided(ctx context.Context, r events.Raid) error
	// Correction records a manual miles adjustment (delta may be negative),
	// which is what makes a hand-corrected total auditable afterwards.
	Correction(ctx context.Context, username string, delta float64) error
	// GuessSubmitted records an answerable !guess, right or wrong — the raw
	// material for guess accuracy and per-footage difficulty.
	GuessSubmitted(ctx context.Context, g events.GuessSubmission) error
	// Timewarp records a playhead warp to a random clip: who triggered it,
	// how, and the clips it left and landed on.
	Timewarp(ctx context.Context, w events.Warp) error
	// CommandRefused records a command the bot declined to run. Unlike the
	// viewer-lifecycle writers above, a refusal is the only record that the
	// attempt happened at all — nothing else in the system remembers a command
	// that didn't run.
	CommandRefused(ctx context.Context, r events.CommandRefusal) error
	// CommandRan records a command that dispatched and ran. Paired with
	// CommandRefused, every command attempt lands in exactly one of the two
	// kinds — the split any refusal rate or usage rollup is computed over.
	CommandRan(ctx context.Context, r events.CommandRun) error
	// ChatLine appends one line of chat — a viewer's or the bot's own — to the
	// chat log, stamped with the clip on screen when it was said.
	ChatLine(ctx context.Context, l events.ChatLine) error

	// GuessRecord reads back a viewer's answerable-!guess history as
	// (total, correct) — the two numbers a batting average is the ratio of.
	GuessRecord(ctx context.Context, platform, username string) (int64, int64)
}

// realEvents is the production Events adapter, holding only the config
// pkg/events needs; the DB handle is its.
type realEvents struct {
	cfg *c.TripbotConfig
}

func (r realEvents) Follow(ctx context.Context, username string, airing events.Airing) error {
	return events.Follow(ctx, r.cfg, username, airing)
}

func (r realEvents) Subscribe(ctx context.Context, username string, airing events.Airing) error {
	return events.Subscribe(ctx, r.cfg, username, airing)
}

func (r realEvents) Unsubscribe(ctx context.Context, username string) error {
	return events.Unsubscribe(ctx, r.cfg, username)
}

func (r realEvents) Raided(ctx context.Context, raid events.Raid) error {
	return events.Raided(ctx, r.cfg, raid)
}

func (r realEvents) Correction(ctx context.Context, username string, delta float64) error {
	return events.Correction(ctx, r.cfg, username, delta)
}

func (r realEvents) GuessSubmitted(ctx context.Context, g events.GuessSubmission) error {
	return events.GuessSubmitted(ctx, r.cfg, g)
}

func (r realEvents) Timewarp(ctx context.Context, w events.Warp) error {
	return events.Timewarp(ctx, r.cfg, w)
}

func (r realEvents) CommandRefused(ctx context.Context, ref events.CommandRefusal) error {
	return events.CommandRefused(ctx, r.cfg, ref)
}

func (r realEvents) CommandRan(ctx context.Context, run events.CommandRun) error {
	return events.CommandRan(ctx, r.cfg, run)
}

func (r realEvents) ChatLine(ctx context.Context, l events.ChatLine) error {
	return events.RecordChat(ctx, r.cfg, l)
}

func (r realEvents) GuessRecord(ctx context.Context, platform, username string) (int64, int64) {
	return events.GuessRecord(ctx, platform, username)
}
