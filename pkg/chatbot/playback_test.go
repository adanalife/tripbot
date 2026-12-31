package chatbot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/video"
)

// These tests cover the four playback commands that refresh pkg/video state
// after telling playout to change tracks. Before App.Video was injectable,
// the refresh was an unobserved package-level call into video.GetCurrentlyPlaying
// (which in turn hit playout over HTTP). Now we can assert it fires.
//
// The *Cmd handlers early-return on Darwin, so each test calls enablePlayback
// to take the enabled path regardless of host OS.

// enablePlayback forces the playback commands' host check to report Linux, so
// the assertions below see the recording fakes get called on a Mac dev box as
// well as in CI.
func enablePlayback(t *testing.T) {
	t.Helper()
	prev := runningOnDarwin
	runningOnDarwin = func() bool { return false }
	t.Cleanup(func() { runningOnDarwin = prev })
}

// runAsAdmin runs fn with lastTimewarpTime cleared so rate limiting is not a
// concern, restoring it afterwards. Chat output goes to the App's Chat fake
// (noopChat by default).
func runAsAdmin(t *testing.T, fn func()) {
	t.Helper()
	prevWarp := lastTimewarpTime()
	setLastTimewarpTime(time.Time{})
	t.Cleanup(func() { setLastTimewarpTime(prevWarp) })
	fn()
}

// --- the season-2 sneak ---

// Only a viewer's !timewarp, with the flag on and the roll under the chance,
// sneaks into s2; every other combination keeps the warp in the rotation.
func TestTimewarp_S2SneakNeedsCommandFlagAndRoll(t *testing.T) {
	prevDelay := timewarpCoverDelay
	timewarpCoverDelay = 0
	t.Cleanup(func() { timewarpCoverDelay = prevDelay })

	cases := []struct {
		name   string
		source string
		flag   bool
		roll   float64
		want   string
	}{
		{"command, armed, lucky roll", events.WarpSourceCommand, true, 0.01, `PlayRandom("s2")`},
		{"roll at the chance is not under it", events.WarpSourceCommand, true, s2SneakChance, "PlayRandom()"},
		{"command, armed, ordinary roll", events.WarpSourceCommand, true, 0.5, "PlayRandom()"},
		{"flag off", events.WarpSourceCommand, false, 0.01, "PlayRandom()"},
		{"guess win never sneaks", events.WarpSourceGuess, true, 0.01, "PlayRandom()"},
		{"gift never sneaks", events.WarpSourceGift, true, 0.01, "PlayRandom()"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(video.Video{})
			rec := &recordingPlayout{}
			app.Playout = rec
			app.Onscreens = &recordingOnscreens{}
			app.Video = &recordingVideo{}
			app.Flags = &recordingFlags{Set: map[string]bool{timewarpS2SneakFlagKey: tc.flag}}

			app.timewarpRolled(context.Background(), "viewer", tc.source, tc.roll)

			if len(rec.Calls) != 1 || rec.Calls[0] != tc.want {
				t.Errorf("playout calls = %v, want [%s]", rec.Calls, tc.want)
			}
		})
	}
}

// Inside warpCooldown a viewer's jump is refused with the wait line; past it,
// and for the broadcaster at any time, it goes ahead.
func TestWarpCoolingDown(t *testing.T) {
	prev := lastTimewarpTime()
	t.Cleanup(func() { setLastTimewarpTime(prev) })
	app := newTestApp(video.Video{})
	out, says := captureSay(t, app)
	ctx := context.Background()
	broadcaster := newTestUser("dana")
	broadcaster.Broadcaster = true

	setLastTimewarpTime(time.Now().Add(-warpCooldown / 2))
	if !app.warpCoolingDown(ctx, newTestUser("viewer1")) || !strings.Contains(out(), "Still warping") {
		t.Errorf("viewer inside the cooldown: want a refusal with the wait line, got %q", out())
	}
	if app.warpCoolingDown(ctx, broadcaster) {
		t.Error("broadcaster was held to the cooldown")
	}
	setLastTimewarpTime(time.Now().Add(-warpCooldown))
	if app.warpCoolingDown(ctx, newTestUser("viewer1")) {
		t.Error("viewer still refused once the cooldown has passed")
	}
	if says() != 1 {
		t.Errorf("Say() calls = %d, want only the one refusal", says())
	}
}

// settleWarpClock pins the last timewarp an hour back, past
// warpCooldown, restoring it afterwards — the clock is package state
// another test may have just stamped.
func settleWarpClock(t *testing.T) {
	t.Helper()
	prevWarp := lastTimewarpTime()
	setLastTimewarpTime(time.Now().Add(-time.Hour))
	t.Cleanup(func() { setLastTimewarpTime(prevWarp) })
}

