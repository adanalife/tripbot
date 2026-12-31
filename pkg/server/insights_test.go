package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"gorm.io/gorm"
)

func TestLogQueryFailure_LevelFollowsTheCaller(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	logQueryFailure(context.Background(), "q failed", errors.New("boom"), "days", 7)
	if got := buf.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "days=7") {
		t.Errorf("live caller: got %q, want level=ERROR with days=7", got)
	}

	buf.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	logQueryFailure(ctx, "q failed", errors.New("pq: canceling statement due to user request"))
	if got := buf.String(); !strings.Contains(got, "level=WARN") {
		t.Errorf("caller gone: got %q, want level=WARN", got)
	}
}

func TestInsightsDays(t *testing.T) {
	cases := []struct {
		query string
		def   int
		want  int
	}{
		{"", 7, 7},                // absent -> default
		{"days=abc", 30, 30},      // unparseable -> default
		{"days=", 7, 7},           // empty value -> default
		{"days=0", 7, 1},          // below range -> min
		{"days=-5", 7, 1},         // negative -> min
		{"days=500", 7, 90},       // above range -> max
		{"days=30", 7, 30},        // in range -> as asked
		{"days=1", 30, 1},         // boundary min
		{"days=90", 30, 90},       // boundary max
		{"days=2.5", 30, 30},      // non-integer -> default
		{"days=7&days=90", 30, 7}, // first value wins, mux-style
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/api/insights/commands?"+c.query, nil)
		if got := insightsDays(r, c.def); got != c.want {
			t.Errorf("insightsDays(%q, %d) = %d, want %d", c.query, c.def, got, c.want)
		}
	}
}

func TestInsightsWindowDays_ZeroIsAllTime(t *testing.T) {
	cases := []struct {
		query string
		want  int
	}{
		{"", 7},        // absent -> default
		{"days=0", 0},  // all time
		{"days=-5", 0}, // below range -> all time, not a one-day window
		{"days=30", 30},
		{"days=500", 90},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/api/insights/footage?"+c.query, nil)
		if got := insightsWindowDays(r, 7); got != c.want {
			t.Errorf("insightsWindowDays(%q) = %d, want %d", c.query, got, c.want)
		}
	}
}

func TestInsightsSince(t *testing.T) {
	now := time.Now()
	if got := insightsSince(now, 0); !got.Equal(time.Unix(0, 0)) {
		t.Errorf("all time should start at the epoch, got %v", got)
	}
	// A calendar week, not 168h: across a DST change the two differ by an hour.
	since := insightsSince(now, 7)
	if d := since.Sub(now.AddDate(0, 0, -7)); d != 0 {
		t.Errorf("a 7-day window should start a calendar week ago, got %v (off by %v)", since, d)
	}
	if !insightsSince(now, 90).After(insightsSince(now, 0)) {
		t.Error("a bounded window must start after the epoch")
	}
}

// The previous board is the window of the same length ending where this one
// starts; all time keeps the epoch and stops a day short.
func TestPrevWindow(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	since, before := prevWindow(insightsSince(now, 7), now)
	if want := time.Date(2026, 2, 24, 12, 0, 0, 0, time.UTC); !since.Equal(want) {
		t.Errorf("7d since = %v, want %v", since, want)
	}
	if want := time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC); !before.Equal(want) {
		t.Errorf("7d before = %v, want %v", before, want)
	}
	since, before = prevWindow(insightsSince(now, insightsAllTime), now)
	if !since.Equal(time.Unix(0, 0)) || !before.Equal(now.Add(-24*time.Hour)) {
		t.Errorf("all time = [%v, %v), want [epoch, a day ago)", since, before)
	}
}

// prevRanks reads each row's prev_rank, -1 for an absent one.
func prevRanks[T any](rows []T, prev func(T) *int) []int {
	out := make([]int, len(rows))
	for i, r := range rows {
		out[i] = -1
		if p := prev(r); p != nil {
			out[i] = *p
		}
	}
	return out
}

func TestClipLabel(t *testing.T) {
	near := 5000.0
	far := 50000.0
	inside := 0.0
	cases := []struct {
		name  string
		state string
		city  string
		cityM *float64
		want  string
	}{
		{"inside a city", "Utah", "Moab", &inside, "Moab, Utah"},
		{"near a city", "Utah", "Moab", &near, "Moab, Utah"},
		{"city too far to claim", "Nevada", "Ely", &far, "Nevada"},
		{"city without a distance", "Nevada", "Ely", nil, "Nevada"},
		{"state only", "Utah", "", nil, "Utah"},
		{"nothing named yet", "", "", nil, ""},
		{"city without a state", "", "Moab", &inside, "Moab"},
	}
	for _, c := range cases {
		if got := clipLabel(c.state, c.city, c.cityM); got != c.want {
			t.Errorf("%s: clipLabel(%q, %q, %v) = %q, want %q",
				c.name, c.state, c.city, c.cityM, got, c.want)
		}
	}
}

