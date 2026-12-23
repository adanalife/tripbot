package chatbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/video"
	"gorm.io/gorm"
)

// testConf is the config test Apps carry — the same values .env.testing
// supplies, as a literal so command tests don't reach through the loaded
// package global.
var testConf = &c.TripbotConfig{
	Environment: "testing",
	ChannelName: "test",
	BotUsername: "test",
}

// captureSay installs a recordingChat on app and returns an output() accessor
// with "messages since the last call, then reset" semantics, so multiple
// output() calls within one test don't accumulate across rounds, plus a count()
// accessor for the total number of Say() calls recorded. It replaces app.Chat,
// so construct the App first.
func captureSay(t *testing.T, app *App) (func() string, func() int) {
	t.Helper()
	rec := &recordingChat{}
	app.Chat = rec
	last := 0
	output := func() string {
		msgs := rec.Says[last:]
		last = len(rec.Says)
		return strings.Join(msgs, "\n")
	}
	return output, func() int { return len(rec.Says) }
}

func newTestUser(name string) *users.User {
	return &users.User{Username: name}
}

// newAdminUser is the channel owner as the gateway delivers them: flagged
// Broadcaster off the platform user id. The name alone grants nothing.
func newAdminUser() *users.User {
	return &users.User{Username: adminUser, Broadcaster: true}
}

// newTestVideo returns a non-flagged Video with the given fields set.
func newTestVideo(state string, lat, lng float64, date time.Time) video.Video {
	return video.Video{State: state, Lat: lat, Lng: lng, DateFilmed: date}
}

// newTestApp returns an App whose Video reports vid as the currently-playing
// video, plus no-op Onscreens, Playout, Chat, and Sessions fakes. For commands
// that don't read Video, pass a zero-value video.Video. To assert on any of
// those surfaces, replace the corresponding field with a recording fake
// (recordingOnscreens / recordingPlayout / recordingVideo / recordingChat /
// recordingSessions).
func newTestApp(vid video.Video) *App {
	a := &App{
		Cfg:         testConf,
		Onscreens:   noopOnscreens{},
		Playout:     noopPlayout{},
		Video:       &recordingVideo{Vid: vid},
		Chat:        noopChat{},
		Sessions:    noopSessions{},
		Flags:       noopFlags{},
		Cron:        noopCron{},
		Geocoder:    noopGeocoder{},
		Weather:     noopWeather{},
		Twitch:      noopTwitch{},
		OBS:         noopOBS{},
		Search:      noopSearch{},
		Scoreboards: noopScoreboards{},
		Events:      noopEvents{},
	}
	a.indexCommands() // build the registry, same as New() does in production
	// indexCommands starts the tip rotation at a random index so every restart
	// doesn't lead with the same line. That draw comes off the global rand, so
	// a test that reads the rotation sees a different starting point depending
	// on how much randomness the tests before it consumed — it passes alone and
	// fails in the full run. Tests that care about the rotation set their own
	// messages; pinning the index here keeps the ones that don't from
	// inheriting a coin flip.
	a.helpIndex = 0
	return a
}

// builtTestApp is a fake-wired App with the command registry indexed, shared by
// the registry-inspection and findCommand-routing tests (read-only — they
// inspect command definitions / routing, never dispatch).
var builtTestApp = newTestApp(video.Video{})

// A test App's tip rotation starts at a fixed index. In production
// indexCommands draws it off the global rand so every restart leads with a
// different tip, which makes anything reading the rotation depend on how much
// randomness ran before it — the shape that passes alone and fails in the full
// run.
func TestNewTestApp_TipRotationStartsDeterministically(t *testing.T) {
	for range 5 {
		if got := newTestApp(video.Video{}).helpIndex; got != 0 {
			t.Fatalf("helpIndex = %d, want 0 — the rotation must not start on a coin flip", got)
		}
	}
}

// --- App.Chat seam ---
//
// This test asserts on chat output through the App.Chat injection point by
// installing a recordingChat directly. captureSay() above is a thin wrapper over
// the same seam for the common "read the output text" case.

func TestReportCmd_AcksViaIRC(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec

	app.reportCmd(context.Background(), newTestUser("viewer1"), []string{"the", "bot", "is", "broken"})

	if len(rec.Says) != 1 {
		t.Fatalf("expected exactly one ack via IRC, got %d: %v", len(rec.Says), rec.Says)
	}
	if !strings.Contains(rec.Says[0], "Thank you") {
		t.Errorf("expected ack message via IRC, got %q", rec.Says[0])
	}
}

// A chatter repeating !report inside the cooldown gets one ack and one
// refusal; another chatter, or the same one after the cooldown, still reports.
func TestReportCmd_PerUserCooldown(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec
	evs := &recordingEvents{}
	app.Events = evs
	ctx := context.Background()

	app.reportCmd(ctx, newTestUser("viewer1"), []string{"frozen"})
	app.reportCmd(ctx, newTestUser("viewer1"), []string{"frozen", "again"})
	app.reportCmd(ctx, newTestUser("viewer2"), []string{"no", "audio"})

	if len(rec.Says) != 2 {
		t.Errorf("acks = %d (%v), want 2: the repeat is dropped", len(rec.Says), rec.Says)
	}
	if len(evs.Refusals) != 1 || evs.Refusals[0].Username != "viewer1" {
		t.Errorf("refusals = %+v, want one for viewer1's repeat", evs.Refusals)
	}

	if !app.reportAllowed("viewer1", time.Now().Add(reportCooldown)) {
		t.Error("viewer1 still refused once the cooldown has passed")
	}
}

// The first reportAlertsPerWindow reports in a window each go out as an alert;
// the rest are held and counted onto the next window's first alert, and every
// reporter still gets their ack.
func TestReportCmd_ChannelWideAlertWindow(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec
	ctx := context.Background()

	reporters := []string{"viewer1", "viewer2", "viewer3", "viewer4", "viewer5"}
	for _, u := range reporters {
		app.reportCmd(ctx, newTestUser(u), []string{"frozen"})
	}
	if len(rec.Says) != len(reporters) {
		t.Errorf("acks = %d, want one per reporter", len(rec.Says))
	}
	if app.reportAlertsSent != reportAlertsPerWindow {
		t.Errorf("alerts sent = %d, want %d", app.reportAlertsSent, reportAlertsPerWindow)
	}
	if want := len(reporters) - reportAlertsPerWindow; app.reportsHeld != want {
		t.Errorf("held = %d, want %d past the cap", app.reportsHeld, want)
	}

	next := app.reportWindowStart.Add(reportAlertWindow)
	send, held := app.reportAlert(next)
	if !send || held != 2 {
		t.Errorf("after the window: send = %v, held = %d, want true, 2", send, held)
	}
	for i := 1; i < reportAlertsPerWindow; i++ {
		if send, _ := app.reportAlert(next.Add(time.Second)); !send {
			t.Errorf("alert %d of the new window was held", i+1)
		}
	}
	if send, _ := app.reportAlert(next.Add(time.Second)); send {
		t.Error("a report past the window's cap went out too")
	}
}

func TestReportDiscordContent_CountsHeldReports(t *testing.T) {
	if got := reportDiscordContent("v", "frozen", 0); strings.Contains(got, "more") {
		t.Errorf("no held reports: got %q", got)
	}
	if got := reportDiscordContent("v", "frozen", 4); !strings.Contains(got, "+4 more") {
		t.Errorf("4 held reports: got %q", got)
	}
}

// A report's text is the viewer's, so the Discord post must not let it ping
// the server: "!report @everyone stream dead" reaches Discord as plain text.
func TestPostReportToDiscord_SuppressesMentions(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	postReportToDiscord(srv.URL, "viewer1", "@everyone stream dead", 0)

	if !strings.Contains(fmt.Sprint(body["content"]), "@everyone stream dead") {
		t.Errorf("content = %v, want the report text", body["content"])
	}
	am, ok := body["allowed_mentions"].(map[string]any)
	if !ok {
		t.Fatalf("allowed_mentions missing from payload: %v", body)
	}
	if parse, ok := am["parse"].([]any); !ok || len(parse) != 0 {
		t.Errorf("allowed_mentions.parse = %v, want an empty list", am["parse"])
	}
}

