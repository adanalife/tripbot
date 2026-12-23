package chatbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/hako/durafmt"

	"github.com/adanalife/tripbot/pkg/feature"
	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/adanalife/tripbot/pkg/users"
)

// timewarpCreditFlagKey gates the on-overlay username credit (the chatter who
// triggered !timewarp or a correct !guess). Defaults off — the flag row is
// seeded FALSE per platform; flip it on per env / platform once the credit is
// verified on stream. The warp itself always runs; only the credit is gated.
const timewarpCreditFlagKey = "chatbot.timewarp_credit"

// timewarpNoBackgroundFlagKey strips the warp overlay's opaque cover, leaving
// the wordmark and speed-lines over the live video. Named for the removal so
// an unknown key (which evaluates false) keeps the cover — it masks the video
// gap the playhead jump causes, so losing it by accident is visible on stream.
const timewarpNoBackgroundFlagKey = "chatbot.timewarp_no_background"

// timewarpS2SneakFlagKey arms the season-2 sneak: with it on, s2SneakChance of
// viewer !timewarps land in the s2 corpus instead of the rotation, and playout
// plays that block to its end before coming home. Only the !timewarp command
// rolls — a !guess win or a gift warp is a reward, not a surprise. Global
// default only, like the no-background flag: it is the stream's behavior, not
// a per-chatter permission. Unknown or off keeps every warp in the rotation.
const timewarpS2SneakFlagKey = "chatbot.timewarp_s2_sneak"

// s2SneakChance is the share of armed !timewarps that sneak into season 2.
const s2SneakChance = 0.05

// s2Corpus is playout's name for the season-2 real-time corpus.
const s2Corpus = "s2"

// lastTimewarp is when the playhead last jumped. It rate-limits the time-skip
// commands (!timewarp, !skip, !back, !find), and a jump also lifts every
// viewer's guess cooldown and restarts the warmer/colder baseline.
// Atomic because the NATS find subscriber writes it off the chat goroutine.
var lastTimewarp atomic.Pointer[time.Time]

// lastTimewarpTime is when the playhead last jumped; zero before the first jump.
func lastTimewarpTime() time.Time {
	if t := lastTimewarp.Load(); t != nil {
		return *t
	}
	return time.Time{}
}

func setLastTimewarpTime(t time.Time) { lastTimewarp.Store(&t) }

// warpCooldown is the shortest gap between two playhead jumps from chat:
// about as long as the warp overlay stays up. Playout lands a jump in
// milliseconds, so the overlay, not playback, is what a faster jump would
// trample.
const warpCooldown = 5 * time.Second

// warpCoolingDown reports whether the playhead jumped less than warpCooldown
// ago, telling the viewer to wait when it did. The broadcaster is exempt.
func (a *App) warpCoolingDown(ctx context.Context, user *users.User) bool {
	if user.Broadcaster || time.Since(lastTimewarpTime()) >= warpCooldown {
		return false
	}
	a.Reply(ctx, "Still warping! Try again in a few seconds.")
	return true
}

// runningOnDarwin gates every command that hands the playhead to playout.
// Playout runs beside the stream on Linux; on a Mac dev box there is nothing
// to hand off to, so those commands answer with an apology instead. It is a
// var rather than a direct helpers.RunningOnDarwin() call so tests can drive
// the enabled path on any host — a Mac otherwise skips them entirely.
var runningOnDarwin = helpers.RunningOnDarwin

// timewarpCoverDelay is how long we wait after triggering the full-screen warp
// overlay before actually jumping the playhead. The overlay is driven by a
// browser source that polls for state, so it needs a beat to bring the opaque
// cover up; the jump is a hard cut that makes OBS clear the dashcam layer, and
// the cover has to be in place to mask that gap.
var timewarpCoverDelay = 800 * time.Millisecond