// insightsGET routes one GET through the real mux registration shape and
// returns the recorder.
func insightsGET(t *testing.T, path string, handler http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	r := mux.NewRouter()
	r.Handle(strings.SplitN(path, "?", 2)[0], handler).Methods("GET")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// The empty-data contract: every list renders as [], never null — the console
// iterates these fields without null checks.
func TestCommandInsightsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/insights/commands", commandInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"days":7`, `"commands":[]`, `"refusal_reasons":[]`, `"unknown_commands":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func TestGuessInsightsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/insights/guesses", guessInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"days":30`, `"total":0`, `"correct":0`, `"revealed":0`, `"piggybacked":0`, `"players":0`, `"states":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func TestFootageInsightsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/insights/footage", footageInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"days":7`, `"clips":[]`, `"platforms":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

// seedUser inserts a users row; the insights queries join through it to
// exclude bots.
func seedUser(t *testing.T, db *gorm.DB, username string, isBot bool) {
	t.Helper()
	err := db.Exec(`INSERT INTO users (username, platform, is_bot) VALUES (?, 'twitch', ?)`,
		username, isBot).Error
	if err != nil {
		t.Fatalf("insert user %s: %v", username, err)
	}
}

// seedEvent inserts one events row with a JSON meta payload. Timestamps are
// explicit, offset from time.Now() — the queries window on now(), which is
// frozen inside the test transaction.
func seedEvent(t *testing.T, db *gorm.DB, username, event, meta string, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO events (platform, username, event, meta, date_created)
	                VALUES ('twitch', ?, ?, ?, ?)`, username, event, meta, at).Error
	if err != nil {
		t.Fatalf("insert %s event for %s: %v", event, username, err)
	}
}

func TestCommandInsightsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "cmd_alice", false)
	seedUser(t, db, "cmd_bob", false)
	seedUser(t, db, "cmd_bot", true)
	in := time.Now().Add(-1 * time.Hour)
	// Before the 7 days the board compares against, as well as its own.
	out := time.Now().Add(-15 * 24 * time.Hour)

	// !guess: three non-bot runs by two users; the bot's run and the stale run
	// must not count.
	seedEvent(t, db, "cmd_alice", "command_run", `{"command":"!guess","args":"utah"}`, in)
	seedEvent(t, db, "cmd_alice", "command_run", `{"command":"!guess","args":"ohio"}`, in.Add(time.Minute))
	seedEvent(t, db, "cmd_bob", "command_run", `{"command":"!guess","args":"utah"}`, in.Add(2*time.Minute))
	seedEvent(t, db, "cmd_bot", "command_run", `{"command":"!guess","args":"utah"}`, in)
	seedEvent(t, db, "cmd_alice", "command_run", `{"command":"!guess","args":"utah"}`, out)
	// One refusal against the same command...
	seedEvent(t, db, "cmd_alice", "command_refused", `{"command":"!guess","reason":"cooldown"}`, in)
	// ...a command that only ever gets refused (gate-heavy, runs 0)...
	seedEvent(t, db, "cmd_bob", "command_refused", `{"command":"!timewarp","reason":"sub_gate"}`, in)
	// ...and unknown tokens: one stores only the raw token in command, one
	// carries a differing typed form.
	seedEvent(t, db, "cmd_bob", "command_refused", `{"command":"!lurk","reason":"unknown"}`, in)
	seedEvent(t, db, "cmd_bob", "command_refused", `{"command":"!lurk","reason":"unknown"}`, in.Add(time.Minute))
	seedEvent(t, db, "cmd_alice", "command_refused", `{"command":"!points","typed":"!Points","reason":"unknown"}`, in)

	rec := insightsGET(t, "/api/insights/commands?days=7", commandInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got commandInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}

	if got.Days != 7 {
		t.Errorf("days = %d, want 7", got.Days)
	}
	wantCommands := []commandUsage{
		{Command: "!guess", Runs: 3, Users: 2, Refusals: 1},
		{Command: "!lurk", Runs: 0, Users: 0, Refusals: 2},
		{Command: "!points", Runs: 0, Users: 0, Refusals: 1},
		{Command: "!timewarp", Runs: 0, Users: 0, Refusals: 1},
	}
	if len(got.Commands) != len(wantCommands) {
		t.Fatalf("commands = %+v, want %+v", got.Commands, wantCommands)
	}
	// Nothing predates the window, so every command is new on the board.
	if ranks := prevRanks(got.Commands, func(c commandUsage) *int { return c.PrevRank }); !slices.Equal(ranks, []int{0, 0, 0, 0}) {
		t.Errorf("commands prev_rank = %v, want all 0 (new)", ranks)
	}
	for i := range wantCommands {
		got.Commands[i].PrevRank = nil
		if got.Commands[i] != wantCommands[i] {
			t.Errorf("commands[%d] = %+v, want %+v", i, got.Commands[i], wantCommands[i])
		}
	}

	wantReasons := []refusalReason{
		{Reason: "unknown", Count: 3},
		{Reason: "cooldown", Count: 1},
		{Reason: "sub_gate", Count: 1},
	}
	if len(got.RefusalReasons) != len(wantReasons) {
		t.Fatalf("refusal_reasons = %+v, want %+v", got.RefusalReasons, wantReasons)
	}
	for i := range wantReasons {
		if got.RefusalReasons[i] != wantReasons[i] {
			t.Errorf("refusal_reasons[%d] = %+v, want %+v", i, got.RefusalReasons[i], wantReasons[i])
		}
	}

	wantUnknown := []unknownCommand{
		{Typed: "!lurk", Count: 2},
		{Typed: "!Points", Count: 1},
	}
	if len(got.UnknownCommands) != len(wantUnknown) {
		t.Fatalf("unknown_commands = %+v, want %+v", got.UnknownCommands, wantUnknown)
	}
	for i := range wantUnknown {
		got.UnknownCommands[i].PrevRank = nil
		if got.UnknownCommands[i] != wantUnknown[i] {
			t.Errorf("unknown_commands[%d] = %+v, want %+v", i, got.UnknownCommands[i], wantUnknown[i])
		}
	}
}

// Each command list ranks against the 7 days before its own: !b overtakes !a
// this week, !c first appears this week, and the unknown !x held first.
func TestGatherCommandInsights_PrevRank(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "cmd_alice", false)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	yesterday, today := now.Add(-48*time.Hour), now.Add(-time.Hour)
	run := func(cmd string, n int, at time.Time) {
		for i := range n {
			seedEvent(t, db, "cmd_alice", "command_run", `{"command":"`+cmd+`"}`, at.Add(time.Duration(i)*time.Second))
		}
	}
	lastWeek := now.Add(-8 * 24 * time.Hour)
	for _, at := range []time.Time{lastWeek, yesterday} {
		run("!a", 3, at)
		run("!b", 1, at)
	}
	run("!b", 5, today)
	run("!c", 1, today)
	// Outside the earlier 7-day window as well as the current one.
	run("!c", 9, now.Add(-15*24*time.Hour))
	unknown := func(tok string, at time.Time) {
		seedEvent(t, db, "cmd_alice", "command_refused", `{"command":"`+tok+`","reason":"unknown"}`, at)
	}
	for _, at := range []time.Time{lastWeek, yesterday} {
		unknown("!x", at)
		unknown("!x", at.Add(time.Second))
	}
	unknown("!y", today)

	got, err := gatherCommandInsights(context.Background(), 7, unknownCommandsShown, now)
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, c := range got.Commands {
		cmds = append(cmds, c.Command)
	}
	// The unknown refusals rank on the command board too, under every run.
	if !slices.Equal(cmds, []string{"!b", "!a", "!c", "!x", "!y"}) {
		t.Fatalf("commands = %v, want !b !a !c !x !y", cmds)
	}
	if ranks := prevRanks(got.Commands, func(c commandUsage) *int { return c.PrevRank }); !slices.Equal(ranks, []int{2, 1, 0, 3, 0}) {
		t.Errorf("commands prev_rank = %v, want [2 1 0 3 0]", ranks)
	}
	if ranks := prevRanks(got.UnknownCommands, func(c unknownCommand) *int { return c.PrevRank }); !slices.Equal(ranks, []int{1, 0}) {
		t.Errorf("unknown prev_rank = %v, want [1 0] for %+v", ranks, got.UnknownCommands)
	}
}

func TestGuessInsightsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "guess_alice", false)
	seedUser(t, db, "guess_bob", false)
	seedUser(t, db, "guess_bot", true)
	in := time.Now().Add(-1 * time.Hour)
	out := time.Now().Add(-40 * 24 * time.Hour)

	// correct is a JSON boolean, the way the writer stores it.
	// alice was right after her own !location; bob after alice's !state. A
	// miss after a reveal spoiled nothing.
	seedEvent(t, db, "guess_alice", "guess_submitted", `{"guessed":"florida","actual":"florida","correct":true,"reveal":{"by":"guess_alice","command":"location","secs_before":200}}`, in)
	seedEvent(t, db, "guess_alice", "guess_submitted", `{"guessed":"georgia","actual":"florida","correct":false,"reveal":{"by":"guess_bob","command":"state","secs_before":5}}`, in.Add(time.Minute))
	seedEvent(t, db, "guess_bob", "guess_submitted", `{"guessed":"utah","actual":"utah","correct":true,"reveal":{"by":"Guess_Alice","command":"state","secs_before":9}}`, in)
	seedEvent(t, db, "guess_bob", "guess_submitted", `{"guessed":"ohio","actual":"ohio","correct":true}`, in.Add(time.Minute))
	// A bot's guess and a stale guess must not count anywhere.
	seedEvent(t, db, "guess_bot", "guess_submitted", `{"guessed":"utah","actual":"utah","correct":true}`, in)
	seedEvent(t, db, "guess_bob", "guess_submitted", `{"guessed":"idaho","actual":"idaho","correct":true}`, out)

	rec := insightsGET(t, "/api/insights/guesses", guessInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got guessInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}

	if got.Days != 30 || got.Total != 4 || got.Correct != 3 || got.Players != 2 {
		t.Errorf("totals = %+v, want days 30, total 4, correct 3, players 2", got)
	}
	if got.Revealed != 2 || got.Piggybacked != 1 {
		t.Errorf("revealed = %d, piggybacked = %d, want 2 and 1", got.Revealed, got.Piggybacked)
	}
	wantStates := []stateGuesses{
		{State: "florida", Guesses: 2, Correct: 1},
		{State: "ohio", Guesses: 1, Correct: 1},
		{State: "utah", Guesses: 1, Correct: 1},
	}
	if len(got.States) != len(wantStates) {
		t.Fatalf("states = %+v, want %+v", got.States, wantStates)
	}
	for i := range wantStates {
		got.States[i].PrevRank = nil
		if got.States[i] != wantStates[i] {
			t.Errorf("states[%d] = %+v, want %+v", i, got.States[i], wantStates[i])
		}
	}
}

// ?month=current counts from midnight on the first, whatever ?days says.
func TestGuessInsightsHandler_CurrentMonth(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "guess_alice", false)
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	seedEvent(t, db, "guess_alice", "guess_submitted", `{"guessed":"utah","actual":"utah","correct":true}`, start.Add(time.Second))
	seedEvent(t, db, "guess_alice", "guess_submitted", `{"guessed":"ohio","actual":"ohio","correct":true}`, start.Add(-time.Minute))

	rec := insightsGET(t, "/api/insights/guesses?month=current&days=90", guessInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got guessInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if got.Month != now.Format("2006-01") || got.Total != 1 || got.Correct != 1 {
		t.Errorf("got %+v, want month %s with only the in-month guess", got, now.Format("2006-01"))
	}
}

// ?month=current ranks states by correct guesses and stamps each with its
// place through the end of yesterday: utah led yesterday and is overtaken
// today, ohio held second-by-correct, and idaho first appears today.
func TestGuessInsightsHandler_CurrentMonthPrevRank(t *testing.T) {
	now := time.Now()
	if now.Day() == 1 {
		t.Skip("the first of the month has no earlier day to rank against")
	}
	db := testdb.New(t)
	seedUser(t, db, "guess_alice", false)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	earlier := time.Date(now.Year(), now.Month(), 1, 0, 0, 1, 0, now.Location())
	right := func(state string, at time.Time) {
		seedEvent(t, db, "guess_alice", "guess_submitted",
			`{"guessed":"`+state+`","actual":"`+state+`","correct":true}`, at)
	}
	right("utah", earlier)
	right("utah", earlier.Add(time.Second))
	right("ohio", earlier)
	for i := range 3 {
		right("florida", today.Add(time.Duration(i)*time.Second))
	}
	right("idaho", today)

	rec := insightsGET(t, "/api/insights/guesses?month=current", guessInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got guessInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	want := []struct {
		state string
		prev  int
	}{{"florida", 0}, {"utah", 1}, {"idaho", 0}, {"ohio", 2}}
	if len(got.States) != len(want) {
		t.Fatalf("states = %+v, want %d rows", got.States, len(want))
	}
	for i, w := range want {
		g := got.States[i]
		if g.State != w.state || g.PrevRank == nil || *g.PrevRank != w.prev {
			t.Errorf("states[%d] = %s prev %v, want %s prev %d", i, g.State, g.PrevRank, w.state, w.prev)
		}
	}
}

// guessStatePrevRanks reads the guesses board at path as "state:prev_rank"
// pairs, prev_rank -1 when absent.
func guessStatePrevRanks(t *testing.T, path string) []string {
	t.Helper()
	rec := insightsGET(t, path, guessInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got guessInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	var out []string
	for _, s := range got.States {
		prev := -1
		if s.PrevRank != nil {
			prev = *s.PrevRank
		}
		out = append(out, fmt.Sprintf("%s:%d", s.State, prev))
	}
	return out
}

// A ?days window ranks the states a day earlier over the same-length window:
// utah led then and is overtaken today, ohio held second, florida and idaho
// are new today, and a guess older than either window counts toward nothing.
func TestGuessInsightsHandler_DaysWindowPrevRank(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "guess_alice", false)
	now := time.Now()
	right := func(state string, n int, at time.Time) {
		for i := range n {
			seedEvent(t, db, "guess_alice", "guess_submitted",
				`{"guessed":"`+state+`","actual":"`+state+`","correct":true}`, at.Add(time.Duration(i)*time.Second))
		}
	}
	for _, at := range []time.Time{now.Add(-8 * 24 * time.Hour), now.Add(-48 * time.Hour)} {
		right("utah", 2, at)
		right("ohio", 1, at)
	}
	right("florida", 3, now.Add(-time.Hour))
	right("idaho", 1, now.Add(-time.Hour))
	right("nevada", 5, now.Add(-15*24*time.Hour))

	got := guessStatePrevRanks(t, "/api/insights/guesses?days=7")
	want := []string{"florida:0", "utah:1", "idaho:0", "ohio:2"}
	if !slices.Equal(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
}

// All time ranks against everything up to a day ago.
func TestGuessInsightsHandler_AllTimePrevRank(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "guess_alice", false)
	now := time.Now()
	right := func(state string, n int, at time.Time) {
		for i := range n {
			seedEvent(t, db, "guess_alice", "guess_submitted",
				`{"guessed":"`+state+`","actual":"`+state+`","correct":true}`, at.Add(time.Duration(i)*time.Second))
		}
	}
	right("utah", 2, now.Add(-200*24*time.Hour))
	right("ohio", 1, now.Add(-200*24*time.Hour))
	right("florida", 3, now.Add(-time.Hour))

	got := guessStatePrevRanks(t, "/api/insights/guesses?days=0")
	want := []string{"florida:0", "utah:1", "ohio:2"}
	if !slices.Equal(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
}

// seedVideo inserts a videos row with place columns and returns its id.
func seedVideo(t *testing.T, db *gorm.DB, slug, state, city string, cityM *float64) int {
	t.Helper()
	var id int
	err := db.Raw(`INSERT INTO videos (slug, state, city, city_m) VALUES (?, ?, NULLIF(?, ''), ?) RETURNING id`,
		slug, state, city, cityM).Scan(&id).Error
	if err != nil {
		t.Fatalf("insert video %s: %v", slug, err)
	}
	return id
}

func seedSample(t *testing.T, db *gorm.DB, videoID, count int, at time.Time) {
	t.Helper()
	seedSampleOn(t, db, "twitch", videoID, count, at)
}

func seedSampleOn(t *testing.T, db *gorm.DB, platform string, videoID, count int, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO viewer_samples (platform, count, video_id, sampled_at)
	                VALUES (?, ?, ?, ?)`, platform, count, videoID, at).Error
	if err != nil {
		t.Fatalf("insert %s sample for video %d: %v", platform, videoID, err)
	}
}

