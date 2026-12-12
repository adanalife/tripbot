package chatbot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/events"
)

func TestFindCommand_StateNameRoutesToGuess(t *testing.T) {
	cmd, _, params := builtTestApp.findCommand("!florida")
	if cmd == nil {
		t.Fatal("expected a command, got nil")
	}
	if cmd.Trigger != "!guess" {
		t.Errorf("got trigger %q, want !guess", cmd.Trigger)
	}
	if len(params) != 1 || params[0] != "florida" {
		t.Errorf("unexpected params: %v", params)
	}
}

func TestFindCommand_MultiWordStateRoutesToGuess(t *testing.T) {
	cmd, _, params := builtTestApp.findCommand("!new york")
	if cmd == nil {
		t.Fatal("expected a command, got nil")
	}
	if cmd.Trigger != "!guess" {
		t.Errorf("got trigger %q, want !guess", cmd.Trigger)
	}
	if len(params) != 2 || params[0] != "new" || params[1] != "york" {
		t.Errorf("unexpected params: %v", params)
	}
}

func TestFindCommand_StateWithTrailingTextRoutesToGuess(t *testing.T) {
	// trailing chatter after a state name is dropped from the guess
	cmd, _, params := builtTestApp.findCommand("!florida woo")
	if cmd == nil {
		t.Fatal("expected a command, got nil")
	}
	if cmd.Trigger != "!guess" {
		t.Errorf("got trigger %q, want !guess", cmd.Trigger)
	}
	if len(params) != 1 || params[0] != "florida" {
		t.Errorf("unexpected params: %v", params)
	}
}

func TestFindCommand_StateAbbrevDoesNotRoute(t *testing.T) {
	// two-letter abbreviations are deliberately excluded ("!hi", "!ok",
	// "!me" would fire accidental guesses)
	for _, token := range []string{"!fl", "!hi", "!ok"} {
		if cmd, _, _ := builtTestApp.findCommand(token); cmd != nil {
			t.Errorf("findCommand(%q) = %s, want nil", token, cmd.Trigger)
		}
	}
}

func TestFindCommand_StateShortcutDisabledOnYouTube(t *testing.T) {
	// !guess isn't in the YouTube allowlist, so the shortcut must not fire
	yt := &App{Platform: platformYouTube}
	yt.indexCommands()
	if cmd, _, _ := yt.findCommand("!florida"); cmd != nil {
		t.Errorf("findCommand(!florida) on YouTube = %s, want nil", cmd.Trigger)
	}
}

func TestStateGuessParams_NonState(t *testing.T) {
	if got := stateGuessParams("!notastate", nil); got != nil {
		t.Errorf("stateGuessParams(!notastate) = %v, want nil", got)
	}
}

func TestFuzzyStateName(t *testing.T) {
	cases := []struct {
		guess string
		want  string
	}{
		{"florisa", "Florida"},
		{"califonia", "California"},
		{"new yrok", "New York"}, // transposition, but long enough for 2 edits
		{"utak", "Utah"},
		{"utha", ""},            // transposition = 2 edits; short inputs only get 1 (known limitation)
		{"arkansa", "Arkansas"}, // distance 1 beats Kansas at 2 — no tie
		{"florida", ""},         // exact names are never touched
		{"FLORIDA", ""},         // ...case-insensitively
		{"xyzzy", ""},           // nowhere near a state
		{"fl", ""},              // too short to fuzz (abbrevs handled upstream)
		{"", ""},
	}
	for _, c := range cases {
		if got := fuzzyStateName(c.guess); got != c.want {
			t.Errorf("fuzzyStateName(%q) = %q, want %q", c.guess, got, c.want)
		}
	}
}