// showTimewarpOverlay brings up the full-screen warp overlay that masks a
// playhead jump: it resolves the (feature-flagged) username credit, triggers
// the overlay, then waits for the browser source to render the opaque cover
// before the caller hard-cuts.
// Shared by !timewarp/!guess (random jump) and !find (targeted jump).
func (a *App) showTimewarpOverlay(ctx context.Context, username string) {
	// The on-overlay username credit is feature-flagged (per platform); the
	// warp always runs, only the credit line is gated. An empty credit means
	// the overlay shows no @-line.
	credit := username
	if credit != "" && a.emergency(ctx, noNamesFlagKey) {
		credit = ""
	}
	if credit != "" && !a.Flags.Bool(ctx, timewarpCreditFlagKey, feature.EvalContext{
		Username: username,
		Channel:  a.Cfg.ChannelName,
		Env:      a.Cfg.Environment,
	}) {
		credit = ""
	}

	// bring up the full-screen warp overlay, then give the browser source a
	// beat to render the opaque cover before we hard-cut
	// Evaluated without Username/Roles on purpose. This flag is how the
	// overlay looks, not what a given chatter may do, so it's global-default
	// only — and the console publishes the same warp command with its own read
	// of the flag, where only the global default is visible (it has no DB, and
	// tripbot's /api/flags write surface flips nothing else). A bare context
	// keeps both triggers computing the same answer from the same row.
	noBackground := a.Flags.Bool(ctx, timewarpNoBackgroundFlagKey, feature.EvalContext{
		Env: a.Cfg.Environment,
	})

	a.Onscreens.ShowTimewarp(ctx, credit, noBackground)
	time.Sleep(timewarpCoverDelay)
}

// timewarp jumps the playhead to a random video in the loop. username is the
// chatter who triggered it — surfaced as a credit line on the warp overlay
// (empty for callers with no attributable user). source names the trigger for
// the timewarp event (the events.WarpSource* constants).
func (a *App) timewarp(ctx context.Context, username, source string) {
	a.timewarpRolled(ctx, username, source, rand.Float64())
}

// timewarpRolled is timewarp with its sneak roll supplied: roll in [0, 1)
// sneaks into season 2 when it falls under s2SneakChance, the flag is on, and
// a viewer's !timewarp triggered it.
func (a *App) timewarpRolled(ctx context.Context, username, source string, roll float64) {
	a.showTimewarpOverlay(ctx, username)

	// capture the departing clip and playhead before the jump; the timewarp
	// event pairs them with wherever the warp lands.
	from := a.Video.Current()
	fromSecs := a.Video.CurrentProgress().Seconds()

	// shuffle to a new video — or, rarely, sneak into season 2
	corpus := ""
	if source == events.WarpSourceCommand && roll < s2SneakChance &&
		a.Flags.Bool(ctx, timewarpS2SneakFlagKey, feature.EvalContext{Env: a.Cfg.Environment}) {
		corpus = s2Corpus
		slog.InfoContext(ctx, "timewarp sneaks into season 2", "username", username)
	}
	err := a.Playout.PlayRandom(ctx, corpus)
	if err != nil {
		slog.ErrorContext(ctx, "error from Playout client", "err", err)
	}
	// update the currently-playing video
	to := a.Video.GetCurrentlyPlaying(ctx)
	// update our record of last time it ran
	setLastTimewarpTime(time.Now())

	a.recordTimewarp(ctx, events.Warp{
		Username:  username,
		Source:    source,
		VideoID:   from.ID,
		TsSec:     &fromSecs,
		ToVideoID: to.ID,
	})
}

// recordTimewarp writes a timewarp event. Best-effort: the warp already
// happened, so a failed insert is logged and dropped rather than surfaced.
func (a *App) recordTimewarp(ctx context.Context, w events.Warp) {
	if a.Events == nil {
		return
	}
	if err := a.Events.Timewarp(ctx, w); err != nil {
		slog.ErrorContext(ctx, "error recording timewarp", "err", err,
			"source", w.Source)
	}
}

func (a *App) timewarpCmd(ctx context.Context, user *users.User, _ []string) {
	slog.InfoContext(ctx, "ran !timewarp", "username", user.Username)

	// exit early if we're on OS X
	if runningOnDarwin() {
		a.Reply(ctx, "Sorry, timewarp isn't available right now")
		return
	}

	// rate-limit the number of times this can run
	if a.warpCoolingDown(ctx, user) {
		return
	}

	// only say this if the caller is not me
	if !user.Broadcaster {
		a.Reply(ctx, "Here we go...!")
	}

	// do the timewarp, crediting the caller on the overlay
	a.timewarp(ctx, user.Username, events.WarpSourceCommand)
}