func seedPlay(t *testing.T, db *gorm.DB, videoID int, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO video_plays (platform, video_id, started_at)
	                VALUES ('twitch', ?, ?)`, videoID, at).Error
	if err != nil {
		t.Fatalf("insert play for video %d: %v", videoID, err)
	}
}

func TestFootageInsightsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	in := time.Now().Add(-1 * time.Hour)
	out := time.Now().Add(-10 * 24 * time.Hour)

	inside := 0.0
	moab := seedVideo(t, db, "insights_clip_moab", "Utah", "Moab", &inside)
	nevada := seedVideo(t, db, "insights_clip_nv", "Nevada", "", nil)
	sparse := seedVideo(t, db, "insights_clip_sparse", "Idaho", "", nil)

	// moab: three in-window samples averaging 1.666… (rounds to 1.7); the
	// stale sample must count toward nothing.
	for i, n := range []int{1, 2, 2} {
		seedSample(t, db, moab, n, in.Add(time.Duration(i)*time.Minute))
	}
	seedSample(t, db, moab, 99, out)
	// nevada: four samples, avg 7.0 — sorts first.
	for i, n := range []int{5, 6, 7, 10} {
		seedSample(t, db, nevada, n, in.Add(time.Duration(i)*time.Minute))
	}
	// sparse: two samples, under the minimum — excluded entirely.
	seedSample(t, db, sparse, 3, in)
	seedSample(t, db, sparse, 3, in.Add(time.Minute))

	// moab aired twice in-window (the stale play doesn't count); nevada's
	// plays all predate the window, but its samples still report it.
	seedPlay(t, db, moab, in)
	seedPlay(t, db, moab, in.Add(30*time.Minute))
	seedPlay(t, db, moab, out)
	seedPlay(t, db, nevada, out)

	rec := insightsGET(t, "/api/insights/footage", footageInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got footageInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}

	if got.Days != 7 {
		t.Errorf("days = %d, want 7", got.Days)
	}
	// Neither clip cleared the sample bar a day earlier, so both are new.
	zero := 0
	want := []clipInsight{
		{VideoID: nevada, Label: "Nevada", Plays: 0, AvgChatters: 7.0, MaxChatters: 10, Samples: 4, PrevRank: &zero},
		{VideoID: moab, Label: "Moab, Utah", Plays: 2, AvgChatters: 1.7, MaxChatters: 2, Samples: 3, PrevRank: &zero},
	}
	if len(got.Clips) != len(want) {
		t.Fatalf("clips = %+v, want %+v", got.Clips, want)
	}
	for i := range want {
		// The seeds above carry none of the later columns, so every pointer
		// field must come back null — a 0 there would claim nobody watched.
		if !sameClip(got.Clips[i], want[i]) {
			t.Errorf("clips[%d] = %s, want %s", i, clipJSON(t, got.Clips[i]), clipJSON(t, want[i]))
		}
	}
}

// days=0 reads the whole history: a clip whose every sample predates any
// bounded window still reports, and the response says which window it is.
func TestFootageInsightsHandler_AllTime(t *testing.T) {
	db := testdb.New(t)
	old := time.Now().Add(-200 * 24 * time.Hour)
	clip := seedVideo(t, db, "insights_clip_old", "Oregon", "", nil)
	for i, n := range []int{2, 3, 4} {
		seedSample(t, db, clip, n, old.Add(time.Duration(i)*time.Minute))
	}
	seedPlay(t, db, clip, old)

	decode := func(rec *httptest.ResponseRecorder) footageInsightsResponse {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		var got footageInsightsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v\n%s", err, rec.Body.String())
		}
		return got
	}

	bounded := decode(insightsGET(t, "/api/insights/footage?days=90", footageInsightsHandler))
	if bounded.Days != 90 || len(bounded.Clips) != 0 {
		t.Errorf("90d: days = %d, clips = %+v; want 90 and none", bounded.Days, bounded.Clips)
	}
	all := decode(insightsGET(t, "/api/insights/footage?days=0", footageInsightsHandler))
	if all.Days != 0 {
		t.Errorf("all time: days = %d, want 0", all.Days)
	}
	if len(all.Clips) != 1 || all.Clips[0].VideoID != clip || all.Clips[0].Plays != 1 {
		t.Errorf("all time: clips = %s, want the 200-day-old clip with its one play", clipJSON(t, all.Clips[0]))
	}
}

// An all-time board's previous ranking is everything up to a day ago: the
// Nevada clip led then and is overtaken by Utah's busy hour today, and the
// Idaho clip first clears the sample bar today.
func TestGatherFootageInsights_AllTimePrevRank(t *testing.T) {
	db := testdb.New(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	old, today := now.Add(-100*24*time.Hour), now.Add(-time.Hour)
	nevada := seedVideo(t, db, "insights_prev_nv", "Nevada", "", nil)
	utah := seedVideo(t, db, "insights_prev_ut", "Utah", "", nil)
	idaho := seedVideo(t, db, "insights_prev_id", "Idaho", "", nil)
	for i := range 3 {
		at := time.Duration(i) * time.Minute
		seedSample(t, db, nevada, 5, old.Add(at))
		seedSample(t, db, utah, 2, old.Add(at))
		seedSample(t, db, utah, 20, today.Add(at))
		seedSample(t, db, idaho, 1, today.Add(at))
	}

	got, err := gatherFootageInsights(context.Background(), insightsAllTime, now)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, c := range got.Clips {
		ids = append(ids, c.VideoID)
	}
	if !slices.Equal(ids, []int{utah, nevada, idaho}) {
		t.Fatalf("clips = %v, want utah %d, nevada %d, idaho %d", ids, utah, nevada, idaho)
	}
	if ranks := prevRanks(got.Clips, func(c clipInsight) *int { return c.PrevRank }); !slices.Equal(ranks, []int{2, 1, 0}) {
		t.Errorf("clips prev_rank = %v, want [2 1 0]", ranks)
	}
}

// sameClip compares two clips through their JSON, since the pointer fields
// make == compare addresses.
func sameClip(a, b clipInsight) bool {
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return string(aj) == string(bj)
}

func clipJSON(t *testing.T, c clipInsight) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestFootageInsightsHandler_AudienceColumns covers the columns that arrived
// after the table: viewers and live (migration 047), chat_messages (051) and
// ended_at (050). An offline tick's viewers stay out of the average, a tick
// with no chat counter stays out of the rate, and an open play — a restart
// mid-clip — stays out of the mean airing rather than reading as endless.
func TestFootageInsightsHandler_AudienceColumns(t *testing.T) {
	db := testdb.New(t)
	in := time.Now().Add(-1 * time.Hour)
	clip := seedVideo(t, db, "insights_clip_audience", "Utah", "", nil)

	live, offline := true, false
	ten, twenty, huge := 10, 20, 999
	seedSampleFull(t, db, clip, 2, &ten, &live, in)
	seedSampleFull(t, db, clip, 2, &twenty, &live, in.Add(time.Minute))
	seedSampleFull(t, db, clip, 2, &huge, &offline, in.Add(2*time.Minute))
	// Two ticks carried a chat counter (3 and 5 messages); the third did not.
	if err := db.Exec(`UPDATE viewer_samples SET chat_messages = 3 WHERE video_id = ? AND sampled_at = ?`, clip, in).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`UPDATE viewer_samples SET chat_messages = 5 WHERE video_id = ? AND sampled_at = ?`, clip, in.Add(time.Minute)).Error; err != nil {
		t.Fatal(err)
	}

	// Two closed plays of 120s and 180s, and one left open by a restart.
	e1, e2 := in.Add(120*time.Second), in.Add(10*time.Minute+180*time.Second)
	seedClosedPlay(t, db, clip, in, &e1)
	seedClosedPlay(t, db, clip, in.Add(10*time.Minute), &e2)
	seedClosedPlay(t, db, clip, in.Add(20*time.Minute), nil)

	rec := insightsGET(t, "/api/insights/footage", footageInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got footageInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if len(got.Clips) != 1 {
		t.Fatalf("clips = %+v, want one", got.Clips)
	}
	c := got.Clips[0]
	if c.AvgViewers == nil || *c.AvgViewers != 15 {
		t.Errorf("avg_viewers = %v, want 15 — the offline 999 must be excluded", c.AvgViewers)
	}
	if c.MaxViewers == nil || *c.MaxViewers != 20 {
		t.Errorf("max_viewers = %v, want 20", c.MaxViewers)
	}
	if c.ChatPerMin == nil || *c.ChatPerMin != 4 {
		t.Errorf("chat_per_min = %v, want 4 — the tick with no counter must not count", c.ChatPerMin)
	}
	if c.Plays != 3 || c.ClosedPlays != 2 {
		t.Errorf("plays = %d closed = %d, want 3 and 2", c.Plays, c.ClosedPlays)
	}
	if c.AvgPlayedSeconds == nil || *c.AvgPlayedSeconds != 150 {
		t.Errorf("avg_played_seconds = %v, want 150 — the open play must stay out", c.AvgPlayedSeconds)
	}
}

// TestFootageInsightsHandler_PlatformsAreObserved is the honesty check on the
// chatter figures. They read as fleet-wide and are not: a platform running
// bot-less samples no chatters, so it contributes nothing to the average and
// nothing says so. The list is derived from the rows rather than declared, so
// it cannot go stale the way a hardcoded "twitch-only" note would.
func TestFootageInsightsHandler_PlatformsAreObserved(t *testing.T) {
	db := testdb.New(t)
	in := time.Now().Add(-1 * time.Hour)
	stale := time.Now().Add(-10 * 24 * time.Hour)
	clip := seedVideo(t, db, "insights_clip_platforms", "Utah", "", nil)

	for i, n := range []int{1, 2, 3} {
		seedSample(t, db, clip, n, in.Add(time.Duration(i)*time.Minute))
	}
	// Out of the window: a platform that used to sample must not still be
	// claimed as feeding these numbers.
	seedSampleOn(t, db, "youtube", clip, 4, stale)

	if got := footagePlatforms(t); !slices.Equal(got, []string{"twitch"}) {
		t.Fatalf("platforms = %v, want [twitch] — only twitch sampled in-window", got)
	}

	// One in-window youtube sample, and the list has to grow on its own. It is
	// deliberately below footageMinSamples: the question this answers is which
	// chats were being sampled at all, not which clips cleared the bar.
	seedSampleOn(t, db, "youtube", clip, 4, in)
	if got := footagePlatforms(t); !slices.Equal(got, []string{"twitch", "youtube"}) {
		t.Fatalf("platforms = %v, want [twitch youtube]", got)
	}
}

// seedAudienceSample inserts the row an instance that tracks no chatters
// writes: viewers and live, and a NULL chatter total.
func seedAudienceSample(t *testing.T, db *gorm.DB, platform string, videoID, viewers int, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO viewer_samples (platform, count, video_id, viewers, live, sampled_at)
		VALUES (?, NULL, ?, ?, true, ?)`, platform, videoID, viewers, at).Error
	if err != nil {
		t.Fatalf("seed audience sample: %v", err)
	}
}