// --- timewarpCmd ---

func TestTimewarpCmd_AdminDrivesPlaybackChain(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recOverlay := &recordingOnscreens{}
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{}
	app.Onscreens = recOverlay
	app.Playout = recPlayout
	app.Video = recVideo
	// Credit flag on → the caller's username rides the overlay call.
	app.Flags = &recordingFlags{Set: map[string]bool{timewarpCreditFlagKey: true}}

	runAsAdmin(t, func() {
		app.timewarpCmd(context.Background(), newAdminUser(), nil)
	})

	// Overlay: ShowTimewarp is the only call, crediting the caller.
	if len(recOverlay.Calls) != 1 || recOverlay.Calls[0] != `ShowTimewarp("test")` {
		t.Errorf("expected one ShowTimewarp overlay call crediting the caller, got %v", recOverlay.Calls)
	}
	// Playout: PlayRandom shuffles to a new video.
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != "PlayRandom()" {
		t.Errorf("expected one PlayRandom Playout call, got %v", recPlayout.Calls)
	}
	// Video: the departing clip and playhead are read for the timewarp event,
	// then GetCurrentlyPlaying refreshes pkg/video state after the shuffle.
	wantVideo := []string{"Current()", "CurrentProgress()", "GetCurrentlyPlaying()"}
	if len(recVideo.Calls) != len(wantVideo) {
		t.Fatalf("expected %d Video calls, got %d: %v", len(wantVideo), len(recVideo.Calls), recVideo.Calls)
	}
	for i, want := range wantVideo {
		if recVideo.Calls[i] != want {
			t.Errorf("Video call %d: want %q, got %q", i, want, recVideo.Calls[i])
		}
	}
}

// With the credit flag off (the default / fresh-deploy state via noopFlags),
// the warp still fires but the overlay gets no username — ShowTimewarp("").
func TestTimewarpCmd_CreditFlagOff_NoUsername(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recOverlay := &recordingOnscreens{}
	app.Onscreens = recOverlay
	app.Playout = &recordingPlayout{}
	app.Video = &recordingVideo{}

	runAsAdmin(t, func() {
		app.timewarpCmd(context.Background(), newAdminUser(), nil)
	})

	if len(recOverlay.Calls) != 1 || recOverlay.Calls[0] != `ShowTimewarp("")` {
		t.Errorf("expected ShowTimewarp with no credit, got %v", recOverlay.Calls)
	}
}

// The no-background flag rides the same overlay call: off (the default) keeps
// the opaque cover, on strips it.
func TestTimewarpCmd_NoBackgroundFlag(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   bool
	}{{"flag off", false}, {"flag on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			enablePlayback(t)
			app := newTestApp(video.Video{})
			recOverlay := &recordingOnscreens{}
			app.Onscreens = recOverlay
			app.Playout = &recordingPlayout{}
			app.Video = &recordingVideo{}
			app.Flags = &recordingFlags{Set: map[string]bool{timewarpNoBackgroundFlagKey: tc.on}}

			runAsAdmin(t, func() {
				app.timewarpCmd(context.Background(), newAdminUser(), nil)
			})

			if recOverlay.NoBackground != tc.on {
				t.Errorf("ShowTimewarp noBackground = %v, want %v", recOverlay.NoBackground, tc.on)
			}
		})
	}
}

// --- skipCmd ---

func TestSkipCmd_AdminDrivesPlaybackChain(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{}
	app.Playout = recPlayout
	app.Video = recVideo

	runAsAdmin(t, func() {
		// No params → n = 1.
		app.skipCmd(context.Background(), newAdminUser(), nil)
	})

	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != "Skip(1)" {
		t.Errorf("expected one Skip(1) Playout call, got %v", recPlayout.Calls)
	}
	if len(recVideo.Calls) != 1 || recVideo.Calls[0] != "GetCurrentlyPlaying()" {
		t.Errorf("expected one GetCurrentlyPlaying call on Video, got %v", recVideo.Calls)
	}
}