func (a *App) jumpCmd(ctx context.Context, user *users.User, params []string) {
	var err error
	slog.InfoContext(ctx, "ran !jump", "username", user.Username)

	// exit early if we're on OS X
	if runningOnDarwin() {
		a.Reply(ctx, "Sorry, jump isn't available right now")
		return
	}

	// rate-limit the number of times this can run
	if a.warpCoolingDown(ctx, user) {
		return
	}

	// exit if the user gave no args
	if len(params) == 0 {
		a.Reply(ctx, "Usage: !jump [state]")
		return
	}

	// skip to a video from the given state, sanitizing the input first
	state := helpers.NormalizeStateInput(strings.Join(params, " "))
	// the longest state and territory names run four words
	// ("Federated States of Micronesia")
	if state == "" || len(strings.Fields(state)) > 4 {
		a.Reply(ctx, "Usage: !jump [state]")
		return
	}
	titlecaseState := helpers.TitlecaseState(state)
	// a word that names no state or territory gets told so, rather than the
	// no-footage reply that reads as a state we haven't driven yet
	if helpers.StateAbbrevToState(state) == "" && helpers.StateToStateAbbrev(state) == "" {
		// named generically: the words are the viewer's, not a state
		a.Reply(ctx, "That isn't a state! Usage: !jump [state]")
		return
	}
	randomVid, err := a.Video.FindRandomByState(ctx, state)
	// check to see if we even have footage for this state
	if errors.Is(err, terrors.ErrNoFootageForState) {
		msg := fmt.Sprintf("No footage for %s... yet! ;)", titlecaseState)
		a.Reply(ctx, msg)
		return
	}
	// check to see if there was an error finding a candidate video
	if err != nil {
		slog.ErrorContext(ctx, "error from finding random video for state", "err", err)
		a.Reply(ctx, "Usage: !jump [state]")
		return
	}
	// read the departing clip before the handoff, so we can tell chat we're
	// staying in the same state rather than arriving somewhere new
	sameState := randomVid.State != "" &&
		strings.EqualFold(a.Video.Current().State, randomVid.State)
	// tell Playout to play it
	err = a.Playout.PlayFileInPlaylist(ctx, randomVid.File())
	if err != nil {
		slog.ErrorContext(ctx, "error from Playout client", "err", err)
		a.Reply(ctx, "Usage: !jump [state]")
		return
	}
	if sameState {
		a.Reply(ctx, fmt.Sprintf("Jumping elsewhere in %s...!", titlecaseState))
	} else {
		a.Reply(ctx, fmt.Sprintf("Jumping to %s...!", titlecaseState))
	}
	// update the currently-playing video
	a.Video.GetCurrentlyPlaying(ctx)
	// the viewer named the state themselves, so everyone in chat knows it
	a.noteReveal(user, "jump", randomVid.State)
	// update our record of last time it ran
	setLastTimewarpTime(time.Now())
}

// daytimeCmd skips the stream ahead to the next morning's daylight footage —
// the fix for a dusk/night stretch that isn't fun to watch and whose length
// isn't obvious. It finds the first daytime clip filmed on a later day than
// what's playing (FindNextDaytime) and jumps the playlist there, the same
// handoff as !jump. Shares the playback rate-limiter with the other jumps.
func (a *App) daytimeCmd(ctx context.Context, user *users.User, _ []string) {
	slog.InfoContext(ctx, "ran !daytime", "username", user.Username)

	// exit early if we're on OS X
	if runningOnDarwin() {
		a.Reply(ctx, "Sorry, daytime isn't available right now")
		return
	}

	// rate-limit the number of times this can run
	if a.warpCoolingDown(ctx, user) {
		return
	}

	target, err := a.Video.FindNextDaytime(ctx, a.Video.Current())
	if errors.Is(err, terrors.ErrNoDaytimeFound) {
		a.Reply(ctx, "I couldn't find any daytime footage ahead — enjoy the night! 🌙")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "error finding next daytime video", "err", err)
		a.Reply(ctx, "Sorry, I couldn't skip to daytime right now")
		return
	}

	// tell Playout to play it
	if err := a.Playout.PlayFileInPlaylist(ctx, target.File()); err != nil {
		slog.ErrorContext(ctx, "error from Playout client", "err", err)
		a.Reply(ctx, "Sorry, I couldn't skip to daytime right now")
		return
	}
	a.Reply(ctx, "☀️ Fast-forwarding to the next morning...")
	// update the currently-playing video
	a.Video.GetCurrentlyPlaying(ctx)
	// update our record of last time it ran
	setLastTimewarpTime(time.Now())
}