// Audience-only rows feed the viewer figures and leave the chatter ones alone:
// they are not an empty chat, so they must not pull a chatter average down,
// rank above a clip chat reacted to, or be named among the chats sampled.
func TestFootageInsightsHandler_AudienceOnlyRowsLeaveChatterFiguresAlone(t *testing.T) {
	db := testdb.New(t)
	in := time.Now().Add(-1 * time.Hour)
	both := seedVideo(t, db, "insights_clip_both", "Utah", "", nil)
	watched := seedVideo(t, db, "insights_clip_watched", "Nevada", "", nil)

	for i, n := range []int{2, 4, 6} {
		seedSample(t, db, both, n, in.Add(time.Duration(i)*time.Minute))
		seedAudienceSample(t, db, "youtube", both, 10, in.Add(time.Duration(i)*time.Minute))
		seedAudienceSample(t, db, "youtube", watched, 30, in.Add(time.Duration(i)*time.Minute))
	}

	rec := insightsGET(t, "/api/insights/footage", footageInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got footageInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if len(got.Clips) != 2 || got.Clips[0].VideoID != both || got.Clips[1].VideoID != watched {
		t.Fatalf("clips = %+v, want the clip chat counted first, the audience-only clip last", got.Clips)
	}
	if c := got.Clips[0]; c.AvgChatters != 4.0 || c.MaxChatters != 6 {
		t.Errorf("chatters = avg %v max %d, want 4 and 6 — the NULL rows are not zeros", c.AvgChatters, c.MaxChatters)
	}
	if c := got.Clips[1]; c.AvgChatters != 0 || c.AvgViewers == nil || *c.AvgViewers != 30 {
		t.Errorf("audience-only clip = %s, want 0 chatters and 30 viewers", clipJSON(t, c))
	}
	if !slices.Equal(got.Platforms, []string{"twitch"}) {
		t.Errorf("platforms = %v, want [twitch] — youtube counted no chatters", got.Platforms)
	}
}

func footagePlatforms(t *testing.T) []string {
	t.Helper()
	rec := insightsGET(t, "/api/insights/footage", footageInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got footageInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	return got.Platforms
}

// seedSampleFull inserts a viewer_samples row carrying the migration-047
// audience columns, which seedSample leaves NULL.
func seedSampleFull(t *testing.T, db *gorm.DB, videoID, chatters int, viewers *int, live *bool, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO viewer_samples (platform, count, video_id, viewers, live, sampled_at)
	                VALUES ('twitch', ?, ?, ?, ?, ?)`, chatters, videoID, viewers, live, at).Error
	if err != nil {
		t.Fatalf("insert full sample for video %d: %v", videoID, err)
	}
}

// seedClosedPlay inserts a video_plays row with an observed end, which is
// what the region rollup can sum airtime from. A nil ended leaves the row
// open, mirroring a restart mid-clip.
func seedClosedPlay(t *testing.T, db *gorm.DB, videoID int, started time.Time, ended *time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO video_plays (platform, video_id, started_at, ended_at)
	                VALUES ('twitch', ?, ?, ?)`, videoID, started, ended).Error
	if err != nil {
		t.Fatalf("insert closed play for video %d: %v", videoID, err)
	}
}

// seedAiringEvent inserts a login/logout stamped with the clip that was
// airing — the migration-044 columns that make the churn join a GROUP BY.
func seedAiringEvent(t *testing.T, db *gorm.DB, username, event string, videoID int, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO events (platform, username, event, video_id, date_created)
	                VALUES ('twitch', ?, ?, ?, ?)`, username, event, videoID, at).Error
	if err != nil {
		t.Fatalf("insert airing %s for %s: %v", event, username, err)
	}
}

func TestRegionInsightsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/insights/regions", regionInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"days":30`, `"regions":[]`, `"platforms":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func regionInsights(t *testing.T, path string) regionInsightsResponse {
	t.Helper()
	rec := insightsGET(t, path, regionInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got regionInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	return got
}

func TestRegionInsightsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "reg_alice", false)
	seedUser(t, db, "reg_bob", false)
	seedUser(t, db, "reg_bot", true)

	in := time.Now().Add(-1 * time.Hour)
	out := time.Now().Add(-40 * 24 * time.Hour)

	utah := seedVideo(t, db, "insights_region_ut", "Utah", "", nil)
	nevada := seedVideo(t, db, "insights_region_nv", "Nevada", "", nil)
	idaho := seedVideo(t, db, "insights_region_id", "Idaho", "", nil)
	// A clip the geocode pass has not named yet: it must not become a state
	// called "" in the report.
	unnamed := seedVideo(t, db, "insights_region_none", "", "", nil)

	live, offline := true, false
	ten, twenty, five, huge := 10, 20, 5, 999

	// Utah: twelve live samples averaging 15 viewers, plus one offline tick
	// whose 999 viewers must not touch the average.
	for i := 0; i < 6; i++ {
		seedSampleFull(t, db, utah, 2, &ten, &live, in.Add(time.Duration(i)*time.Minute))
		seedSampleFull(t, db, utah, 2, &twenty, &live, in.Add(time.Duration(6+i)*time.Minute))
	}
	seedSampleFull(t, db, utah, 500, &huge, &offline, in.Add(20*time.Minute))
	// Nevada: twelve live samples at five viewers.
	for i := 0; i < 12; i++ {
		seedSampleFull(t, db, nevada, 1, &five, &live, in.Add(time.Duration(i)*time.Minute))
	}
	// Idaho: under regionMinSamples, so it drops out entirely.
	for i := 0; i < 5; i++ {
		seedSampleFull(t, db, idaho, 9, &twenty, &live, in.Add(time.Duration(i)*time.Minute))
	}
	// The unnamed clip clears the sample bar and still must not appear.
	for i := 0; i < 12; i++ {
		seedSampleFull(t, db, unnamed, 9, &twenty, &live, in.Add(time.Duration(i)*time.Minute))
	}
	// Out of window: must count toward nothing.
	seedSampleFull(t, db, utah, 400, &huge, &live, out)

	// Utah aired two closed hours plus one play still open at the end of the
	// window; Nevada aired two closed hours in one play.
	utahEnd1 := in.Add(time.Hour)
	utahEnd2 := in.Add(2 * time.Hour)
	seedClosedPlay(t, db, utah, in, &utahEnd1)
	seedClosedPlay(t, db, utah, in.Add(time.Hour), &utahEnd2)
	seedClosedPlay(t, db, utah, in.Add(2*time.Hour), nil)
	nevadaEnd := in.Add(2 * time.Hour)
	seedClosedPlay(t, db, nevada, in, &nevadaEnd)
	// A stale play must not add airtime to the window.
	staleEnd := out.Add(time.Hour)
	seedClosedPlay(t, db, nevada, out, &staleEnd)

	// Utah churn: eight joins, two leaves -> net 6 over 2h = 3.00/h.
	for i := 0; i < 8; i++ {
		seedAiringEvent(t, db, "reg_alice", "login", utah, in.Add(time.Duration(i)*time.Minute))
	}
	for i := 0; i < 2; i++ {
		seedAiringEvent(t, db, "reg_alice", "logout", utah, in.Add(time.Duration(30+i)*time.Minute))
	}
	// A bot's arrival is not audience, and a stale join is not in-window.
	seedAiringEvent(t, db, "reg_bot", "login", utah, in)
	seedAiringEvent(t, db, "reg_alice", "login", utah, out)
	// Nevada churn: three joins, one leave -> net 2 over 2h = 1.00/h.
	for i := 0; i < 3; i++ {
		seedAiringEvent(t, db, "reg_bob", "login", nevada, in.Add(time.Duration(i)*time.Minute))
	}
	seedAiringEvent(t, db, "reg_bob", "logout", nevada, in.Add(10*time.Minute))

	got := regionInsights(t, "/api/insights/regions")
	if got.Days != 30 {
		t.Errorf("days = %d, want 30", got.Days)
	}
	if len(got.Regions) != 2 {
		t.Fatalf("regions = %+v, want exactly Utah and Nevada", got.Regions)
	}
	// Ordered by net_per_hour: Utah's 3.00/h beats Nevada's 1.00/h even
	// though both aired the same two hours.
	ut, nv := got.Regions[0], got.Regions[1]
	if ut.State != "Utah" || nv.State != "Nevada" {
		t.Fatalf("order = %q, %q, want Utah then Nevada", ut.State, nv.State)
	}
	if ut.Plays != 3 || ut.ClosedPlays != 2 || ut.AirtimeHours != 2.0 {
		t.Errorf("utah airtime = plays %d closed %d hours %v, want 3/2/2", ut.Plays, ut.ClosedPlays, ut.AirtimeHours)
	}
	if ut.Samples != 13 || ut.LiveSamples != 12 {
		t.Errorf("utah samples = %d (%d live), want 13 (12 live)", ut.Samples, ut.LiveSamples)
	}
	if ut.AvgViewers == nil || *ut.AvgViewers != 15.0 {
		t.Errorf("utah avg_viewers = %v, want 15 — the offline 999 must be excluded", ut.AvgViewers)
	}
	if ut.MaxViewers == nil || *ut.MaxViewers != 20 {
		t.Errorf("utah max_viewers = %v, want 20", ut.MaxViewers)
	}
	if ut.AvgChatters != 2.0 {
		t.Errorf("utah avg_chatters = %v, want 2", ut.AvgChatters)
	}
	if ut.Joins != 8 || ut.Leaves != 2 || ut.Net != 6 {
		t.Errorf("utah churn = %d/%d net %d, want 8/2 net 6 (bot and stale excluded)", ut.Joins, ut.Leaves, ut.Net)
	}
	if ut.NetPerHour == nil || *ut.NetPerHour != 3.0 {
		t.Errorf("utah net_per_hour = %v, want 3", ut.NetPerHour)
	}
	if nv.AirtimeHours != 2.0 || nv.Net != 2 || nv.NetPerHour == nil || *nv.NetPerHour != 1.0 {
		t.Errorf("nevada = hours %v net %d per-hour %v, want 2/2/1", nv.AirtimeHours, nv.Net, nv.NetPerHour)
	}
	if !slices.Equal(got.Platforms, []string{"twitch"}) {
		t.Errorf("platforms = %v, want [twitch]", got.Platforms)
	}
}

// The regions board ranks against the 30 days before its own. With no closed
// airtime every net_per_hour is null, so the order falls to viewers: Nevada's
// busy hour today lifts it past Utah, and Oregon is new this window.
func TestGatherRegionInsights_PrevRank(t *testing.T) {
	db := testdb.New(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	yesterday, today := now.Add(-48*time.Hour), now.Add(-time.Hour)
	utah := seedVideo(t, db, "insights_prev_region_ut", "Utah", "", nil)
	nevada := seedVideo(t, db, "insights_prev_region_nv", "Nevada", "", nil)
	oregon := seedVideo(t, db, "insights_prev_region_or", "Oregon", "", nil)
	live := true
	five, ten, twenty, fifty := 5, 10, 20, 50
	for i := range regionMinSamples {
		at := time.Duration(i) * time.Minute
		for _, day := range []time.Time{now.Add(-40 * 24 * time.Hour), yesterday} {
			seedSampleFull(t, db, utah, 1, &twenty, &live, day.Add(at))
			seedSampleFull(t, db, nevada, 1, &ten, &live, day.Add(at))
		}
		seedSampleFull(t, db, nevada, 1, &fifty, &live, today.Add(at))
		seedSampleFull(t, db, oregon, 1, &five, &live, today.Add(at))
	}

	got, err := gatherRegionInsights(context.Background(), 30, now)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, r := range got.Regions {
		states = append(states, r.State)
	}
	if !slices.Equal(states, []string{"Nevada", "Utah", "Oregon"}) {
		t.Fatalf("regions = %v, want Nevada Utah Oregon", states)
	}
	if ranks := prevRanks(got.Regions, func(r regionInsight) *int { return r.PrevRank }); !slices.Equal(ranks, []int{2, 1, 0}) {
		t.Errorf("regions prev_rank = %v, want [2 1 0]", ranks)
	}
}

// The rollup has to keep working on history written before migration 047 added
// viewer_samples.viewers / .live. Filtering on live strictly would discard
// every earlier tick and return an empty report on a window that reaches back
// past the migration — so the query treats NULL as "nobody reported" rather
// than as "offline", and says so through live_samples. This test is what fails
// if someone tightens `live IS NOT FALSE` to `live`.
func TestRegionInsightsHandler_ReportsRowsPredatingTheAudienceColumns(t *testing.T) {
	db := testdb.New(t)
	in := time.Now().Add(-1 * time.Hour)
	clip := seedVideo(t, db, "insights_region_legacy", "Wyoming", "", nil)

	// Twelve pre-047 ticks: chatters only, no viewers, no live flag.
	for i := 0; i < 12; i++ {
		seedSample(t, db, clip, 3, in.Add(time.Duration(i)*time.Minute))
	}
	end := in.Add(time.Hour)
	seedClosedPlay(t, db, clip, in, &end)

	got := regionInsights(t, "/api/insights/regions")
	if len(got.Regions) != 1 {
		t.Fatalf("regions = %+v, want Wyoming to report from chatter-only history", got.Regions)
	}
	r := got.Regions[0]
	if r.Samples != 12 {
		t.Errorf("samples = %d, want 12", r.Samples)
	}
	if r.LiveSamples != 0 {
		t.Errorf("live_samples = %d, want 0 — no tick vouched for being live", r.LiveSamples)
	}
	if r.AvgViewers != nil || r.MaxViewers != nil {
		t.Errorf("avg/max viewers = %v/%v, want null — no tick carried a viewer count", r.AvgViewers, r.MaxViewers)
	}
	if r.AvgChatters != 3.0 {
		t.Errorf("avg_chatters = %v, want 3 — the one series with history", r.AvgChatters)
	}
}

// A window with samples but no closed play has no airtime to divide by, and
// the rate must read null rather than zero or an infinity.
func TestRegionInsightsHandler_NullRateWithoutClosedAirtime(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "reg_open", false)
	in := time.Now().Add(-1 * time.Hour)
	clip := seedVideo(t, db, "insights_region_open", "Montana", "", nil)

	live := true
	five := 5
	for i := 0; i < 12; i++ {
		seedSampleFull(t, db, clip, 1, &five, &live, in.Add(time.Duration(i)*time.Minute))
	}
	seedClosedPlay(t, db, clip, in, nil) // never observed ending
	seedAiringEvent(t, db, "reg_open", "login", clip, in)

	got := regionInsights(t, "/api/insights/regions")
	if len(got.Regions) != 1 {
		t.Fatalf("regions = %+v, want Montana", got.Regions)
	}
	r := got.Regions[0]
	if r.Plays != 1 || r.ClosedPlays != 0 || r.AirtimeHours != 0 {
		t.Errorf("airtime = plays %d closed %d hours %v, want 1/0/0", r.Plays, r.ClosedPlays, r.AirtimeHours)
	}
	if r.Net != 1 {
		t.Errorf("net = %d, want 1", r.Net)
	}
	if r.NetPerHour != nil {
		t.Errorf("net_per_hour = %v, want null — no airtime to divide by", r.NetPerHour)
	}
}

func TestViewerSeriesStep(t *testing.T) {
	cases := map[int]int{1: 60, 6: 60, 24: 360, 168: 2520}
	for hours, want := range cases {
		if got := viewerSeriesStep(hours); got != want {
			t.Errorf("viewerSeriesStep(%d) = %d, want %d", hours, got, want)
		}
	}
}

func TestViewerSeriesHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/insights/viewers", viewerSeriesHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"hours":24`, `"step":360`, `"series":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

// seedTick inserts one platform's ~61s sample as the audience columns record
// it: the concurrent-viewer reading, whether the channel was live, and the
// chat messages that arrived in the tick. Any of the three may be nil.
func seedTick(t *testing.T, db *gorm.DB, platform string, viewers *int, live *bool, chat *int, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO viewer_samples (platform, count, viewers, live, chat_messages, sampled_at)
	                VALUES (?, 0, ?, ?, ?, ?)`, platform, viewers, live, chat, at).Error
	if err != nil {
		t.Fatalf("insert %s tick: %v", platform, err)
	}
}

