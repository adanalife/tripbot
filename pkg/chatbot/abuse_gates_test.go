package chatbot

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/users"
)

// A reveal (!location, !state) starts the asker's !guess cooldown, and starts
// it through Sessions: the command runs on a per-message copy of the user, so
// only the Sessions write reaches the viewer's next message.
func TestReveal_StartsTheGuessCooldown(t *testing.T) {
	settleWarpClock(t)
	reveals := map[string]func(*App, *users.User){
		"location": func(a *App, u *users.User) { a.locationCmd(context.Background(), u, nil) },
		"state":    func(a *App, u *users.User) { a.stateCmd(context.Background(), u, nil) },
	}
	for name, reveal := range reveals {
		t.Run(name, func(t *testing.T) {
			app := newTestApp(newTestVideo("Colorado", 39.5, -105.0, time.Now()))
			sessions := &recordingSessions{}
			app.Sessions = sessions
			rec := &recordingEvents{}
			app.Events = rec
			out, _ := captureSay(t, app)
			viewer := newTestUser("viewer1")

			reveal(app, viewer)
			if !slices.Contains(sessions.Calls, `SetLastLocationTime("viewer1")`) {
				t.Errorf("Sessions calls = %v, want the reveal recorded on the live session", sessions.Calls)
			}
			out()

			app.guessCmd(context.Background(), viewer, []string{"Colorado"})
			if got := out(); !strings.Contains(got, "I recently told you the answer") {
				t.Errorf("guess straight after !%s: got %q, want the cooldown refusal", name, got)
			}
			if len(rec.Guesses) != 0 {
				t.Errorf("guesses = %+v, want none: the viewer was just told the answer", rec.Guesses)
			}
		})
	}
}

// The bare "guess" alias catches chatter. Inside the cooldown it still gets the
// usage line, not the cooldown refusal, and no refusal is recorded.
func TestGuess_ChatterInsideTheCooldownIsNotRefused(t *testing.T) {
	settleWarpClock(t)
	app := newTestApp(newTestVideo("Colorado", 39.5, -105.0, time.Now()))
	app.Sessions = &recordingSessions{}
	rec := &recordingEvents{}
	app.Events = rec
	out, _ := captureSay(t, app)
	viewer := newTestUser("viewer1")

	app.stateCmd(context.Background(), viewer, nil)
	out()

	app.guessCmd(context.Background(), viewer, []string{"what,", "I'm", "back"})
	if got := out(); !strings.Contains(got, "not a state I know") {
		t.Errorf("chatter after !state: got %q, want the usage line", got)
	}
	if len(rec.Refusals) != 0 || len(rec.Guesses) != 0 {
		t.Errorf("refusals = %+v, guesses = %+v, want neither", rec.Refusals, rec.Guesses)
	}
}

// The held count rides on one alert only: the next alert in the same window
// starts from zero, so a burst isn't re-reported on every later post.
func TestReportAlert_HeldCountIsReportedOnce(t *testing.T) {
	app := newTestApp(newTestVideo("", 0, 0, time.Time{}))
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for range reportAlertsPerWindow + 2 {
		app.reportAlert(start)
	}
	next := start.Add(reportAlertWindow)
	if send, held := app.reportAlert(next); !send || held != 2 {
		t.Fatalf("first alert of the new window: send = %v, held = %d, want true, 2", send, held)
	}
	if send, held := app.reportAlert(next); !send || held != 0 {
		t.Errorf("second alert of the new window: send = %v, held = %d, want true, 0", send, held)
	}
}

// Past the cap !report still acks and logs, but the log line is the info-level
// audit trail, not the error that becomes a Sentry event.
func TestReportCmd_PastTheCapLogsWithoutAlerting(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(restore) })

	app := newTestApp(newTestVideo("", 0, 0, time.Time{}))
	for _, u := range []string{"viewer1", "viewer2", "viewer3", "viewer4"} {
		app.reportCmd(context.Background(), newTestUser(u), []string{"frozen"})
	}

	logs := buf.String()
	if got := strings.Count(logs, "level=ERROR"); got != reportAlertsPerWindow {
		t.Errorf("error-level report lines = %d, want %d (one per alert)\n%s", got, reportAlertsPerWindow, logs)
	}
	if !slices.ContainsFunc(strings.Split(logs, "\n"), func(line string) bool {
		return strings.Contains(line, "held back from alerting") && strings.Contains(line, "username=viewer4")
	}) {
		t.Errorf("the held report left no audit line naming the reporter:\n%s", logs)
	}
}

func TestReportDiscordContent_CountsASingleHeldReport(t *testing.T) {
	if got := reportDiscordContent("v", "frozen", 1); !strings.Contains(got, "+1 more") {
		t.Errorf("1 held report: got %q", got)
	}
}

// No-names covers every board of viewer names, not only !leaderboard: with the
// switch on none reaches the overlay, and with it off each one does (which is
// what shows the fixture reaches the overlay at all).
func TestNoNamesOnScreen_CoversEveryNamedBoard(t *testing.T) {
	ctx := context.Background()
	rows := [][]string{{"viewer1", "7"}, {"viewer2", "3"}}
	boards := map[string]func(*App){
		"lifetime miles":  func(a *App) { a.lifetimeMilesLeaderboardCmd(ctx, newTestUser("viewer"), nil) },
		"monthly guesses": func(a *App) { a.monthlyGuessLeaderboardCmd(ctx, newTestUser("viewer"), nil) },
		"last month":      func(a *App) { a.lastMonthCmd(ctx, newTestUser("viewer"), nil) },
		"rotation":        func(a *App) { a.showRotatingLeaderboard(ctx, 0.99) },
	}
	for name, show := range boards {
		for _, on := range []bool{true, false} {
			app := newTestApp(newTestVideo("", 0, 0, time.Time{}))
			overlay := &recordingOnscreens{}
			app.Onscreens = overlay
			app.Flags = &recordingFlags{Set: map[string]bool{noNamesFlagKey: on}}
			app.Sessions = &recordingSessions{Leaderboard: rows}
			app.Scoreboards = &recordingScoreboards{Month: "July", Miles: rows, Guesses: rows, LastMiles: rows, LastGuesses: rows}

			show(app)

			if want := map[bool]int{true: 0, false: 1}[on]; len(overlay.Calls) != want {
				t.Errorf("%s, no-names %v: overlay = %v, want %d call(s)", name, on, overlay.Calls, want)
			}
		}
	}
}

// The @-name is dropped whenever the cheer is flagged anonymous, whatever
// name arrives with it, and a named cheer with no name gets no bare "@".
func TestAnnounceCheer_NeverNamesAnAnonymousCheerer(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)

	app.AnnounceCheer("leaky", 5, true)
	app.AnnounceCheer("", 5, false)

	if len(chat.Says) != 2 {
		t.Fatalf("says = %v, want one line per cheer", chat.Says)
	}
	for _, said := range chat.Says {
		if strings.Contains(said, "@") || !strings.Contains(said, "anonymous cheerer") {
			t.Errorf("thank-you = %q, want the anonymous form with no @", said)
		}
	}
}