// With an argument, !skip/!back move the playhead by a span of footage via
// Seek rather than hopping clips: durations parse as Go durations, bare
// numbers mean minutes, and the sign picks the direction ("!skip -10m"
// rewinds). The chat reply states the span moved.
func TestSkipAndBackCmd_SpansSeekByFootageDuration(t *testing.T) {
	enablePlayback(t)
	cases := []struct {
		name     string
		cmd      string
		params   []string
		wantCall string
		wantSay  string
	}{
		{"skip duration", "skip", []string{"10m"}, "Seek(10m0s)", "⏩ Skipping ahead 10 minutes"},
		{"skip bare number means minutes", "skip", []string{"3"}, "Seek(3m0s)", "⏩ Skipping ahead 3 minutes"},
		{"skip spaced span joins", "skip", []string{"1h", "30m"}, "Seek(1h30m0s)", "⏩ Skipping ahead 1 hour 30 minutes"},
		{"skip negative rewinds", "skip", []string{"-10m"}, "Seek(-10m0s)", "⏪ Going back 10 minutes"},
		{"back duration", "back", []string{"45s"}, "Seek(-45s)", "⏪ Going back 45 seconds"},
		{"back negative fast-forwards", "back", []string{"-2m"}, "Seek(2m0s)", "⏩ Skipping ahead 2 minutes"},
		{"any timescale goes through", "skip", []string{"1000h"}, "Seek(1000h0m0s)", "⏩ Skipping ahead 5 weeks 6 days"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(video.Video{})
			recPlayout := &recordingPlayout{}
			recVideo := &recordingVideo{}
			recIRC := &recordingChat{}
			app.Playout = recPlayout
			app.Video = recVideo
			app.Chat = recIRC

			runAsAdmin(t, func() {
				if tc.cmd == "skip" {
					app.skipCmd(context.Background(), newAdminUser(), tc.params)
				} else {
					app.backCmd(context.Background(), newAdminUser(), tc.params)
				}
			})

			if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != tc.wantCall {
				t.Errorf("expected one %s Playout call, got %v", tc.wantCall, recPlayout.Calls)
			}
			if len(recVideo.Calls) != 1 || recVideo.Calls[0] != "GetCurrentlyPlaying()" {
				t.Errorf("expected one GetCurrentlyPlaying call on Video, got %v", recVideo.Calls)
			}
			if len(recIRC.Says) != 1 || recIRC.Says[0] != tc.wantSay {
				t.Errorf("expected reply %q, got %v", tc.wantSay, recIRC.Says)
			}
		})
	}
}

// Unparseable spans reply with usage without touching playback. Any
// parseable timescale is allowed (the player wraps modulo the corpus), so
// only spans that overflow time.Duration count as unparseable.
func TestSkipCmd_RejectsUnparseableSpans(t *testing.T) {
	enablePlayback(t)
	cases := []struct {
		name    string
		params  []string
		wantSay string
	}{
		{"gibberish", []string{"potato"}, "Usage: !skip [time, like 10m or 1h30m]"},
		{"zero span", []string{"0m"}, "Usage: !skip [time, like 10m or 1h30m]"},
		{"bare minutes overflowing a duration", []string{"99999999999999999"}, "Usage: !skip [time, like 10m or 1h30m]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(video.Video{})
			recPlayout := &recordingPlayout{}
			recVideo := &recordingVideo{}
			recIRC := &recordingChat{}
			app.Playout = recPlayout
			app.Video = recVideo
			app.Chat = recIRC

			runAsAdmin(t, func() {
				app.skipCmd(context.Background(), newAdminUser(), tc.params)
			})

			if len(recPlayout.Calls) != 0 {
				t.Errorf("expected no Playout calls, got %v", recPlayout.Calls)
			}
			if len(recVideo.Calls) != 0 {
				t.Errorf("expected no Video calls, got %v", recVideo.Calls)
			}
			if len(recIRC.Says) != 1 || recIRC.Says[0] != tc.wantSay {
				t.Errorf("expected reply %q, got %v", tc.wantSay, recIRC.Says)
			}
		})
	}
}

// --- backCmd ---

func TestBackCmd_AdminDrivesPlaybackChain(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{}
	app.Playout = recPlayout
	app.Video = recVideo

	runAsAdmin(t, func() {
		app.backCmd(context.Background(), newAdminUser(), nil)
	})

	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != "Back(1)" {
		t.Errorf("expected one Back(1) Playout call, got %v", recPlayout.Calls)
	}
	if len(recVideo.Calls) != 1 || recVideo.Calls[0] != "GetCurrentlyPlaying()" {
		t.Errorf("expected one GetCurrentlyPlaying call on Video, got %v", recVideo.Calls)
	}
}

// --- guessCmd (correct guess re-exercise) ---
//
// The correct-guess path in commands.go calls a.timewarp() internally, which
// now goes through a.Video.GetCurrentlyPlaying() instead of the package-level
// call. Re-asserting here makes the Video injection a first-class concern of
// the correct-guess chain rather than just a side effect.