func TestReportReporter_AnonymizesYouTubeOnly(t *testing.T) {
	// YouTube's privacy policy anonymizes its viewers.
	if got := reportReporter(platformYouTube, "someviewer"); got != "a youtube viewer" {
		t.Errorf("youtube reporter = %q, want it anonymized (privacy policy)", got)
	}
	// Every other platform — Twitch, the other non-Twitch platforms, and any
	// unrecognized one — keeps the real username by default.
	for _, platform := range []string{platformTwitch, platformFacebook, platformInstagram, platformTikTok, "kick"} {
		if got := reportReporter(platform, "someviewer"); got != "someviewer" {
			t.Errorf("%s reporter = %q, want the username kept by default", platform, got)
		}
	}
}

func TestIsDiscordWebhookURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"valid", "https://discord.com/api/webhooks/123/abc", true},
		{"placeholder", "placeholder — set via aws secretsmanager put-secret-value", false},
		{"empty", "", false},
		{"http scheme", "http://discord.com/api/webhooks/123/abc", false},
		{"other host", "https://example.com/api/webhooks/123/abc", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDiscordWebhookURL(tc.in); got != tc.want {
				t.Errorf("isDiscordWebhookURL(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestFormatLifetimeMiles(t *testing.T) {
	cases := []struct {
		name     string
		lifetime float32
		monthly  float32
		want     string
	}{
		{"long-time viewer rounds to whole miles", 412.68, 15.35, "413"},
		{"rounding down still clears the month", 99.2, 15.35, "99"},
		{"rounded total would read below the month", 13.44, 13.44, "13.44"},
		{"nearly all lifetime miles came this month", 15.35, 15.01, "15.35"},
		{"total exactly equals the rendered month", 13.0, 13.0, "13"},
		{"month rounds up to the whole total", 13.004, 13.004, "13"},
		{"floored-at-a-cent month with a sub-cent total", 0.004, 0.01, "0.01"},
		{"zero", 0, 0, "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatLifetimeMiles(tc.lifetime, tc.monthly)
			if got != tc.want {
				t.Errorf("formatLifetimeMiles(%v, %v) = %q, want %q", tc.lifetime, tc.monthly, got, tc.want)
			}
		})
	}
}

// The lifetime total must never render smaller than the monthly figure beside
// it — the whole point of the conditional rounding.
func TestFormatLifetimeMilesNeverReadsBelowTheMonth(t *testing.T) {
	for _, monthly := range []float32{0.01, 0.5, 1.0, 13.44, 15.35, 99.99, 250.0} {
		for _, extra := range []float32{0, 0.001, 0.01, 0.4, 0.5, 0.9, 5} {
			lifetime := monthly + extra
			got := formatLifetimeMiles(lifetime, monthly)
			total, err := strconv.ParseFloat(got, 64)
			if err != nil {
				t.Fatalf("formatLifetimeMiles(%v, %v) = %q, unparseable: %v", lifetime, monthly, got, err)
			}
			shownMonthly, err := strconv.ParseFloat(fmt.Sprintf("%.2f", monthly), 64)
			if err != nil {
				t.Fatalf("parsing rendered month %v: %v", monthly, err)
			}
			if total < shownMonthly {
				t.Errorf("formatLifetimeMiles(%v, %v) = %q, which reads below the %.2fmi month",
					lifetime, monthly, got, monthly)
			}
		}
	}
}

func TestMilesCmd_TotalNeverReadsBelowTheMonth(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec
	app.Sessions = &recordingSessions{Miles: 13.441, MonthlyMiles: 13.44}

	app.milesCmd(context.Background(), newTestUser("viewer1"), nil)

	if len(rec.Says) != 1 {
		t.Fatalf("expected exactly one Say() call, got %d: %v", len(rec.Says), rec.Says)
	}
	want := "@viewer1 has 13.44mi this month (13.44mi total)."
	if rec.Says[0] != want {
		t.Errorf("miles reply = %q, want %q", rec.Says[0], want)
	}
}

func TestBonusMilesCmd_SaysViaIRC(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec

	// BonusMiles is computed from user state; a zero user yields a stable string.
	app.bonusMilesCmd(context.Background(), newTestUser("viewer1"), nil)

	if len(rec.Says) != 1 {
		t.Fatalf("expected exactly one Say() call, got %d: %v", len(rec.Says), rec.Says)
	}
	if !strings.Contains(rec.Says[0], "viewer1") {
		t.Errorf("expected username in bonusmiles output via IRC, got %q", rec.Says[0])
	}
	if !strings.Contains(rec.Says[0], "bonus miles") {
		t.Errorf("expected 'bonus miles' phrasing in IRC output, got %q", rec.Says[0])
	}
}

// --- App.Sessions seam ---
//
// These tests exercise the App.Sessions injection point. Pick a command that
// calls a.Sessions.<method>(...) and assert via a recordingSessions. The
// DB-backed chain behind a successful lookup (the GetScore query trio) belongs
// to pkg/users and pkg/scoreboards and is tested there — these focus on the
// Sessions surface itself.

func TestMilesCmd_OtherUser_QueriesSessionsFind(t *testing.T) {
	// Confirm a.Sessions.Find is the lookup path for the !miles <user> form.
	// Stage an unknown user (default FindResult is User{ID: 0}) so the
	// command short-circuits before any DB-backed score chain — keeps the
	// test focused on the Sessions seam itself.
	app := newTestApp(video.Video{})
	rec := &recordingSessions{}
	app.Sessions = rec

	app.milesCmd(context.Background(), newTestUser("caller"), []string{"viewer1"})

	if len(rec.Calls) != 1 || rec.Calls[0] != `Find("viewer1")` {
		t.Errorf("expected single Find(\"viewer1\") via Sessions, got %v", rec.Calls)
	}
}

func TestLifetimeMilesLeaderboardCmd_ReadsSessions(t *testing.T) {
	// Confirm lifetimeMilesLeaderboardCmd reads Sessions.LifetimeLeaderboard
	// (not the global users.LifetimeMilesLeaderboard package var).
	app := newTestApp(video.Video{})
	rec := &recordingSessions{
		Leaderboard: [][]string{{"alice", "300.0"}, {"bob", "100.0"}},
	}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.lifetimeMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	if len(rec.Calls) != 1 || rec.Calls[0] != "LifetimeLeaderboard()" {
		t.Errorf("expected single LifetimeLeaderboard() via Sessions, got %v", rec.Calls)
	}
	msg := out()
	if !strings.Contains(msg, "alice") || !strings.Contains(msg, "300.0mi") {
		t.Errorf("expected staged leaderboard data in chat output, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// shutdownCmd ultimately calls os.Exit(0), so we can't drive the whole
// command end-to-end in a unit test. The Sessions.Shutdown wiring is
// covered indirectly: realSessions.Shutdown is a thin adapter, and the
// recordingSessions implementation is exercised here as a contract check
// so future refactors of !shutdown can pivot to it without re-deriving
// the call shape.
func TestRecordingSessions_ShutdownIsRecorded(t *testing.T) {
	rec := &recordingSessions{}
	rec.Shutdown(context.Background())

	if len(rec.Calls) != 1 || rec.Calls[0] != "Shutdown()" {
		t.Errorf("expected single Shutdown() recording, got %v", rec.Calls)
	}
}

// --- uptimeCmd ---

func TestUptimeCmd_SaysRunningFor(t *testing.T) {
	app := newTestApp(video.Video{})
	prevUptime := Uptime
	Uptime = time.Now().Add(-5 * time.Minute)
	t.Cleanup(func() { Uptime = prevUptime })
	out, says := captureSay(t, app)

	app.uptimeCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.HasPrefix(out(), "I have been running for") {
		t.Errorf("unexpected uptime message: %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- helloCmd ---

func TestHelloCmd_GreetsNewViewer(t *testing.T) {
	app := newTestApp(video.Video{})
	prevHello := lastHelloTime
	lastHelloTime = time.Time{} // clear rate limiter
	t.Cleanup(func() { lastHelloTime = prevHello })
	out, says := captureSay(t, app)

	// a fresh user with 0 miles gets the newcomer hint appended
	app.helloCmd(context.Background(), newTestUser("newviewer"), nil)

	msg := out()
	if msg == "" {
		t.Fatal("expected a greeting, got empty output")
	}
	if !strings.Contains(msg, "Tripbot") {
		t.Errorf("expected newcomer hint in greeting, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestHelloCmd_RateLimitSilencesSecondCall(t *testing.T) {
	app := newTestApp(video.Video{})
	prevHello := lastHelloTime
	lastHelloTime = time.Now() // simulate a very recent greeting
	t.Cleanup(func() { lastHelloTime = prevHello })
	out, _ := captureSay(t, app)

	app.helloCmd(context.Background(), newTestUser("viewer1"), nil)

	if out() != "" {
		t.Errorf("expected silence due to rate limit, got %q", out())
	}
}

func TestHelloCmd_IgnoresMessageWithParams(t *testing.T) {
	app := newTestApp(video.Video{})
	prevHello := lastHelloTime
	lastHelloTime = time.Time{} // not rate limited
	t.Cleanup(func() { lastHelloTime = prevHello })
	out, _ := captureSay(t, app)

	// "hello world" — has params so the bot stays quiet
	app.helloCmd(context.Background(), newTestUser("viewer1"), []string{"world"})

	if out() != "" {
		t.Errorf("expected silence for greeting with params, got %q", out())
	}
}

func TestHelloCmd_StaysQuietForTheBroadcaster(t *testing.T) {
	app := newTestApp(video.Video{})
	prevHello := lastHelloTime
	lastHelloTime = time.Time{} // not rate limited
	t.Cleanup(func() { lastHelloTime = prevHello })
	out, _ := captureSay(t, app)

	user := newTestUser("adanalife_")
	user.Broadcaster = true
	app.helloCmd(context.Background(), user, nil)

	if out() != "" {
		t.Errorf("expected silence for the broadcaster's greeting, got %q", out())
	}
}

// --- kilometresCmd ---

func TestKilometresCmd_ConvertsCorrectly(t *testing.T) {
	app := newTestApp(video.Video{})
	out, says := captureSay(t, app)

	user := &users.User{Username: "viewer1", Miles: 10}
	app.kilometresCmd(context.Background(), user, nil)

	// 10 miles * 1.609344 = 16.09344, formatted as "16.09"
	if !strings.Contains(out(), "16.09") {
		t.Errorf("expected km conversion in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestKilometresCmd_IncludesUsername(t *testing.T) {
	app := newTestApp(video.Video{})
	out, says := captureSay(t, app)

	user := &users.User{Username: "testviewer", Miles: 5}
	app.kilometresCmd(context.Background(), user, nil)

	if !strings.Contains(out(), "@testviewer") {
		t.Errorf("expected @username in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestKilometresCmd_ZeroMiles(t *testing.T) {
	app := newTestApp(video.Video{})
	out, says := captureSay(t, app)

	user := &users.User{Username: "newbie", Miles: 0}
	app.kilometresCmd(context.Background(), user, nil)

	if !strings.Contains(out(), "0.00") {
		t.Errorf("expected zero km in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestKilometresCmd_OtherUser_Found(t *testing.T) {
	app := newTestApp(video.Video{})

	// Stage Sessions.Find to return a known user, plus the miles the seam
	// reports for them (the GetScore math is covered in pkg/users).
	rec := &recordingSessions{
		FindResult: users.User{ID: 42, Username: "viewer1", Miles: 10.0},
		Miles:      10.0,
	}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.kilometresCmd(context.Background(), newTestUser("caller"), []string{"viewer1"})

	msg := out()
	// the target's km, not the caller's: 10 miles * 1.609344 = "16.09"
	if !strings.Contains(msg, "@viewer1 has 16.09 kilometres") {
		t.Errorf("expected target user's km, got %q", msg)
	}
	// other-user path looks the user up via Sessions.Find, then reads their miles
	want := []string{`Find("viewer1")`, `CurrentMiles("viewer1")`}
	if !slices.Equal(rec.Calls, want) {
		t.Errorf("expected %v, got %v", want, rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestKilometresCmd_OtherUser_NotInDB(t *testing.T) {
	app := newTestApp(video.Video{})

	// recordingSessions.FindResult defaults to users.User{} (ID == 0),
	// which mirrors pkg/users.Find's "not found" contract.
	rec := &recordingSessions{}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.kilometresCmd(context.Background(), newTestUser("caller"), []string{"ghost"})

	if !strings.Contains(out(), "I don't know them") {
		t.Errorf("expected unknown-user message, got %q", out())
	}
	if len(rec.Calls) != 1 || rec.Calls[0] != `Find("ghost")` {
		t.Errorf("expected Sessions.Find(\"ghost\") call, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestKilometresCmd_OtherUser_StripsAtSign(t *testing.T) {
	app := newTestApp(video.Video{})

	// FindResult defaults to User{} (ID == 0) — the "@ghost" arg should be
	// normalized to "ghost" before the Find call.
	rec := &recordingSessions{}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.kilometresCmd(context.Background(), newTestUser("caller"), []string{"@ghost"})

	if !strings.Contains(out(), "I don't know them") {
		t.Errorf("expected unknown-user message, got %q", out())
	}
	if len(rec.Calls) != 1 || rec.Calls[0] != `Find("ghost")` {
		t.Errorf("expected Sessions.Find(\"ghost\") with @ stripped, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- versionCmd ---

func TestVersionCmd_SaysAppVersion(t *testing.T) {
	app := newTestApp(video.Video{})
	app.Version = "v1.2.3-test"

	out, says := captureSay(t, app)

	app.versionCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.Contains(out(), "v1.2.3-test") {
		t.Errorf("expected App version in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestVersionCmd_MessageFormat(t *testing.T) {
	app := newTestApp(video.Video{})
	app.Version = "v1.2.3-test"

	out, says := captureSay(t, app)

	app.versionCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.HasPrefix(out(), "Current version is ") {
		t.Errorf("unexpected message format: %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestVersionCmd_FallsBackToDevWhenUnset(t *testing.T) {
	app := newTestApp(video.Video{})

	out, says := captureSay(t, app)

	app.versionCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.Contains(out(), "dev") {
		t.Errorf("expected 'dev' fallback in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- stateCmd ---

func TestStateCmd_SaysCurrentState(t *testing.T) {
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.stateCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.Contains(out(), "Colorado") {
		t.Errorf("expected state name in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestStateCmd_MessageFormat(t *testing.T) {
	vid := newTestVideo("Utah", 40.0, -111.0, time.Now())
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.stateCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.HasPrefix(out(), "We're in ") {
		t.Errorf("unexpected state message format: %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestStateCmd_UnknownStateSaysSo(t *testing.T) {
	vid := newTestVideo("", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.stateCmd(context.Background(), newTestUser("viewer1"), nil)

	if got := out(); got != "I don't know what state this is, sorry!" {
		t.Errorf("expected the don't-know reply, got %q", got)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- dateCmd ---

func TestDateCmd_SaysThisMomentWas(t *testing.T) {
	date := time.Date(2019, 6, 15, 18, 30, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.dateCmd(context.Background(), newTestUser("viewer1"), nil)

	msg := out()
	if !strings.HasPrefix(msg, "This moment was") {
		t.Errorf("unexpected date message: %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestDateCmd_IncludesYear(t *testing.T) {
	date := time.Date(2019, 6, 15, 18, 30, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.dateCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.Contains(out(), "2019") {
		t.Errorf("expected year 2019 in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestDateCmd_IncludesHowLongAgo(t *testing.T) {
	date := time.Date(2019, 6, 15, 18, 30, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, _ := captureSay(t, app)

	app.dateCmd(context.Background(), newTestUser("viewer1"), nil)

	msg := out()
	if !strings.Contains(msg, "years") || !strings.HasSuffix(msg, "ago)") {
		t.Errorf("expected a parenthesized years-ago suffix, got %q", msg)
	}
}

func TestDateCmd_OmitsHowLongAgoForZeroDate(t *testing.T) {
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Time{})
	app := newTestApp(vid)
	out, _ := captureSay(t, app)

	app.dateCmd(context.Background(), newTestUser("viewer1"), nil)

	if strings.Contains(out(), "ago") {
		t.Errorf("expected no ago suffix for a zero timestamp, got %q", out())
	}
}

// --- timeCmd ---

func TestTimeCmd_SaysThisMomentWas(t *testing.T) {
	date := time.Date(2019, 6, 15, 18, 30, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.timeCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.HasPrefix(out(), "This moment was") {
		t.Errorf("unexpected time message: %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestTimeCmd_IncludesAMPM(t *testing.T) {
	date := time.Date(2019, 6, 15, 18, 30, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.timeCmd(context.Background(), newTestUser("viewer1"), nil)

	msg := out()
	if !strings.Contains(msg, "am") && !strings.Contains(msg, "pm") {
		t.Errorf("expected am/pm in time output, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestTimeCmd_IncludesHowLongAgo(t *testing.T) {
	date := time.Date(2019, 6, 15, 18, 30, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, _ := captureSay(t, app)

	app.timeCmd(context.Background(), newTestUser("viewer1"), nil)

	msg := out()
	if !strings.Contains(msg, "years") || !strings.HasSuffix(msg, "ago)") {
		t.Errorf("expected a parenthesized years-ago suffix, got %q", msg)
	}
}

// --- sunsetCmd ---

func TestSunsetCmd_SaysSunset(t *testing.T) {
	// 2pm UTC in Colorado — sunset hasn't happened yet
	date := time.Date(2019, 6, 15, 20, 0, 0, 0, time.UTC)
	vid := newTestVideo("Colorado", 39.5, -105.0, date)
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.sunsetCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.Contains(out(), "Sunset on this day") {
		t.Errorf("unexpected sunset message: %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- guessCmd ---

func TestGuessCmd_NoParams_PromptsGuess(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	app.guessCmd(context.Background(), newTestUser("viewer1"), nil)

	if !strings.Contains(out(), "guess") {
		t.Errorf("expected guess prompt in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestGuessCmd_WrongGuess_SaysTryAgain(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	out, says := captureSay(t, app)

	// Wyoming != Colorado
	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Wyoming"})

	if !strings.Contains(out(), "Try again") {
		t.Errorf("expected try-again in output, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestGuessCmd_CorrectGuess_DrivesOverlayAndPlayback(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	app := newTestApp(vid)
	recOverlay := &recordingOnscreens{}
	recPlayout := &recordingPlayout{}
	recScores := &recordingScoreboards{}
	app.Onscreens = recOverlay
	app.Playout = recPlayout
	app.Scoreboards = recScores
	// Credit flag on → the guesser's username rides the timewarp overlay call.
	app.Flags = &recordingFlags{Set: map[string]bool{timewarpCreditFlagKey: true}}

	out, says := captureSay(t, app)

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Colorado"})

	msg := out()
	if !strings.Contains(msg, "@viewer1 got it") || !strings.Contains(msg, "Colorado") {
		t.Errorf("expected correct-guess chat message, got %q", msg)
	}

	// Overlay: ShowTimewarp (from a.timewarp()), crediting the guesser.
	wantOverlay := []string{`ShowTimewarp("viewer1")`}
	if len(recOverlay.Calls) != len(wantOverlay) {
		t.Fatalf("expected %d overlay calls, got %d: %v", len(wantOverlay), len(recOverlay.Calls), recOverlay.Calls)
	}
	for i, want := range wantOverlay {
		if recOverlay.Calls[i] != want {
			t.Errorf("overlay call %d: want %q, got %q", i, want, recOverlay.Calls[i])
		}
	}

	// Playout: PlayRandom fires inside a.timewarp().
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != "PlayRandom()" {
		t.Errorf("expected single PlayRandom call, got %v", recPlayout.Calls)
	}

	// The guess is scored — one credit, both boards being the adapter's business.
	if !slices.Equal(recScores.Credited, []string{"viewer1"}) {
		t.Errorf("credited = %v, want the guesser once", recScores.Credited)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestGuessCmd_CorrectGuess_FullStateName(t *testing.T) {
	settleWarpClock(t)
	// guessCmd converts 2-letter codes to long-form before comparing; pass
	// the long form directly to confirm the equality branch works without
	// the abbrev lookup.
	vid := newTestVideo("Massachusetts", 42.3, -71.0, time.Now())
	app := newTestApp(vid)
	recScores := &recordingScoreboards{}
	app.Scoreboards = recScores

	out, says := captureSay(t, app)

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Massachusetts"})

	if !strings.Contains(out(), "got it") {
		t.Errorf("expected correct-guess msg, got %q", out())
	}
	if !slices.Equal(recScores.Credited, []string{"viewer1"}) {
		t.Errorf("credited = %v, want the guesser once", recScores.Credited)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestGuessCmd_CorrectGuess_TwoLetterCode(t *testing.T) {
	settleWarpClock(t)
	// Two-letter codes get expanded via helpers.StateAbbrevToState.
	vid := newTestVideo("California", 36.7, -119.4, time.Now())
	app := newTestApp(vid)
	recScores := &recordingScoreboards{}
	app.Scoreboards = recScores

	out, says := captureSay(t, app)

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"CA"})

	if !strings.Contains(out(), "got it") {
		t.Errorf("expected correct-guess msg from CA, got %q", out())
	}
	if !slices.Equal(recScores.Credited, []string{"viewer1"}) {
		t.Errorf("credited = %v, want the guesser once", recScores.Credited)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// A miss records a guess_submitted row with the normalized guess against the
// actual state — the raw material for guess accuracy — stamped with the clip
// being guessed at. A wrong guess warps nothing, so no timewarp row.
func TestGuessCmd_MissRecordsGuessSubmitted(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	vid.ID = 77
	app := newTestApp(vid)
	rec := &recordingEvents{}
	app.Events = rec

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"WY"})

	if len(rec.Guesses) != 1 {
		t.Fatalf("guesses = %d, want 1", len(rec.Guesses))
	}
	got := rec.Guesses[0]
	if got.Username != "viewer1" || got.Guessed != "Wyoming" || got.Actual != "Colorado" || got.Correct {
		t.Errorf("guess = %+v, want viewer1 guessing Wyoming (expanded from WY) against Colorado, wrong", got)
	}
	if got.VideoID != 77 {
		t.Errorf("video id = %d, want 77", got.VideoID)
	}
	if got.TsSec == nil {
		t.Error("ts_sec = nil, want the playhead stamped")
	}
	if len(rec.Timewarps) != 0 {
		t.Errorf("timewarps = %+v, want none for a miss", rec.Timewarps)
	}
}

// A guess made after someone named the location of the same clip carries who
// gave it away and which command did — the guesser's own !location or
// another viewer's !state alike. The reveal follows the state onto the next
// clip, and stops counting once the van is somewhere else or revealWindow has
// passed.
func TestGuessCmd_StampsWhoRevealedTheAnswer(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	vid.ID = 77
	app := newTestApp(vid)
	rec := &recordingEvents{}
	app.Events = rec

	app.stateCmd(context.Background(), newTestUser("kate"), nil)
	app.guessCmd(context.Background(), newTestUser("bob"), []string{"WY"})
	app.locationCmd(context.Background(), newTestUser("bob"), nil)
	app.guessCmd(context.Background(), newTestUser("bob"), []string{"UT"})

	if len(rec.Guesses) != 2 {
		t.Fatalf("guesses = %d, want 2", len(rec.Guesses))
	}
	if r := rec.Guesses[0].Reveal; r == nil || r.By != "kate" || r.Command != "state" || r.SecsBefore < 0 {
		t.Errorf("reveal = %+v, want kate's !state", r)
	}
	if r := rec.Guesses[1].Reveal; r == nil || r.By != "bob" || r.Command != "location" {
		t.Errorf("reveal = %+v, want bob's own !location", r)
	}

	sameState := newTestVideo("Colorado", 39.6, -105.1, time.Now())
	sameState.ID = 78
	app.Video = &recordingVideo{Vid: sameState}
	app.guessCmd(context.Background(), newTestUser("bob"), []string{"WY"})
	if r := rec.Guesses[2].Reveal; r == nil || r.By != "bob" {
		t.Errorf("reveal = %+v, want bob's !location carried onto the next Colorado clip", r)
	}

	app.lastReveal.at = time.Now().Add(-revealWindow - time.Second)
	app.guessCmd(context.Background(), newTestUser("bob"), []string{"WY"})
	if r := rec.Guesses[3].Reveal; r != nil {
		t.Errorf("reveal = %+v, want none past revealWindow", r)
	}

	app.lastReveal.at = time.Now()
	next := newTestVideo("Utah", 39.3, -111.1, time.Now())
	next.ID = 79
	app.Video = &recordingVideo{Vid: next}
	app.guessCmd(context.Background(), newTestUser("bob"), []string{"WY"})
	if r := rec.Guesses[4].Reveal; r != nil {
		t.Errorf("reveal = %+v, want none once the van is in another state", r)
	}
}

// "!state California" then "!guess ca": a jump to a named state gives the
// answer away for the clip it lands on, to the jumper and to everyone in chat.
func TestGuessCmd_StampsAJumpToANamedState(t *testing.T) {
	settleWarpClock(t)
	enablePlayback(t)
	landed := newTestVideo("California", 36.7, -119.4, time.Now())
	landed.ID = 91
	landed.Slug = "2019_0615_183000_001"
	app := newTestApp(video.Video{})
	app.Playout = &recordingPlayout{}
	app.Video = &recordingVideo{RandomVid: landed, RefreshedVid: &landed}
	rec := &recordingEvents{}
	app.Events = rec

	runAsAdmin(t, func() {
		app.stateCmd(context.Background(), newAdminUser(), []string{"california"})
	})
	// bob guesses once the jump has cleared the warp timer
	setLastTimewarpTime(time.Now().Add(-30 * time.Second))
	app.guessCmd(context.Background(), newTestUser("bob"), []string{"CA"})

	if len(rec.Guesses) != 1 {
		t.Fatalf("guesses = %d, want 1", len(rec.Guesses))
	}
	if r := rec.Guesses[0].Reveal; r == nil || r.Command != "jump" || r.By == "bob" {
		t.Errorf("reveal = %+v, want the admin's jump", r)
	}
}

// A correct guess records both events: the guess itself, stamped with the
// clip it was about, and the timewarp it triggers, from that clip onto
// wherever the warp lands.
func TestGuessCmd_CorrectGuess_RecordsGuessAndTimewarp(t *testing.T) {
	settleWarpClock(t)
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Now())
	vid.ID = 77
	app := newTestApp(vid)
	rec := &recordingEvents{}
	app.Events = rec
	app.Video = &recordingVideo{Vid: vid, RefreshedVid: &video.Video{ID: 88}}

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Colorado"})

	if len(rec.Guesses) != 1 {
		t.Fatalf("guesses = %d, want 1", len(rec.Guesses))
	}
	guess := rec.Guesses[0]
	if guess.Guessed != "Colorado" || guess.Actual != "Colorado" || !guess.Correct {
		t.Errorf("guess = %+v, want a correct Colorado guess", guess)
	}
	// The guess is stamped with the clip it was about — recorded before the
	// warp moved the playhead.
	if guess.VideoID != 77 {
		t.Errorf("guess video id = %d, want 77 (the clip guessed at, not the warp target)", guess.VideoID)
	}

	if len(rec.Timewarps) != 1 {
		t.Fatalf("timewarps = %d, want 1", len(rec.Timewarps))
	}
	warp := rec.Timewarps[0]
	if warp.Username != "viewer1" || warp.Source != events.WarpSourceGuess {
		t.Errorf("warp = %+v, want viewer1 via %q", warp, events.WarpSourceGuess)
	}
	if warp.VideoID != 77 || warp.ToVideoID != 88 {
		t.Errorf("warp clips = %d -> %d, want 77 -> 88", warp.VideoID, warp.ToVideoID)
	}
}

// Footage with no known state has no right answer, so the guess is not
// recorded — an unanswerable row would only skew accuracy computed from the
// log. The chat reply already tells the viewer nothing was at stake.
func TestGuessCmd_StatelessVideo_RecordsNoGuess(t *testing.T) {
	settleWarpClock(t)
	app := newTestApp(newTestVideo("", 39.5, -105.0, time.Now()))
	rec := &recordingEvents{}
	app.Events = rec

	app.guessCmd(context.Background(), newTestUser("viewer1"), []string{"Colorado"})

	if len(rec.Guesses) != 0 {
		t.Errorf("guesses = %+v, want none against a stateless video", rec.Guesses)
	}
}

// --- middleCmd ---

// adminUser is the channel owner's login (CHANNEL_NAME in .env.testing). On
// its own it is just a name; newAdminUser carries the Broadcaster flag that
// actually opens the admin gate.
const adminUser = "test"

// --- refreshOverlaysCmd ---

func TestRefreshOverlaysCmd_AdminReportsCount(t *testing.T) {
	app := newTestApp(video.Video{})
	app.OBS = &recordingOBS{Refreshed: 3}
	out, says := captureSay(t, app)

	app.refreshOverlaysCmd(context.Background(), newAdminUser(), nil)

	if !strings.Contains(out(), "Refreshed 3 overlay") {
		t.Errorf("expected refreshed-count report, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestRefreshOverlaysCmd_ErrorIsReported(t *testing.T) {
	app := newTestApp(video.Video{})
	app.OBS = &recordingOBS{refreshErr: errors.New("obs unreachable")}
	out, says := captureSay(t, app)

	app.refreshOverlaysCmd(context.Background(), newAdminUser(), nil)

	if !strings.Contains(out(), "Couldn't refresh") {
		t.Errorf("expected failure message, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMiddleCmd_NoParams_PromptsForText(t *testing.T) {
	app := newTestApp(video.Video{})
	out, says := captureSay(t, app)

	app.middleCmd(context.Background(), newAdminUser(), nil)

	if !strings.Contains(out(), "What do you want to say") {
		t.Errorf("expected prompt, got %q", out())
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMiddleCmd_Hide_DrivesHideOverlay(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec

	out, says := captureSay(t, app)

	app.middleCmd(context.Background(), newAdminUser(), []string{"hide"})

	if !strings.Contains(out(), "Hiding the message") {
		t.Errorf("expected hide confirmation in chat, got %q", out())
	}
	if len(rec.Calls) != 1 || rec.Calls[0] != "HideMiddleText()" {
		t.Errorf("expected one HideMiddleText overlay call, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMiddleCmd_Hide_CaseInsensitive(t *testing.T) {
	// "HIDE" should be normalized to lowercase before the branch check.
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec

	app.middleCmd(context.Background(), newAdminUser(), []string{"HIDE"})

	if len(rec.Calls) != 1 || rec.Calls[0] != "HideMiddleText()" {
		t.Errorf("expected one HideMiddleText overlay call for 'HIDE', got %v", rec.Calls)
	}
}

func TestMiddleCmd_Text_DrivesShowOverlay(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec

	// Multiple words get joined with a space into the overlay text.
	app.middleCmd(context.Background(), newAdminUser(), []string{"hello", "everyone"})

	if len(rec.Calls) != 1 || rec.Calls[0] != `ShowMiddleText("hello everyone")` {
		t.Errorf("expected ShowMiddleText with joined text, got %v", rec.Calls)
	}
}

// --- lifetimeMilesLeaderboardCmd ---
//
// Reads the lifetime-miles leaderboard via Sessions.LifetimeLeaderboard().
// In production realSessions returns users.LifetimeMilesLeaderboard (the
// package-level [][]string hydrated at startup by users.InitLeaderboard);
// in tests recordingSessions.Leaderboard stages whatever data the test
// wants. No DB on the read path.

func TestLifetimeMilesLeaderboardCmd_Empty(t *testing.T) {
	app := newTestApp(video.Video{})
	// noopSessions's LifetimeLeaderboard returns nil — the test asserts
	// the empty-leaderboard header still renders cleanly.

	out, says := captureSay(t, app)

	app.lifetimeMilesLeaderboardCmd(context.Background(), newTestUser("viewer1"), nil)

	msg := out()
	if !strings.Contains(msg, "Top 0 lifetime miles") {
		t.Errorf("expected zero-size leaderboard header, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestLifetimeMilesLeaderboardCmd_WithUsers(t *testing.T) {
	app := newTestApp(video.Video{})
	recOverlay := &recordingOnscreens{}
	app.Onscreens = recOverlay

	// Stage the leaderboard via Sessions instead of mutating the package var.
	recSessions := &recordingSessions{
		Leaderboard: [][]string{
			{"viewer1", "200.0"}, {"viewer2", "150.5"}, {"viewer3", "10.0"},
		},
	}
	app.Sessions = recSessions

	out, says := captureSay(t, app)

	app.lifetimeMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	msg := out()
	if !strings.Contains(msg, "viewer1") || !strings.Contains(msg, "200.0mi") {
		t.Errorf("expected viewer1 with 200.0mi in output, got %q", msg)
	}
	if !strings.Contains(msg, "Top 3 lifetime miles") {
		t.Errorf("expected 'Top 3 lifetime miles' header, got %q", msg)
	}

	// confirm Sessions.LifetimeLeaderboard was the source
	if len(recSessions.Calls) != 1 || recSessions.Calls[0] != "LifetimeLeaderboard()" {
		t.Errorf("expected single LifetimeLeaderboard() call, got %v", recSessions.Calls)
	}

	// confirm the overlay surface was driven with the same title + row count
	if len(recOverlay.Calls) != 1 || !strings.Contains(recOverlay.Calls[0], `ShowLeaderboard("Total Miles", 3 rows)`) {
		t.Errorf("expected single ShowLeaderboard overlay call, got %v", recOverlay.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- monthlyMilesLeaderboardCmd ---
//
// The board's rows come from App.Scoreboards, so these stage rows directly and
// assert on what the command renders from them. Where those rows come from —
// the JOIN across scores, scoreboards, and users — is pkg/scoreboards' business
// and is tested there.

func TestMonthlyMilesLeaderboardCmd_RendersTopUsers(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Scoreboards = &recordingScoreboards{
		Month: "July",
		Miles: [][]string{{"viewer1", "42.5"}, {"viewer2", "12.0"}},
	}

	out, says := captureSay(t, app)

	app.monthlyMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	msg := out()
	if !strings.Contains(msg, "viewer1") || !strings.Contains(msg, "42.5") {
		t.Errorf("expected leaderboard row in output, got %q", msg)
	}
	if !strings.HasPrefix(msg, "Top 2 miles this month:") {
		t.Errorf("expected 'Top 2 miles this month:' prefix, got %q", msg)
	}
	want := `ShowLeaderboard("July Miles", 2 rows)`
	if len(rec.Calls) != 1 || !strings.Contains(rec.Calls[0], want) {
		t.Errorf("expected one ShowLeaderboard overlay call with 2 rows, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// Chat and the overlay get different lengths of the same board: the message
// still names everyone the command fetched, the overlay only the top few.
func TestMonthlyMilesLeaderboardCmd_OverlayShorterThanChat(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec

	var miles [][]string
	for i := 0; i < 10; i++ {
		miles = append(miles, []string{fmt.Sprintf("viewer%d", i), "10.0"})
	}
	app.Scoreboards = &recordingScoreboards{Month: "July", Miles: miles}

	out, says := captureSay(t, app)

	app.monthlyMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	// Counted out rather than written as the constants: the split is the
	// point, and an assertion phrased in the constants holds however they move.
	if msg := out(); !strings.HasPrefix(msg, "Top 10 miles this month:") {
		t.Errorf("expected chat to keep all ten names, got %q", msg)
	}
	want := `ShowLeaderboard("July Miles", 5 rows)`
	if len(rec.Calls) != 1 || !strings.Contains(rec.Calls[0], want) {
		t.Errorf("expected %s, got %v", want, rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// Two viewers level on miles are both first, and the viewer behind them is
// third — nobody is put ahead of an equal by an accident of row order.
func TestMonthlyMilesLeaderboardCmd_TiesShareAPlace(t *testing.T) {
	app := newTestApp(video.Video{})
	app.Onscreens = &recordingOnscreens{}
	app.Scoreboards = &recordingScoreboards{
		Month: "July",
		Miles: [][]string{{"alice", "12.0"}, {"bob", "12.0"}, {"carol", "9.0"}},
	}

	out, says := captureSay(t, app)

	app.monthlyMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	want := "1. alice (12.0mi), 1. bob (12.0mi), 3. carol (9.0mi)"
	if msg := out(); !strings.Contains(msg, want) {
		t.Errorf("expected %q, got %q", want, msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- monthlyGuessLeaderboardCmd ---

// An empty board is also what an all-zero board looks like by the time the
// command sees it — pkg/scoreboards filters the zero-scorers out (TestGuessRows
// covers that), so both cases arrive here as no rows.
func TestMonthlyGuessLeaderboardCmd_Empty_SaysNoneYet(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Scoreboards = &recordingScoreboards{} // no rows

	out, says := captureSay(t, app)

	app.monthlyGuessLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	if !strings.Contains(out(), "No one is on that leaderboard yet") {
		t.Errorf("expected empty-leaderboard message, got %q", out())
	}
	if len(rec.Calls) != 0 {
		t.Errorf("expected no overlay call when leaderboard empty, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMonthlyGuessLeaderboardCmd_RendersRankedRows(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Scoreboards = &recordingScoreboards{
		Guesses: [][]string{{"viewer1", "7"}, {"viewer2", "3"}},
	}

	out, says := captureSay(t, app)

	app.monthlyGuessLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	msg := out()
	if !strings.Contains(msg, "1. viewer1 (7)") {
		t.Errorf("expected the top row ranked first, got %q", msg)
	}
	if !strings.Contains(msg, "2. viewer2 (3)") {
		t.Errorf("expected the second row ranked second, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// The advertised count is the number of rows actually rendered, not a fixed
// leaderboardSize — the board is often shorter than the cap, and claiming
// "Top 5" over two names reads as a bug to a viewer.
func TestMonthlyGuessLeaderboardCmd_CountMatchesRowsRendered(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Scoreboards = &recordingScoreboards{
		Guesses: [][]string{{"viewer1", "5"}, {"viewer3", "2"}},
	}

	out, says := captureSay(t, app)

	app.monthlyGuessLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	msg := out()
	if !strings.Contains(msg, "Top 2 correct guesses") {
		t.Errorf("expected count to match the two rows, got %q", msg)
	}
	if !strings.Contains(msg, "viewer1") || !strings.Contains(msg, "viewer3") {
		t.Errorf("expected both rows rendered, got %q", msg)
	}
	if len(rec.Calls) != 1 {
		t.Fatalf("expected one overlay call, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- milesCmd ---
//
// Self-lookup (no params) and other-user lookup (with params) both end up
// calling user.CurrentMonthlyMiles, which runs the joined GetScore query. The
// other-user path adds a Sessions.Find on top — staged via recordingSessions.

func TestMilesCmd_OtherUser_NotInDB(t *testing.T) {
	app := newTestApp(video.Video{})

	// recordingSessions.FindResult defaults to users.User{} (ID == 0),
	// which mirrors pkg/users.Find's "not found" contract.
	rec := &recordingSessions{}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.milesCmd(context.Background(), newTestUser("caller"), []string{"ghost"})

	if !strings.Contains(out(), "I don't know them") {
		t.Errorf("expected unknown-user message, got %q", out())
	}
	if len(rec.Calls) != 1 || rec.Calls[0] != `Find("ghost")` {
		t.Errorf("expected Sessions.Find(\"ghost\") call, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMilesCmd_Self_WithMiles(t *testing.T) {
	app := newTestApp(video.Video{})
	// Stage the miles via the Sessions seam; the GetScore math behind
	// CurrentMonthlyMiles is covered in pkg/users / pkg/scoreboards.
	app.Sessions = &recordingSessions{Miles: 50.0, MonthlyMiles: 8.0}

	out, says := captureSay(t, app)

	user := &users.User{Username: "viewer1", Miles: 50.0}
	app.milesCmd(context.Background(), user, nil)

	msg := out()
	if !strings.Contains(msg, "@viewer1 has 8.00mi this month") {
		t.Errorf("expected monthly miles in self-lookup, got %q", msg)
	}
	if !strings.Contains(msg, "(50mi total)") {
		t.Errorf("expected lifetime total in self-lookup, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMilesCmd_Self_NewcomerHint(t *testing.T) {
	app := newTestApp(video.Video{})
	// Brand-new user: monthly = 0, lifetime = 0 → triggers both newcomer hints.
	app.Sessions = &recordingSessions{Miles: 0.0, MonthlyMiles: 0.0}

	out, says := captureSay(t, app)

	user := &users.User{Username: "newbie", Miles: 0.0}
	app.milesCmd(context.Background(), user, nil)

	msg := out()
	if !strings.Contains(msg, "You'll earn more miles") {
		t.Errorf("expected newcomer hint, got %q", msg)
	}
	if !strings.Contains(msg, "takes a bit for me to notice you") {
		t.Errorf("expected zero-miles-specific hint, got %q", msg)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMilesCmd_OtherUser_Found(t *testing.T) {
	app := newTestApp(video.Video{})

	// Stage Sessions.Find to return a known user, plus the miles the seam
	// reports for them (the GetScore math is covered in pkg/users).
	rec := &recordingSessions{
		FindResult:   users.User{ID: 42, Username: "viewer1", Miles: 120.0},
		Miles:        120.0,
		MonthlyMiles: 15.5,
	}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.milesCmd(context.Background(), newTestUser("caller"), []string{"viewer1"})

	msg := out()
	// monthly is 15.5, lifetime 120 → both should appear (rounded to int for total)
	if !strings.Contains(msg, "@viewer1 has 15.50mi this month") {
		t.Errorf("expected monthly miles line, got %q", msg)
	}
	if !strings.Contains(msg, "(120mi total)") {
		t.Errorf("expected lifetime miles in parens, got %q", msg)
	}
	// the other-user path looks the user up via Sessions.Find, then reads
	// their miles through the same seam.
	want := []string{`Find("viewer1")`, `CurrentMiles("viewer1")`, `CurrentMonthlyMiles("viewer1")`}
	if !slices.Equal(rec.Calls, want) {
		t.Errorf("expected %v, got %v", want, rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMilesCmd_OtherUser_StripsAtSign(t *testing.T) {
	app := newTestApp(video.Video{})

	// recordingSessions.FindResult defaults to User{} (ID == 0) — the
	// "@ghost" arg should be normalized to "ghost" before the Find call.
	rec := &recordingSessions{}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.milesCmd(context.Background(), newTestUser("caller"), []string{"@ghost"})

	if !strings.Contains(out(), "I don't know them") {
		t.Errorf("expected unknown-user message, got %q", out())
	}
	if len(rec.Calls) != 1 || rec.Calls[0] != `Find("ghost")` {
		t.Errorf("expected Sessions.Find(\"ghost\") with @ stripped, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// --- makeBotCmd / unBotCmd ---

func TestGiveMilesCmd_Admin_BadArgs_NoCorrection(t *testing.T) {
	// missing amount, then non-numeric amounts (NaN and ±Inf included) — both must bail before touching
	// Sessions (Find/CorrectMiles), so no correction is applied.
	for _, params := range [][]string{{"target"}, {"target", "notanumber"}, {"target", "nan"}, {"target", "inf"}, {"target", "-Infinity"}} {
		app := newTestApp(video.Video{})
		rec := &recordingSessions{}
		app.Sessions = rec

		app.giveMilesCmd(context.Background(), newAdminUser(), params)

		if len(rec.Calls) != 0 {
			t.Errorf("params %v: expected no Sessions calls, got %v", params, rec.Calls)
		}
	}
}

// A correction that didn't persist has no running total to report, so the reply
// has to say so rather than post a number viewers would read as authoritative.
func TestGiveMilesCmd_CorrectMilesFails_SaysFailureNotANumber(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingSessions{
		FindResult:      users.User{ID: 7, Username: "target"},
		Miles:           60,
		CorrectMilesErr: users.ErrLookupFailed,
	}
	app.Sessions = rec

	out, says := captureSay(t, app)

	app.giveMilesCmd(context.Background(), newAdminUser(), []string{"target", "50"})

	msg := out()
	if !strings.Contains(msg, "try again in a bit") {
		t.Errorf("expected a failure message, got %q", msg)
	}
	for _, unwanted := range []string{"now has", "50", "60"} {
		if strings.Contains(msg, unwanted) {
			t.Errorf("expected no total in the reply, got %q", msg)
		}
	}
	want := []string{`Find("target")`, `CorrectMiles("target", 50)`}
	if !slices.Equal(rec.Calls, want) {
		t.Errorf("expected %v, got %v", want, rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// The correction event is the append-only audit trail the miles rollups derive
// from, so it must exist exactly when the users row got the correction and
// never otherwise — an orphan event is a permanent divergence.
func TestGiveMilesCmd_CorrectionEventOnlyOnSuccess(t *testing.T) {
	t.Run("a persisted correction is reported and recorded", func(t *testing.T) {
		app := newTestApp(video.Video{})
		app.Sessions = &recordingSessions{
			FindResult: users.User{ID: 7, Username: "target"},
			Miles:      60,
		}
		rec := &recordingEvents{}
		app.Events = rec
		out, says := captureSay(t, app)

		app.giveMilesCmd(context.Background(), newAdminUser(), []string{"target", "50"})

		if msg := out(); msg != "@target now has 60.00mi" {
			t.Errorf("expected the running total in the reply, got %q", msg)
		}
		want := []recordedCorrection{{Username: "target", Delta: 50}}
		if !slices.Equal(rec.Corrections, want) {
			t.Errorf("corrections = %+v, want %+v", rec.Corrections, want)
		}
		if says() != 1 {
			t.Errorf("expected exactly one Say() call, got %d", says())
		}
	})

	t.Run("a dropped correction records nothing", func(t *testing.T) {
		app := newTestApp(video.Video{})
		app.Sessions = &recordingSessions{
			FindResult:      users.User{ID: 7, Username: "target"},
			Miles:           60,
			CorrectMilesErr: users.ErrCreateFailed,
		}
		rec := &recordingEvents{}
		app.Events = rec
		out, says := captureSay(t, app)

		app.giveMilesCmd(context.Background(), newAdminUser(), []string{"target", "50"})

		if msg := out(); strings.Contains(msg, "now has") {
			t.Errorf("expected no total in the reply, got %q", msg)
		}
		if len(rec.Corrections) != 0 {
			t.Errorf("expected no correction event, got %+v", rec.Corrections)
		}
		if says() != 1 {
			t.Errorf("expected exactly one Say() call, got %d", says())
		}
	})
}

// A clawback larger than the balance is clamped, so the event records what was
// removed (keeping the rollup in step with users.miles) and the issuer hears
// that less came off than asked.
func TestGiveMilesCmd_ClampedClawback_RecordsAppliedDelta(t *testing.T) {
	app := newTestApp(video.Video{})
	app.Sessions = &recordingSessions{
		FindResult: users.User{ID: 7, Username: "target"},
		Miles:      0,
		Applied:    -30,
	}
	rec := &recordingEvents{}
	app.Events = rec
	out, says := captureSay(t, app)

	app.giveMilesCmd(context.Background(), newAdminUser(), []string{"target", "-50"})

	if msg := out(); msg != "@target only had 30.00mi to remove, now has 0.00mi" {
		t.Errorf("expected the clamp in the reply, got %q", msg)
	}
	want := []recordedCorrection{{Username: "target", Delta: -30}}
	if !slices.Equal(rec.Corrections, want) {
		t.Errorf("corrections = %+v, want %+v", rec.Corrections, want)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

func TestMakeBotCmd_Admin_NoParams_DoesNotCallSetBot(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingSessions{}
	app.Sessions = rec

	app.makeBotCmd(context.Background(), newAdminUser(), nil)

	if len(rec.Calls) != 0 {
		t.Errorf("expected no Sessions calls without target, got %v", rec.Calls)
	}
}

func TestMakeBotCmd_Admin_FlipsToTrue(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingSessions{FindResult: users.User{ID: 7, Username: "tripbot4000"}}
	app.Sessions = rec

	app.makeBotCmd(context.Background(), newAdminUser(), []string{"tripbot4000"})

	want := `SetBot("tripbot4000", true)`
	if len(rec.Calls) != 1 || rec.Calls[0] != want {
		t.Errorf("expected %s, got %v", want, rec.Calls)
	}
}

func TestMakeBotCmd_Admin_StripsAtAndLowercases(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingSessions{}
	app.Sessions = rec

	app.makeBotCmd(context.Background(), newAdminUser(), []string{"@TripBot4000"})

	want := `SetBot("tripbot4000", true)`
	if len(rec.Calls) != 1 || rec.Calls[0] != want {
		t.Errorf("expected %s, got %v", want, rec.Calls)
	}
}

func TestMakeBotCmd_UnknownUser_SwallowsError(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingSessions{SetBotErr: gorm.ErrRecordNotFound}
	app.Sessions = rec

	// Must not panic — the handler logs and returns.
	app.makeBotCmd(context.Background(), newAdminUser(), []string{"ghost"})

	want := `SetBot("ghost", true)`
	if len(rec.Calls) != 1 || rec.Calls[0] != want {
		t.Errorf("expected one SetBot call, got %v", rec.Calls)
	}
}

func TestUnBotCmd_Admin_FlipsToFalse(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingSessions{FindResult: users.User{ID: 7, Username: "innocent"}}
	app.Sessions = rec

	app.unBotCmd(context.Background(), newAdminUser(), []string{"innocent"})

	want := `SetBot("innocent", false)`
	if len(rec.Calls) != 1 || rec.Calls[0] != want {
		t.Errorf("expected %s, got %v", want, rec.Calls)
	}
}

// --- Chatter ---

// The rotating tip set is Chatter's alone — !help lists the command surface
// instead — so this is the only place that walks the index. Successive
// posts have to differ and then wrap, or a timer firing all day either says the
// same thing all day or walks off the end.
//
// The rotation is installed rather than taken from the config so the assertion
// reads against a set it controls: enabledHelpMessages filters the config's
// tips down to the commands this App can dispatch, which is a detail this test
// has no stake in.
func TestChatter_AdvancesThroughTheRotation(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec
	app.helpMessages = []string{"first tip", "second tip"}
	app.helpIndex = 0

	for range 3 {
		app.Chatter(context.Background())
	}

	// The "/me " prefix is what renders the line as an emote on Twitch.
	want := []string{"/me first tip", "/me second tip", "/me first tip"}
	if !slices.Equal(rec.Says, want) {
		t.Errorf("posts = %q, want %q", rec.Says, want)
	}
}

// --- guessStatsCmd ---

func TestGuessStatsCmd(t *testing.T) {
	cases := []struct {
		name           string
		total, correct int64
		want           string
	}{
		{"no guesses yet", 0, 0, "hasn't guessed a state yet"},
		// The leading zero is trimmed, baseball-style.
		{"a partial record", 120, 47, "batting .392 on state guesses: 47 right out of 120."},
		// A perfect record is the one average that keeps its leading digit.
		{"perfect", 3, 3, "batting 1.000 on state guesses: 3 right out of 3."},
		{"never right", 5, 0, "batting .000 on state guesses: 0 right out of 5."},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestApp(video.Video{})
			app.Events = &recordingEvents{GuessTotal: tc.total, GuessCorrect: tc.correct}

			out, says := captureSay(t, app)
			app.guessStatsCmd(context.Background(), newTestUser("viewer1"), nil)

			if !strings.Contains(out(), tc.want) {
				t.Errorf("expected reply containing %q, got %q", tc.want, out())
			}
			if says() != 1 {
				t.Errorf("expected exactly one Say() call, got %d", says())
			}
		})
	}
}

// --- lastMonthCmd ---
//
// The frozen boards come from App.Scoreboards and the game's board from the
// guessr endpoint, so these stage both and assert on the one line chat gets.

// All three boards, each cut to the podium: the miles board is staged four
// deep to prove the chat line stops at three while the overlay keeps more.
func TestLastMonthCmd_PodiumOfThreeBoards(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("board"); got != "monthly" {
			t.Errorf("expected the monthly board, got %q", got)
		}
		if got := r.URL.Query().Get("month"); got != "2026-08" {
			t.Errorf("expected month=2026-08, got %q", got)
		}
		fmt.Fprint(w, `{"board":"monthly","period":"2026-08","rows":[["Endless Roadside",17163],["Cedar Glacier",900]]}`)
	}))
	defer srv.Close()
	swapGuessrURL(t, srv.URL)

	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Flags = &recordingFlags{Set: map[string]bool{guessrBoardFlagKey: true}}
	app.Scoreboards = &recordingScoreboards{
		LastMiles:   [][]string{{"a", "12.0"}, {"b", "11.0"}, {"c", "9.5"}, {"d", "1.0"}},
		LastGuesses: [][]string{{"x", "5"}, {"y", "4"}},
	}
	out, says := captureSay(t, app)

	app.lastMonthCmd(context.Background(), newTestUser("caller"), nil)

	want := "August final boards — Miles: 1. a (12.0mi), 2. b (11.0mi), 3. c (9.5mi); Guesses: 1. x (5), 2. y (4); Guessr: 1. Endless Roadside (17163), 2. Cedar Glacier (900)"
	if got := out(); got != want {
		t.Errorf("chat said\n%q\nwant\n%q", got, want)
	}
	if len(rec.Calls) != 1 || !strings.Contains(rec.Calls[0], `ShowLeaderboard("August Miles (final)", 4 rows)`) {
		t.Errorf("expected one final-miles overlay call with 4 rows, got %v", rec.Calls)
	}
	if says() != 1 {
		t.Errorf("expected exactly one Say() call, got %d", says())
	}
}

// Before the rollup tick has frozen the month there is no final result, and
// the command says so instead of showing the running boards — or asking the
// game, which is why the server fails the test if it is reached.
func TestLastMonthCmd_NoSnapshotYet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("fetched the guessr board with no frozen boards to show")
	}))
	defer srv.Close()
	swapGuessrURL(t, srv.URL)

	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Flags = &recordingFlags{Set: map[string]bool{guessrBoardFlagKey: true}}
	app.Scoreboards = &recordingScoreboards{}
	out, _ := captureSay(t, app)

	app.lastMonthCmd(context.Background(), newTestUser("caller"), nil)

	if want := "No final boards for August yet — they're frozen shortly after the month ends."; out() != want {
		t.Errorf("chat said %q, want %q", out(), want)
	}
	if len(rec.Calls) != 0 {
		t.Errorf("expected no overlay call, got %v", rec.Calls)
	}
}

// The unprompted month-end post says what !lastmonth answers and puts the
// final miles board on the overlay; with nothing frozen it stays silent.
func TestAnnounceLastMonth(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Flags = &recordingFlags{}
	app.Scoreboards = &recordingScoreboards{}
	out, says := captureSay(t, app)

	app.AnnounceLastMonth(context.Background())
	if says() != 0 || len(rec.Calls) != 0 {
		t.Fatalf("announced with no frozen boards: %q, overlay %v", out(), rec.Calls)
	}

	app.Scoreboards = &recordingScoreboards{LastMiles: [][]string{{"a", "12.0"}, {"b", "11.0"}}}
	app.AnnounceLastMonth(context.Background())
	if want := "🏆 August final boards — Miles: 1. a (12.0mi), 2. b (11.0mi)"; out() != want {
		t.Errorf("chat said %q, want %q", out(), want)
	}
	if len(rec.Calls) != 1 || !strings.Contains(rec.Calls[0], `ShowLeaderboard("August Miles (final)", 2 rows)`) {
		t.Errorf("expected one final-miles overlay call, got %v", rec.Calls)
	}
}

// With the guessr flag off the game is never asked and the line carries only
// tripbot's own boards.
func TestLastMonthCmd_FlagOff_SkipsGuessr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("fetched the guessr board with the flag off")
	}))
	defer srv.Close()
	swapGuessrURL(t, srv.URL)

	app := newTestApp(video.Video{})
	app.Onscreens = &recordingOnscreens{}
	app.Flags = &recordingFlags{} // every key false
	app.Scoreboards = &recordingScoreboards{LastMiles: [][]string{{"a", "12.0"}}}
	out, _ := captureSay(t, app)

	app.lastMonthCmd(context.Background(), newTestUser("caller"), nil)

	if want := "August final boards — Miles: 1. a (12.0mi)"; out() != want {
		t.Errorf("chat said %q, want %q", out(), want)
	}
}

func TestTimeCmd_ReadsThePlayheadAtTheClipsSpeed(t *testing.T) {
	// 18:30 on the camera; 10 clip-minutes into a 6x clip is an hour of road.
	vid := newTestVideo("Colorado", 39.5, -105.0, time.Date(2026, 6, 15, 18, 30, 0, 0, time.UTC))
	vid.Speed = 6
	app := newTestApp(vid)
	app.Video.(*recordingVideo).Elapsed = 10 * time.Minute
	out, _ := captureSay(t, app)

	app.timeCmd(context.Background(), newTestUser("viewer1"), nil)

	// date_filmed is the camera's wall clock, so the hour later reads 7:30pm
	// local — not 1:30pm, which is that clock misread as UTC.
	if got := out(); !strings.Contains(got, "7:30pm") {
		t.Errorf("expected the playhead's 7:30pm, got %q", got)
	}
}

func TestOnlineMilesLeaderboardCmd_RanksOnlyHumansInChat(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Sessions = &recordingSessions{
		Online: []users.User{
			{Username: "carol"},
			{Username: "alice"},
			{Username: "bob"},
			{Username: "somebot", IsBot: true},
			{Username: "dana", ExcludeFromLeaderboard: true},
			{Username: "lurker"},
		},
		MonthlyByUser: map[string]float32{
			"carol": 3, "alice": 12, "bob": 12, "somebot": 99, "dana": 50, "lurker": 0,
		},
	}

	out, _ := captureSay(t, app)
	app.onlineMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	want := "Top 3 in chat this month: 1. alice (12.0mi), 1. bob (12.0mi), 3. carol (3.0mi)"
	if got := out(); got != want {
		t.Errorf("reply = %q, want %q", got, want)
	}
	if len(rec.Calls) != 1 || rec.Calls[0] != `ShowLeaderboard("Online Now", 3 rows)` {
		t.Errorf("overlay calls = %v", rec.Calls)
	}
}

func TestOnlineMilesLeaderboardCmd_NobodyWithMiles(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingOnscreens{}
	app.Onscreens = rec
	app.Sessions = &recordingSessions{Online: []users.User{{Username: "lurker"}}}

	out, _ := captureSay(t, app)
	app.onlineMilesLeaderboardCmd(context.Background(), newTestUser("caller"), nil)

	if got := out(); got != "No one in chat has miles this month yet!" {
		t.Errorf("reply = %q", got)
	}
	if len(rec.Calls) != 0 {
		t.Errorf("an empty board went on screen: %v", rec.Calls)
	}
}