func TestGuessCmd_CorrectGuess_Misspelled(t *testing.T) {
	settleWarpClock(t)
	// a close misspelling of the right state still wins
	vid := newTestVideo("Massachusetts", 42.3, -71.0, time.Now())
	app := newTestApp(vid)
	recScores := &recordingScoreboards{}
	app.Scoreboards = recScores

	out, says := captureSay(t, app)

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"massachusets"})

	if !strings.Contains(out(), "got it") {
		t.Errorf("expected correct-guess msg, got %q", out())
	}
	// A fuzzy-corrected guess scores like an exact one.
	if len(recScores.Credited) != 1 {
		t.Errorf("credited = %v, want the guesser once", recScores.Credited)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestGuessCmd_WrongGuess_MisspelledStaysWrong(t *testing.T) {
	settleWarpClock(t)
	// a misspelling of the WRONG state corrects to that state and stays wrong
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"wyomig"})

	if !strings.Contains(out(), "Try again") {
		t.Errorf("expected try-again in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// An unflagged video can still have no state: pkg/video's save path only
// geocodes when coords parse, and a geocoder error (including the expected
// ErrDisabled when no Maps key is set) leaves State empty without flagging.
// Nobody can guess an answer that doesn't exist, so nobody gets credited.
func TestGuessCmd_StatelessVideo_CreditsNobody(t *testing.T) {
	settleWarpClock(t)
	// "zz" is the two-letter case: it must not be blanked before the comparison,
	// or "" == "" matches the stateless video and hands out a guess point plus a
	// timewarp on demand.
	for _, guess := range []string{"zz", "Colorado", ""} {
		t.Run("guess="+guess, func(t *testing.T) {
			app := newTestApp(newTestVideo("", 39.5, -105.0, time.Now()))
			recScores := &recordingScoreboards{}
			recPlayout := &recordingPlayout{}
			app.Scoreboards = recScores
			app.Playout = recPlayout
			out, says := captureSay(t, app)

			app.guessCmd(context.Background(), newTestUser("viewer1"), []string{guess})

			if strings.Contains(out(), "got it") {
				t.Errorf("guess %q won against a stateless video: %q", guess, out())
			}
			if len(recScores.Credited) != 0 {
				t.Errorf("credited = %v, want nobody", recScores.Credited)
			}
			if len(recPlayout.Calls) != 0 {
				t.Errorf("playout calls = %v, want no timewarp", recPlayout.Calls)
			}
			if says() != 1 {
				t.Errorf("expected exactly one Say() call, got %d", says())
			}
		})
	}
}

// Text that names no state, such as a non-state pair or ordinary chat caught
// by the bare "guess" alias, gets the usage line and records no guess.
func TestGuessCmd_NonState_RecordsNothing(t *testing.T) {
	settleWarpClock(t)
	for _, params := range [][]string{{"zz"}, {"what,", "I'm", "back"}} {
		t.Run(strings.Join(params, " "), func(t *testing.T) {
			app := newTestApp(newTestVideo("Colorado", 39.5, -105.0, time.Now()))
			recScores := &recordingScoreboards{}
			app.Scoreboards = recScores
			rec := &recordingEvents{}
			app.Events = rec
			out, says := captureSay(t, app)

			app.guessCmd(context.Background(), newTestUser("viewer1"), params)

			if !strings.Contains(out(), "not a state") {
				t.Errorf("expected the not-a-state reply, got %q", out())
			}
			if len(rec.Guesses) != 0 {
				t.Errorf("guesses = %+v, want none recorded", rec.Guesses)
			}
			if len(recScores.Credited) != 0 {
				t.Errorf("credited = %v, want nobody", recScores.Credited)
			}
			if says() != 1 {
				t.Errorf("expected exactly one Say() call, got %d", says())
			}
		})
	}
}

// Wrong guesses after the first carry a warmer/colder hint: the EarthDay emote
// is swapped for 🔥 when this guess's state is closer to the van than the
// chatter's previous one, ❄️ when it's farther.
func TestGuessCmd_WrongGuess_WarmerColderHints(t *testing.T) {
	settleWarpClock(t)
	// Pin the round start in the past and restore it after: entries stamped
	// before lastTimewarpTime belong to a previous round.
	saved := lastTimewarpTime()
	setLastTimewarpTime(time.Now().Add(-time.Hour))
	t.Cleanup(func() { setLastTimewarpTime(saved) })

	app := newTestApp(newTestVideo("Colorado", 39.5, -105.0, time.Now()))
	out, says := captureSay(t, app)
	user := newTestUser("viewer1")

	// First miss: no previous distance, no hint.
	app.guessCmd(context.Background(), user, []string{"Florida"})
	if got := out(); !strings.Contains(got, "EarthDay") {
		t.Errorf("first miss should show EarthDay, got %q", got)
	}

	// A guess with no centroid can't be measured: no hint, and it doesn't
	// disturb the trail — the next miss still compares against Florida.
	app.guessCmd(context.Background(), user, []string{"Guam"})
	if got := out(); !strings.Contains(got, "EarthDay") {
		t.Errorf("centroid-less miss should show EarthDay, got %q", got)
	}

	// Wyoming is closer to Colorado than Florida: warmer.
	app.guessCmd(context.Background(), user, []string{"Wyoming"})
	if got := out(); !strings.Contains(got, "🔥") {
		t.Errorf("closer miss should show fire, got %q", got)
	}

	// Another chatter's first miss gets no hint — trails are per-user.
	app.guessCmd(context.Background(), newTestUser("viewer2"), []string{"Utah"})
	if got := out(); !strings.Contains(got, "EarthDay") {
		t.Errorf("another chatter's first miss should show EarthDay, got %q", got)
	}

	// Florida again is farther than Wyoming: colder.
	app.guessCmd(context.Background(), user, []string{"Florida"})
	if got := out(); !strings.Contains(got, "❄️") {
		t.Errorf("farther miss should show snowflake, got %q", got)
	}

	// The same state twice is the same distance: nothing to compare.
	app.guessCmd(context.Background(), user, []string{"Florida"})
	if got := out(); !strings.Contains(got, "EarthDay") {
		t.Errorf("equal-distance miss should show EarthDay, got %q", got)
	}

	// A timewarp starts a new round: the trail is stale, so no hint. The warp
	// lands 30 s back so the guess clears the warp timer, and the trail is
	// aged to before it.
	app.guessMissesMu.Lock()
	for k, m := range app.guessMisses {
		m.at = time.Now().Add(-time.Minute)
		app.guessMisses[k] = m
	}
	app.guessMissesMu.Unlock()
	setLastTimewarpTime(time.Now().Add(-30 * time.Second))
	app.guessCmd(context.Background(), user, []string{"Nevada"})
	if got := out(); !strings.Contains(got, "EarthDay") {
		t.Errorf("first miss after a timewarp should show EarthDay, got %q", got)
	}
	if says() != 7 {
		t.Errorf("expected exactly 7 Say() calls, got %d", says())
	}
}

// A correct guess warps, so !guess waits out guessWarpCooldown after a jump:
// inside it the guess is refused before it is judged, and the broadcaster is
// exempt.
func TestGuessCmd_RefusedInsideTheWarpTimer(t *testing.T) {
	settleWarpClock(t)
	setLastTimewarpTime(time.Now().Add(-guessWarpCooldown / 2))

	app := newTestApp(newTestVideo("Colorado", 39.5, -105.0, time.Now()))
	out, _ := captureSay(t, app)
	rec := &recordingEvents{}
	app.Events = rec

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Colorado"})
	if got := out(); !strings.Contains(got, "Still warping") {
		t.Errorf("guess inside the warp timer: got %q, want the still-warping reply", got)
	}
	if len(rec.Guesses) != 0 || len(rec.Refusals) != 1 || rec.Refusals[0].Reason != events.RefusedCooldown {
		t.Errorf("guesses = %+v, refusals = %+v, want one cooldown refusal and no guess", rec.Guesses, rec.Refusals)
	}

	broadcaster := newTestUser("dana")
	broadcaster.Broadcaster = true
	app.guessCmd(context.Background(), broadcaster, []string{"Utah"})
	if len(rec.Guesses) != 1 {
		t.Errorf("broadcaster's guess: guesses = %d, want 1", len(rec.Guesses))
	}
}