func TestGuessCmd_CorrectGuess_RefreshesVideoAfterTimewarp(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	recVideo := &recordingVideo{Vid: vid}
	app.Video = recVideo

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Colorado"})

	// guessCmd first resolves where the stream is (PlayheadLocation), reads
	// the airing clip for the guess_submitted event, then the correct-guess
	// path runs a.timewarp(), which reads the departing clip for the timewarp
	// event and refreshes via GetCurrentlyPlaying.
	wantCalls := []string{
		"PlayheadLocation()",
		"Current()", "CurrentProgress()", // guess_submitted airing stamp
		"Current()", "CurrentProgress()", // timewarp departing clip
		"GetCurrentlyPlaying()",
	}
	if len(recVideo.Calls) != len(wantCalls) {
		t.Fatalf("expected %d Video calls, got %d: %v", len(wantCalls), len(recVideo.Calls), recVideo.Calls)
	}
	for i, want := range wantCalls {
		if recVideo.Calls[i] != want {
			t.Errorf("Video call %d: want %q, got %q", i, want, recVideo.Calls[i])
		}
	}
}

// --- timewarp event emit ---

// The timewarp funnel records one event naming who triggered it, how, the
// clip (and playhead) it left, and the clip it landed on. Every warp path —
// !timewarp, a correct !guess, a gift effect — flows through a.timewarp, so
// covering the funnel covers them all.
func TestTimewarp_RecordsWarpEvent(t *testing.T) {
	app := newTestApp(video.Video{ID: 42})
	rec := &recordingEvents{}
	app.Events = rec
	app.Video = &recordingVideo{
		Vid:          video.Video{ID: 42},
		RefreshedVid: &video.Video{ID: 88},
	}
	app.Playout = &recordingPlayout{}

	app.timewarp(context.Background(), "viewer1", events.WarpSourceCommand)

	if len(rec.Timewarps) != 1 {
		t.Fatalf("timewarps = %d, want 1", len(rec.Timewarps))
	}
	got := rec.Timewarps[0]
	if got.Username != "viewer1" || got.Source != events.WarpSourceCommand {
		t.Errorf("warp = %+v, want viewer1 via %q", got, events.WarpSourceCommand)
	}
	if got.VideoID != 42 {
		t.Errorf("from clip = %d, want 42 (the clip airing before the warp)", got.VideoID)
	}
	if got.ToVideoID != 88 {
		t.Errorf("to clip = %d, want 88 (the clip the warp landed on)", got.ToVideoID)
	}
	if got.TsSec == nil {
		t.Error("ts_sec = nil, want the departing playhead stamped")
	}
}

// --- jumpCmd ---
//
// jumpCmd reaches footage through the injectable Video interface, so these
// tests stage FindRandomByState results and exercise all three branches:
// success, no-footage-for-state, and bad input.

func TestJumpCmd_AdminPlaysRandomFromState(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recOverlay := &recordingOnscreens{}
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{
		// staged result returned from FindRandomByState; .File() renders as
		// "<Slug>.MP4" — that's what gets passed to Playout.PlayFileInPlaylist.
		RandomVid: video.Video{Slug: "2019_0615_183000_001", State: "California"},
	}
	recIRC := &recordingChat{}
	app.Onscreens = recOverlay
	app.Playout = recPlayout
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.jumpCmd(context.Background(), newAdminUser(), []string{"california"})
	})

	// Video: FindRandomByState("california"), Current() to compare against the
	// departing clip's state, then GetCurrentlyPlaying() after Playout handoff.
	wantVideo := []string{`FindRandomByState("california")`, "Current()", "GetCurrentlyPlaying()"}
	if len(recVideo.Calls) != len(wantVideo) {
		t.Fatalf("expected %d Video calls, got %d: %v", len(wantVideo), len(recVideo.Calls), recVideo.Calls)
	}
	for i, want := range wantVideo {
		if recVideo.Calls[i] != want {
			t.Errorf("Video call %d: want %q, got %q", i, want, recVideo.Calls[i])
		}
	}

	// Playout: PlayFileInPlaylist called with the staged video's filename.
	wantPlayout := `PlayFileInPlaylist("2019_0615_183000_001.MP4")`
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != wantPlayout {
		t.Errorf("expected one %s Playout call, got %v", wantPlayout, recPlayout.Calls)
	}

	// Onscreens: !jump drives no overlay.
	if len(recOverlay.Calls) != 0 {
		t.Errorf("expected no overlay calls, got %v", recOverlay.Calls)
	}

	// Chat: a "Jumping to California...!" message.
	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "Jumping to California") {
		t.Errorf("expected single 'Jumping to California' message, got %v", recIRC.Says)
	}
}

// Jumping into the state already on screen reports it as moving around within
// that state, and still performs the jump.
func TestJumpCmd_SameStateSaysJumpingElsewhere(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{
		// currently playing California footage, and the lookup lands on
		// another California clip
		Vid:       video.Video{Slug: "2019_0615_120000_001", State: "California"},
		RandomVid: video.Video{Slug: "2019_0615_183000_001", State: "California"},
	}
	recIRC := &recordingChat{}
	app.Playout = recPlayout
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.jumpCmd(context.Background(), newAdminUser(), []string{"california"})
	})

	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "Jumping elsewhere in California") {
		t.Errorf("expected single 'Jumping elsewhere in California' message, got %v", recIRC.Says)
	}

	// the jump itself still happens
	wantPlayout := `PlayFileInPlaylist("2019_0615_183000_001.MP4")`
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != wantPlayout {
		t.Errorf("expected one %s Playout call, got %v", wantPlayout, recPlayout.Calls)
	}
}