func TestViewerSeriesHandler_Buckets(t *testing.T) {
	db := testdb.New(t)
	live, offline := true, false
	ten, twenty, none := 10, 20, 0
	three, five := 3, 5
	// A one-hour window has 60-second buckets; anchor every tick to the start
	// of a bucket so which bucket it lands in is not a matter of luck.
	bucket := time.Unix(time.Now().Add(-30*time.Minute).Unix()/60*60, 0)

	// twitch: two live ticks in one bucket average 15 viewers and total 8
	// messages; an offline tick in the next bucket keeps its chat but its
	// viewers stay out of the mean, so that bucket's viewers read null.
	seedTick(t, db, "twitch", &ten, &live, &three, bucket)
	seedTick(t, db, "twitch", &twenty, &live, &five, bucket.Add(20*time.Second))
	seedTick(t, db, "twitch", &none, &offline, &three, bucket.Add(time.Minute))
	// youtube: one tick with no counters wired at all — a point of nulls.
	seedTick(t, db, "youtube", nil, nil, nil, bucket)
	// A tick outside the window counts toward nothing.
	seedTick(t, db, "twitch", &twenty, &live, &five, time.Now().Add(-2*time.Hour))

	rec := insightsGET(t, "/api/insights/viewers?hours=1", viewerSeriesHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got viewerSeriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if got.Hours != 1 || got.Step != 60 {
		t.Errorf("hours/step = %d/%d, want 1/60", got.Hours, got.Step)
	}
	if len(got.Series) != 2 || got.Series[0].Platform != "twitch" || got.Series[1].Platform != "youtube" {
		t.Fatalf("series = %+v, want twitch then youtube", got.Series)
	}
	fifteen, eight, thr := 15.0, int64(8), int64(3)
	want := []viewerPoint{
		{T: bucket.Unix(), Viewers: &fifteen, Chat: &eight},
		{T: bucket.Unix() + 60, Viewers: nil, Chat: &thr},
	}
	if diff := pointsDiff(got.Series[0].Points, want); diff != "" {
		t.Errorf("twitch points: %s", diff)
	}
	if diff := pointsDiff(got.Series[1].Points, []viewerPoint{{T: bucket.Unix()}}); diff != "" {
		t.Errorf("youtube points: %s", diff)
	}
}

// pointsDiff compares two point lists by value, pointers included; "" when equal.
func pointsDiff(got, want []viewerPoint) string {
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		return "got " + string(g) + ", want " + string(w)
	}
	return ""
}