// parseSeekSpan turns a !skip/!back argument into a footage duration.
// Accepts Go duration forms ("10m", "1h30m", "90s") and bare numbers, which
// mean minutes ("!skip 10" moves ten minutes). The sign comes back as given —
// "!skip -10m" is a rewind. Any timescale is fine — the player wraps moves
// longer than the corpus modulo its total length; only spans that overflow
// a time.Duration are rejected.
func parseSeekSpan(arg string) (time.Duration, error) {
	// time.ParseDuration only accepts lowercase unit suffixes, so "1H30M" has
	// to be folded before it parses.
	arg = strings.ToLower(arg)
	if n, err := strconv.Atoi(arg); err == nil {
		const maxMinutes = math.MaxInt64 / int64(time.Minute)
		if int64(n) > maxMinutes || int64(n) < -maxMinutes {
			return 0, fmt.Errorf("span overflows: %d minutes", n)
		}
		return time.Duration(n) * time.Minute, nil
	}
	return time.ParseDuration(arg)
}

func (a *App) skipCmd(ctx context.Context, user *users.User, params []string) {
	a.seekCmd(ctx, user, params, "!skip", 1)
}

func (a *App) backCmd(ctx context.Context, user *users.User, params []string) {
	a.seekCmd(ctx, user, params, "!back", -1)
}

// seekCmd is the shared !skip/!back handler; dir is +1 for !skip, -1 for
// !back. Without an argument it hops one whole clip in dir's direction. With
// one it moves the playhead by that span of footage ("!skip 10m",
// "!back 1h30m", bare numbers meaning minutes), crossing clip boundaries as
// needed and wrapping moves longer than the corpus modulo its total length.
// A negative span flips direction, so "!skip -10m" rewinds.
func (a *App) seekCmd(ctx context.Context, user *users.User, params []string, name string, dir int) {
	slog.InfoContext(ctx, "ran "+name, "username", user.Username)

	// exit early if we're on OS X
	if runningOnDarwin() {
		a.Reply(ctx, fmt.Sprintf("Sorry, %s isn't available right now", strings.TrimPrefix(name, "!")))
		return
	}

	// rate-limit the number of times this can run
	if a.warpCoolingDown(ctx, user) {
		return
	}

	if len(params) == 0 {
		// no argument: hop a single clip
		var err error
		if dir >= 0 {
			err = a.Playout.Skip(ctx, 1)
		} else {
			err = a.Playout.Back(ctx, 1)
		}
		if err != nil {
			slog.ErrorContext(ctx, "error from Playout client", "err", err)
		}
	} else {
		// joining params lets "!skip 1h 30m" read as one span
		span, err := parseSeekSpan(strings.Join(params, ""))
		if err != nil || span == 0 {
			a.Reply(ctx, fmt.Sprintf("Usage: %s [time, like 10m or 1h30m]", name))
			return
		}
		span *= time.Duration(dir)
		if err := a.Playout.Seek(ctx, span); err != nil {
			slog.ErrorContext(ctx, "error from Playout client", "err", err)
		}
		// same reply formatting as !followage: two largest units
		if span > 0 {
			a.Reply(ctx, fmt.Sprintf("⏩ Skipping ahead %s", durafmt.Parse(span).LimitFirstN(2)))
		} else {
			a.Reply(ctx, fmt.Sprintf("⏪ Going back %s", durafmt.Parse(-span).LimitFirstN(2)))
		}
	}

	// update the currently-playing video
	a.Video.GetCurrentlyPlaying(ctx)
	// update our record of last time it ran
	setLastTimewarpTime(time.Now())
}