func TestJumpCmd_NoFootageForState(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recOverlay := &recordingOnscreens{}
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{
		RandomErr: terrors.ErrNoFootageForState,
	}
	recIRC := &recordingChat{}
	app.Onscreens = recOverlay
	app.Playout = recPlayout
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.jumpCmd(context.Background(), newAdminUser(), []string{"wyoming"})
	})

	// FindRandomByState was called; no GetCurrentlyPlaying refresh after.
	if len(recVideo.Calls) != 1 || recVideo.Calls[0] != `FindRandomByState("wyoming")` {
		t.Errorf("expected single FindRandomByState(\"wyoming\"), got %v", recVideo.Calls)
	}

	// No Playout handoff, no overlay.
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout calls on no-footage path, got %v", recPlayout.Calls)
	}
	if len(recOverlay.Calls) != 0 {
		t.Errorf("expected no overlay calls on no-footage path, got %v", recOverlay.Calls)
	}

	// Chat: the "No footage for X... yet!" message (titlecased).
	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "No footage for Wyoming") {
		t.Errorf("expected single 'No footage for Wyoming' message, got %v", recIRC.Says)
	}
}

// jumpCmd sanitizes its params before the lookup: multi-word state names keep
// their interior space, stray whitespace and punctuation are cleaned up, and
// case is left for the lookup to resolve.
func TestJumpCmd_StateNameParsing(t *testing.T) {
	enablePlayback(t)
	tests := []struct {
		name      string
		params    []string
		wantState string
		wantSay   string
	}{
		{"single word", []string{"utah"}, "utah", "Jumping to Utah"},
		{"multi-word name", []string{"new", "york"}, "new york", "Jumping to New York"},
		{"upper case multi-word name", []string{"NEW", "YORK"}, "NEW YORK", "Jumping to New York"},
		{"extra whitespace between words", []string{"", "", "NEW", "", "york", ""}, "NEW york", "Jumping to New York"},
		{"trailing punctuation", []string{"utah!"}, "utah", "Jumping to Utah"},
		{"abbreviation", []string{"dc"}, "dc", "Jumping to District of Columbia"},
		{"three-word territory", []string{"district", "of", "columbia"}, "district of columbia", "Jumping to District of Columbia"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp(video.Video{})
			recVideo := &recordingVideo{
				RandomVid: video.Video{Slug: "2019_0615_183000_001"},
			}
			recIRC := &recordingChat{}
			app.Playout = &recordingPlayout{}
			app.Video = recVideo
			app.Chat = recIRC

			runAsAdmin(t, func() {
				app.jumpCmd(context.Background(), newAdminUser(), tt.params)
			})

			wantCall := fmt.Sprintf("FindRandomByState(%q)", tt.wantState)
			if len(recVideo.Calls) == 0 || recVideo.Calls[0] != wantCall {
				t.Errorf("expected first Video call %s, got %v", wantCall, recVideo.Calls)
			}
			if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], tt.wantSay) {
				t.Errorf("expected a %q message, got %v", tt.wantSay, recIRC.Says)
			}
		})
	}
}

// A word that names no state or territory is told so without a footage
// lookup, rather than getting the no-footage reply meant for a real state.
func TestJumpCmd_NonStateSaysNotAState(t *testing.T) {
	cases := []struct {
		params  []string
		wantSay string
	}{
		{[]string{"request"}, "That isn't a state!"},
		{[]string{"beach"}, "That isn't a state!"},
		{[]string{"north", "atlantis"}, "That isn't a state!"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.params, " "), func(t *testing.T) {
			enablePlayback(t)
			app := newTestApp(video.Video{})
			recPlayout := &recordingPlayout{}
			recVideo := &recordingVideo{}
			recIRC := &recordingChat{}
			app.Playout = recPlayout
			app.Video = recVideo
			app.Chat = recIRC

			runAsAdmin(t, func() {
				app.jumpCmd(context.Background(), newAdminUser(), c.params)
			})

			if len(recVideo.Calls) != 0 {
				t.Errorf("expected no video lookup for a non-state, got %v", recVideo.Calls)
			}
			if len(recPlayout.Calls) != 0 {
				t.Errorf("expected no Playout calls for a non-state, got %v", recPlayout.Calls)
			}
			if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], c.wantSay) {
				t.Errorf("expected a %q message, got %v", c.wantSay, recIRC.Says)
			}
		})
	}
}