// seedSession inserts a login and, when minutes >= 0, the logout sharing its
// session_id. A negative minutes leaves the login open.
func seedSession(t *testing.T, db *gorm.DB, platform, username string, at time.Time, minutes float64) {
	t.Helper()
	id := uuid.New()
	insert := `INSERT INTO events (platform, username, event, session_id, date_created) VALUES (?, ?, ?, ?, ?)`
	if err := db.Exec(insert, platform, username, "login", id, at).Error; err != nil {
		t.Fatalf("insert login: %v", err)
	}
	if minutes < 0 {
		return
	}
	out := at.Add(time.Duration(minutes * float64(time.Minute)))
	if err := db.Exec(insert, platform, username, "logout", id, out).Error; err != nil {
		t.Fatalf("insert logout: %v", err)
	}
}

func TestSessionInsightsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/insights/sessions", sessionInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"days":7`, `"platforms":[]`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("body missing %s: %s", want, rec.Body.String())
		}
	}
}

func TestSessionInsightsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "ses_alice", false)
	seedUser(t, db, "ses_bob", false)
	seedUser(t, db, "ses_bot", true)
	if err := db.Exec(`INSERT INTO users (username, platform, is_bot) VALUES ('ses_yt', 'youtube', false)`).Error; err != nil {
		t.Fatalf("insert youtube user: %v", err)
	}
	day := time.Now().Add(-24 * time.Hour)

	// Five twitch visits, one per bucket boundary side: 2, 10, 20, 60, 180 min.
	for i, m := range []float64{2, 10, 20, 60, 180} {
		who := "ses_alice"
		if i%2 == 1 {
			who = "ses_bob"
		}
		seedSession(t, db, "twitch", who, day.Add(time.Duration(i)*time.Hour), m)
	}
	// Left out: a bot's visit, an open login, and a visit older than the window.
	seedSession(t, db, "twitch", "ses_bot", day, 500)
	seedSession(t, db, "twitch", "ses_alice", day, -1)
	seedSession(t, db, "twitch", "ses_alice", time.Now().Add(-10*24*time.Hour), 45)
	// A second platform keeps its own row, and a visit past 24h counts.
	seedSession(t, db, "youtube", "ses_yt", day.Add(-3*24*time.Hour), 26*60)

	rec := insightsGET(t, "/api/insights/sessions", sessionInsightsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got sessionInsightsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	want := sessionInsightsResponse{Days: 7, Platforms: []sessionStats{
		{Platform: "twitch", Sessions: 5, MedianMinutes: 20, MeanMinutes: 54.4, P90Minutes: 132,
			Under5m: 1, Under30m: 2, Under2h: 1, TwoHoursUp: 1},
		{Platform: "youtube", Sessions: 1, MedianMinutes: 1560, MeanMinutes: 1560, P90Minutes: 1560,
			TwoHoursUp: 1},
	}}
	if !slices.Equal(got.Platforms, want.Platforms) || got.Days != want.Days {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	// The window reaches back to the ten-day-old visit once asked to.
	rec = insightsGET(t, "/api/insights/sessions?days=14", sessionInsightsHandler)
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Platforms[0].Sessions != 6 {
		t.Errorf("14-day twitch sessions = %d, want 6", got.Platforms[0].Sessions)
	}
}

// bucketSeries GETs path and decodes its series, which every ?bucket read
// shapes the same way (guesses add correct).
func bucketSeries(t *testing.T, path string, handler http.HandlerFunc) []guessBucket {
	t.Helper()
	rec := insightsGET(t, path, handler)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status = %d: %s", path, rec.Code, rec.Body.String())
	}
	var got struct {
		Series []guessBucket `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	for i := 1; i < len(got.Series); i++ {
		if got.Series[i].Day <= got.Series[i-1].Day {
			t.Errorf("%s: series out of order at %d: %v", path, i, got.Series)
		}
	}
	return got.Series
}

// seriesDays is three noon timestamps a day apart, oldest first, ending
// yesterday: the busy days are the first and last, the middle one a gap.
func seriesDays() [3]time.Time {
	first := time.Now().UTC().Truncate(24 * time.Hour).Add(-3*24*time.Hour + 12*time.Hour)
	return [3]time.Time{first, first.Add(24 * time.Hour), first.Add(48 * time.Hour)}
}

// checkDaySeries asserts a 7-day window's day series: a row per calendar day
// from the window's first through today, with the wanted counts on the seeded days
// and zero everywhere else.
func checkDaySeries(t *testing.T, series []guessBucket, want map[string]guessBucket) {
	t.Helper()
	if len(series) != 8 {
		t.Fatalf("7-day window has %d day buckets, want 8: %v", len(series), series)
	}
	if today := time.Now().UTC().Format("2006-01-02"); series[7].Day != today {
		t.Errorf("last bucket = %s, want today %s", series[7].Day, today)
	}
	for _, b := range series {
		w := want[b.Day]
		if b.Count != w.Count || b.Correct != w.Correct {
			t.Errorf("%s = %d/%d, want %d/%d", b.Day, b.Count, b.Correct, w.Count, w.Correct)
		}
	}
}

func dayKey(at time.Time) string { return at.Format("2006-01-02") }

func TestCommandInsightsHandler_DaySeries(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "cs_alice", false)
	seedUser(t, db, "cs_bot", true)
	d := seriesDays()
	seedEvent(t, db, "cs_alice", "command_run", `{"command":"!miles"}`, d[0])
	seedEvent(t, db, "cs_alice", "command_run", `{"command":"!guess"}`, d[0].Add(time.Minute))
	seedEvent(t, db, "cs_alice", "command_refused", `{"command":"!guess","reason":"cooldown"}`, d[0])
	seedEvent(t, db, "cs_bot", "command_run", `{"command":"!miles"}`, d[0])
	seedEvent(t, db, "cs_alice", "command_run", `{"command":"!miles"}`, d[2])
	seedEvent(t, db, "cs_alice", "command_run", `{"command":"!miles"}`, time.Now().Add(-20*24*time.Hour))

	series := bucketSeries(t, "/api/insights/commands?bucket=day", commandInsightsHandler)
	checkDaySeries(t, series, map[string]guessBucket{
		dayKey(d[0]): {Count: 2},
		dayKey(d[2]): {Count: 1},
	})

	// All time starts the calendar at the first bucket holding a row.
	series = bucketSeries(t, "/api/insights/commands?days=0&bucket=day", commandInsightsHandler)
	if want := dayKey(time.Now().Add(-20 * 24 * time.Hour).UTC()); len(series) == 0 || series[0].Day != want {
		t.Errorf("all-time series starts %v, want %s", series, want)
	}
}

func TestGuessInsightsHandler_DaySeries(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "gs_alice", false)
	seedUser(t, db, "gs_bot", true)
	d := seriesDays()
	seedEvent(t, db, "gs_alice", "guess_submitted", `{"actual":"utah","correct":true}`, d[0])
	seedEvent(t, db, "gs_alice", "guess_submitted", `{"actual":"utah","correct":false}`, d[0].Add(time.Minute))
	seedEvent(t, db, "gs_bot", "guess_submitted", `{"actual":"utah","correct":true}`, d[0])
	seedEvent(t, db, "gs_alice", "guess_submitted", `{"actual":"ohio","correct":"true"}`, d[2])

	series := bucketSeries(t, "/api/insights/guesses?days=7&bucket=day", guessInsightsHandler)
	checkDaySeries(t, series, map[string]guessBucket{
		dayKey(d[0]): {Count: 2, Correct: 1},
		dayKey(d[2]): {Count: 1, Correct: 1},
	})

	// Weeks start on Monday, run back to the window's first week, and add up
	// to the window's totals.
	series = bucketSeries(t, "/api/insights/guesses?days=30&bucket=week", guessInsightsHandler)
	if len(series) < 5 || len(series) > 6 {
		t.Errorf("30-day window has %d week buckets, want 5 or 6: %v", len(series), series)
	}
	var count, correct int64
	for i, b := range series {
		start, err := time.Parse("2006-01-02", b.Day)
		if err != nil || start.Weekday() != time.Monday {
			t.Errorf("week bucket %q doesn't start on a Monday", b.Day)
		}
		if i > 0 {
			prev, _ := time.Parse("2006-01-02", series[i-1].Day)
			if start.Sub(prev) != 7*24*time.Hour {
				t.Errorf("week buckets %s and %s aren't a week apart", series[i-1].Day, b.Day)
			}
		}
		count += b.Count
		correct += b.Correct
	}
	if count != 3 || correct != 2 {
		t.Errorf("week series sums to %d/%d, want 3/2", count, correct)
	}
}

func TestSessionInsightsHandler_DaySeries(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "ss_alice", false)
	seedUser(t, db, "ss_bot", true)
	d := seriesDays()
	seedSession(t, db, "twitch", "ss_alice", d[0], 10)
	seedSession(t, db, "twitch", "ss_alice", d[0].Add(time.Hour), 20)
	seedSession(t, db, "twitch", "ss_bot", d[0], 30)
	seedSession(t, db, "twitch", "ss_alice", d[2], -1)
	seedSession(t, db, "twitch", "ss_alice", d[2], 15)

	series := bucketSeries(t, "/api/insights/sessions?bucket=day", sessionInsightsHandler)
	checkDaySeries(t, series, map[string]guessBucket{
		dayKey(d[0]): {Count: 2},
		dayKey(d[2]): {Count: 1},
	})
}

// An unknown bucket is refused; without one the reads carry no series.
func TestInsightsHandlers_Bucket(t *testing.T) {
	testdb.New(t)
	for path, handler := range map[string]http.HandlerFunc{
		"/api/insights/commands": commandInsightsHandler,
		"/api/insights/guesses":  guessInsightsHandler,
		"/api/insights/sessions": sessionInsightsHandler,
	} {
		if rec := insightsGET(t, path+"?bucket=month", handler); rec.Code != http.StatusBadRequest {
			t.Errorf("%s?bucket=month: status = %d, want 400", path, rec.Code)
		}
		if rec := insightsGET(t, path, handler); strings.Contains(rec.Body.String(), `"series"`) {
			t.Errorf("%s without bucket carries a series: %s", path, rec.Body.String())
		}
	}
}

// ?unknown sets how many unknown tokens come back, most-typed first.
func TestGatherCommandInsights_UnknownLimit(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "cmd_alice", false)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for i, tok := range []string{"!x", "!y", "!z"} {
		for n := range 3 - i {
			seedEvent(t, db, "cmd_alice", "command_refused", `{"command":"`+tok+`","reason":"unknown"}`,
				now.Add(-time.Hour+time.Duration(i*10+n)*time.Second))
		}
	}
	for limit, want := range map[int][]string{2: {"!x", "!y"}, 3: {"!x", "!y", "!z"}} {
		got, err := gatherCommandInsights(context.Background(), 7, limit, now)
		if err != nil {
			t.Fatal(err)
		}
		var typed []string
		for _, c := range got.UnknownCommands {
			typed = append(typed, c.Typed)
		}
		if !slices.Equal(typed, want) {
			t.Errorf("limit %d: unknown = %v, want %v", limit, typed, want)
		}
	}
}