// Input that sanitizes down to nothing gets the usage reply without a lookup.
func TestJumpCmd_NoStateNameInParams(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recVideo := &recordingVideo{}
	recIRC := &recordingChat{}
	app.Playout = &recordingPlayout{}
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.jumpCmd(context.Background(), newAdminUser(), []string{"123!?"})
	})

	if len(recVideo.Calls) != 0 {
		t.Errorf("expected no Video calls, got %v", recVideo.Calls)
	}
	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "Usage: !jump [state]") {
		t.Errorf("expected the usage message, got %v", recIRC.Says)
	}
}

// --- daytimeCmd ---

func TestDaytimeCmd_AdminJumpsToNextMorning(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{
		Vid:        video.Video{Slug: "2018_0514_224801_001"},
		DaytimeVid: video.Video{Slug: "2018_0515_120000_009"},
	}
	recIRC := &recordingChat{}
	app.Playout = recPlayout
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.daytimeCmd(context.Background(), newAdminUser(), nil)
	})

	// Video: reads the current clip, finds the next daytime one, then refreshes.
	wantVideo := []string{"Current()", `FindNextDaytime("2018_0514_224801_001")`, "GetCurrentlyPlaying()"}
	if len(recVideo.Calls) != len(wantVideo) {
		t.Fatalf("expected %d Video calls, got %d: %v", len(wantVideo), len(recVideo.Calls), recVideo.Calls)
	}
	for i, want := range wantVideo {
		if recVideo.Calls[i] != want {
			t.Errorf("Video call %d: want %q, got %q", i, want, recVideo.Calls[i])
		}
	}

	// Playout: plays the daytime clip's file.
	wantPlayout := `PlayFileInPlaylist("2018_0515_120000_009.MP4")`
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != wantPlayout {
		t.Errorf("expected one %s Playout call, got %v", wantPlayout, recPlayout.Calls)
	}

	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "next morning") {
		t.Errorf("expected a 'next morning' message, got %v", recIRC.Says)
	}
}

func TestDaytimeCmd_NoDaytimeAhead(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{
		DaytimeErr: terrors.ErrNoDaytimeFound,
	}
	recIRC := &recordingChat{}
	app.Playout = recPlayout
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.daytimeCmd(context.Background(), newAdminUser(), nil)
	})

	// No Playout handoff on the not-found path, and no GetCurrentlyPlaying refresh.
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout calls on no-daytime path, got %v", recPlayout.Calls)
	}
	wantVideo := []string{"Current()", `FindNextDaytime("")`}
	if len(recVideo.Calls) != len(wantVideo) {
		t.Fatalf("expected %d Video calls, got %d: %v", len(wantVideo), len(recVideo.Calls), recVideo.Calls)
	}
	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "enjoy the night") {
		t.Errorf("expected an 'enjoy the night' message, got %v", recIRC.Says)
	}
}

func TestJumpCmd_RejectsBadInput(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recVideo := &recordingVideo{}
	recIRC := &recordingChat{}
	app.Playout = recPlayout
	app.Video = recVideo
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.jumpCmd(context.Background(), newAdminUser(), nil)
	})

	// No state lookup, no playback.
	if len(recVideo.Calls) != 0 {
		t.Errorf("expected no Video calls on bad input, got %v", recVideo.Calls)
	}
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout calls on bad input, got %v", recPlayout.Calls)
	}

	// Chat: usage message.
	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "Usage: !jump") {
		t.Errorf("expected usage message via IRC, got %v", recIRC.Says)
	}
}

// parseSeekSpan folds case because time.ParseDuration only accepts lowercase
// unit suffixes, and params reach handlers with the viewer's original casing.
func TestParseSeekSpan_UppercaseUnits(t *testing.T) {
	for _, in := range []string{"1H30M", "1h30M", "45S"} {
		t.Run(in, func(t *testing.T) {
			got, err := parseSeekSpan(in)
			if err != nil {
				t.Fatalf("parseSeekSpan(%q): %v", in, err)
			}
			want, err := time.ParseDuration(strings.ToLower(in))
			if err != nil {
				t.Fatalf("bad test case %q: %v", in, err)
			}
			if got != want {
				t.Errorf("parseSeekSpan(%q) = %v, want %v", in, got, want)
			}
		})
	}
}

// "No footage for that state" is a normal reply, not a failure, so it has to
// survive wrapping: anything added between pkg/video and here that annotates
// the error must not reclassify the reply into the internal-error branch, which
// sends the usage string instead.
func TestJumpCmd_NoFootageForState_Wrapped(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recVideo := &recordingVideo{
		RandomErr: fmt.Errorf("query state footage: %w", terrors.ErrNoFootageForState),
	}
	recPlayout := &recordingPlayout{}
	recIRC := &recordingChat{}
	app.Video = recVideo
	app.Playout = recPlayout
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.jumpCmd(context.Background(), newAdminUser(), []string{"wyoming"})
	})

	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "No footage for Wyoming") {
		t.Errorf("expected the no-footage reply through a wrap, got %v", recIRC.Says)
	}
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout calls, got %v", recPlayout.Calls)
	}
}

// Same wrap-safety check for the !daytime path.
func TestDaytimeCmd_NoDaytimeAhead_Wrapped(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recVideo := &recordingVideo{
		DaytimeErr: fmt.Errorf("scan window: %w", terrors.ErrNoDaytimeFound),
	}
	recPlayout := &recordingPlayout{}
	recIRC := &recordingChat{}
	app.Video = recVideo
	app.Playout = recPlayout
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.daytimeCmd(context.Background(), newAdminUser(), nil)
	})

	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "enjoy the night") {
		t.Errorf("expected the no-daytime reply through a wrap, got %v", recIRC.Says)
	}
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout calls, got %v", recPlayout.Calls)
	}
}

// On a host without playout, every playhead command has to answer chat rather
// than reach for a player that isn't there. This is the branch a Mac dev box
// takes; pinning it keeps the apology (and the early return) from rotting
// while the rest of the file drives the enabled path.
func TestPlaybackCmds_WithoutPlayoutApologizeAndDoNothing(t *testing.T) {
	prev := runningOnDarwin
	runningOnDarwin = func() bool { return true }
	t.Cleanup(func() { runningOnDarwin = prev })

	cases := []struct {
		name string
		want string
		run  func(a *App, ctx context.Context, u *users.User)
	}{
		{"timewarp", "Sorry, timewarp isn't available right now",
			func(a *App, ctx context.Context, u *users.User) { a.timewarpCmd(ctx, u, nil) }},
		{"jump", "Sorry, jump isn't available right now",
			func(a *App, ctx context.Context, u *users.User) { a.jumpCmd(ctx, u, []string{"nevada"}) }},
		{"daytime", "Sorry, daytime isn't available right now",
			func(a *App, ctx context.Context, u *users.User) { a.daytimeCmd(ctx, u, nil) }},
		{"skip", "Sorry, skip isn't available right now",
			func(a *App, ctx context.Context, u *users.User) { a.skipCmd(ctx, u, nil) }},
		{"back", "Sorry, back isn't available right now",
			func(a *App, ctx context.Context, u *users.User) { a.backCmd(ctx, u, nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(video.Video{})
			chat := &recordingChat{}
			recPlayout := &recordingPlayout{}
			recVideo := &recordingVideo{}
			app.Chat = chat
			app.Playout = recPlayout
			app.Video = recVideo

			runAsAdmin(t, func() { tc.run(app, context.Background(), newAdminUser()) })

			if len(chat.Says) != 1 || chat.Says[0] != tc.want {
				t.Errorf("chat = %v, want [%q]", chat.Says, tc.want)
			}
			if len(recPlayout.Calls) != 0 {
				t.Errorf("expected no Playout calls, got %v", recPlayout.Calls)
			}
			if len(recVideo.Calls) != 0 {
				t.Errorf("expected no Video calls, got %v", recVideo.Calls)
			}
		})
	}
}

// "!state <state>" is the jump; bare "!state" stays the where-are-we read.
func TestStateCmd_WithArgJumps(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recVideo := &recordingVideo{RandomVid: video.Video{Slug: "2019_0615_183000_001", State: "Massachusetts"}}
	app.Onscreens = &recordingOnscreens{}
	app.Playout = &recordingPlayout{}
	app.Video = recVideo
	app.Chat = &recordingChat{}

	runAsAdmin(t, func() {
		app.stateCmd(context.Background(), newAdminUser(), []string{"ma"})
	})

	if len(recVideo.Calls) == 0 || recVideo.Calls[0] != `FindRandomByState("ma")` {
		t.Errorf("!state ma should jump via FindRandomByState, got calls %v", recVideo.Calls)
	}
}

// A !find whose whole query is a state name jumps there instead of searching.
func TestFindCmd_StateNameJumps(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recVideo := &recordingVideo{RandomVid: video.Video{Slug: "2019_0615_183000_001", State: "New York"}}
	app.Onscreens = &recordingOnscreens{}
	app.Playout = &recordingPlayout{}
	app.Video = recVideo
	app.Chat = &recordingChat{}

	runAsAdmin(t, func() {
		app.findCmd(context.Background(), newAdminUser(), []string{"New", "York"})
	})

	if len(recVideo.Calls) == 0 || recVideo.Calls[0] != `FindRandomByState("New York")` {
		t.Errorf("!find New York should jump via FindRandomByState, got calls %v", recVideo.Calls)
	}
}

// failingPlayout refuses every handoff that starts a new clip.
type failingPlayout struct{ noopPlayout }

func (failingPlayout) PlayRandom(_ context.Context) error { return errors.New("playout down") }
func (failingPlayout) PlayFileInPlaylist(_ context.Context, _ string) error {
	return errors.New("playout down")
}

// A handoff Playout refuses is not a jump: chat is not told one happened, the
// current clip is not re-read, and the caller keeps their turn — the cooldown
// is stamped only by a jump that landed.
func TestJumpAndDaytime_PlayoutRefusalIsNotAJump(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     func(a *App)
		want    string
		notWant string
	}{
		{"daytime", func(a *App) { a.daytimeCmd(context.Background(), newAdminUser(), nil) },
			"couldn't skip to daytime", "next morning"},
		{"jump", func(a *App) { a.jumpCmd(context.Background(), newAdminUser(), []string{"utah"}) },
			"Usage: !jump [state]", "Jumping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enablePlayback(t)
			app := newTestApp(video.Video{})
			recVideo := &recordingVideo{
				DaytimeVid: video.Video{Slug: "2018_0515_120000_009"},
				RandomVid:  video.Video{Slug: "2018_0601_120000_001", State: "Utah"},
			}
			recIRC := &recordingChat{}
			app.Video = recVideo
			app.Playout = failingPlayout{}
			app.Chat = recIRC

			runAsAdmin(t, func() {
				tc.run(app)
				if !lastTimewarpTime().IsZero() {
					t.Error("a refused handoff stamped the warp cooldown")
				}
			})

			if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], tc.want) ||
				strings.Contains(recIRC.Says[0], tc.notWant) {
				t.Errorf("replies = %v, want one containing %q", recIRC.Says, tc.want)
			}
			for _, c := range recVideo.Calls {
				if c == "GetCurrentlyPlaying()" {
					t.Errorf("re-read the current clip after a refused handoff: %v", recVideo.Calls)
				}
			}
		})
	}
}

// A lookup failure other than "no daytime ahead" gets the apology, not the
// enjoy-the-night line, and never reaches Playout.
func TestDaytimeCmd_LookupError(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recIRC := &recordingChat{}
	app.Video = &recordingVideo{DaytimeErr: errors.New("connection reset")}
	app.Playout = recPlayout
	app.Chat = recIRC

	runAsAdmin(t, func() {
		app.daytimeCmd(context.Background(), newAdminUser(), nil)
	})

	if len(recIRC.Says) != 1 || !strings.Contains(recIRC.Says[0], "couldn't skip to daytime") {
		t.Errorf("replies = %v, want the apology", recIRC.Says)
	}
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout calls, got %v", recPlayout.Calls)
	}
}

// A warp still happens, and is still recorded, when Playout errors on the
// shuffle or no event recorder is wired.
func TestTimewarp_SurvivesPlayoutErrorAndNoEvents(t *testing.T) {
	enablePlayback(t)
	app := newTestApp(video.Video{})
	recEvents := &recordingEvents{}
	app.Playout = failingPlayout{}
	app.Events = recEvents

	runAsAdmin(t, func() {
		app.timewarp(context.Background(), "viewer1", events.WarpSourceCommand)
		if lastTimewarpTime().IsZero() {
			t.Error("the warp did not stamp the cooldown")
		}
		app.Events = nil
		app.timewarp(context.Background(), "viewer1", events.WarpSourceCommand)
	})

	if len(recEvents.Timewarps) != 1 || recEvents.Timewarps[0].Source != events.WarpSourceCommand {
		t.Errorf("recorded warps = %+v, want one from the command", recEvents.Timewarps)
	}
}

func TestSecretInfoCmd(t *testing.T) {
	for _, tc := range []struct {
		name string
		vid  video.Video
		want string
	}{
		{"located", video.Video{Slug: "2018_0514_224801_013", Lat: 40.5, Lng: -111.25},
			"currently playing: 2018_0514_224801_013, playtime: 0s, lat: 40.500000, lng: -111.250000"},
		{"flagged", video.Video{Slug: "2018_0514_224801_013", Flagged: true},
			"currently playing: 2018_0514_224801_013, playtime: 0s, err: video is flagged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(tc.vid)
			recIRC := &recordingChat{}
			app.Chat = recIRC
			app.secretInfoCmd(context.Background(), newAdminUser(), nil)
			if len(recIRC.Says) != 1 || recIRC.Says[0] != tc.want {
				t.Errorf("replies = %q, want %q", recIRC.Says, tc.want)
			}
		})
	}
}
