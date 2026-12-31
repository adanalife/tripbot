package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database/testdb"
	"gorm.io/gorm"
)

// resetLifetimeCache clears the lifetime cache so a test sees its own seeded
// data rather than whatever the previous test left cached.
func resetLifetimeCache() {
	lifetimeCache.Lock()
	defer lifetimeCache.Unlock()
	lifetimeCache.stats, lifetimeCache.builtAt = lifetimeStatsResponse{}, time.Time{}
}

// The lifetime figures are whole-table scans over an append-only log: a page
// load must not re-run them once the answer is cached.
func TestLifetimeStatsHandler_CachesTheGatheredStats(t *testing.T) {
	gathers := 0
	saved := lifetimeStatsSource
	t.Cleanup(func() { lifetimeStatsSource = saved; resetLifetimeCache() })
	lifetimeStatsSource = func(context.Context) (lifetimeStatsResponse, error) {
		gathers++
		return lifetimeStatsResponse{EventsTotal: 7, EventKinds: []eventKindCount{}}, nil
	}
	resetLifetimeCache()

	for range 3 {
		rec := insightsGET(t, "/api/stats/lifetime", lifetimeStatsHandler)
		if !strings.Contains(rec.Body.String(), `"events_total":7`) {
			t.Fatalf("body = %s, want the gathered stats", rec.Body.String())
		}
	}
	if gathers != 1 {
		t.Errorf("gathered the stats %d times, want 1", gathers)
	}
}

// Every later ask is served from the gather, so a caller hanging up must not
// cancel it.
func TestCachedLifetimeStats_OutlivesTheCallerThatStartedIt(t *testing.T) {
	saved := lifetimeStatsSource
	t.Cleanup(func() { lifetimeStatsSource = saved; resetLifetimeCache() })
	lifetimeStatsSource = func(ctx context.Context) (lifetimeStatsResponse, error) {
		return lifetimeStatsResponse{EventsTotal: 7}, ctx.Err()
	}
	resetLifetimeCache()

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := cachedLifetimeStats(gone)
	if err != nil || got.EventsTotal != 7 {
		t.Errorf("cachedLifetimeStats under a canceled caller = %+v, %v; want the gathered stats", got, err)
	}
}

// A failed gather must not be cached, or one DB blip pins a 500 for the whole
// TTL.
func TestLifetimeStatsHandler_ErrorIsNotCached(t *testing.T) {
	gathers := 0
	saved := lifetimeStatsSource
	t.Cleanup(func() { lifetimeStatsSource = saved; resetLifetimeCache() })
	lifetimeStatsSource = func(context.Context) (lifetimeStatsResponse, error) {
		gathers++
		return lifetimeStatsResponse{}, errors.New("db is down")
	}
	resetLifetimeCache()

	for range 2 {
		if rec := insightsGET(t, "/api/stats/lifetime", lifetimeStatsHandler); rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
	}
	if gathers != 2 {
		t.Errorf("gathered the stats %d times, want 2 (a failed gather isn't cached)", gathers)
	}
}

// The empty-data contract for the stats page: arrays are [], the nullable
// scalars (since, hours, miles, peak_chatters) are null, counters are zero.
func TestLifetimeStatsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	resetLifetimeCache()
	t.Cleanup(resetLifetimeCache)
	rec := insightsGET(t, "/api/stats/lifetime", lifetimeStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"since":null`, `"events_total":0`, `"event_kinds":[]`,
		`"known":0`, `"bots":0`, `"sessions":0`, `"events_miles":0`, `"extra_miles":0`,
		`"clips":0`, `"states":0`, `"hours":null`, `"miles":null`, `"miles_clips":0`, `"peak_chatters":null`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func TestPlaybackStatsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/stats/playback", playbackStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"days":7`, `"plays":0`, `"distinct_clips":0`,
		`"crossings":0`, `"sequential_crossings":0`, `"timewarps":0`, `"guesses":0`, `"commands":0`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func TestCommunityStatsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/stats/community", communityServer.communityStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"days":30`, `"subscribes":0`, `"unsubscribes":0`,
		`"corrections":0`, `"top_miles":[]`, `"boards":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

// The stats endpoints clamp ?days through the same parser as the insights
// ones; these pin each endpoint's wiring (default + clamp), not the parser
// itself (TestInsightsDays covers the table).
func TestStatsHandlers_ClampDays(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/stats/playback?days=500", playbackStatsHandler)
	if !strings.Contains(rec.Body.String(), `"days":90`) {
		t.Errorf("playback days=500 should clamp to 90: %s", rec.Body.String())
	}
	rec = insightsGET(t, "/api/stats/community?days=0", communityServer.communityStatsHandler)
	if !strings.Contains(rec.Body.String(), `"days":1`) {
		t.Errorf("community days=0 should clamp to 1: %s", rec.Body.String())
	}
}

// seedPlainEvent writes an events row with no meta payload, the way the
// presence/subscription writers do.
func seedPlainEvent(t *testing.T, db *gorm.DB, username, event string, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO events (platform, username, event, date_created)
	                VALUES ('twitch', ?, ?, ?)`, username, event, at).Error
	if err != nil {
		t.Fatalf("insert %s event for %s: %v", event, username, err)
	}
}

// seedRollup writes a user_rollups row the reconciler would have produced.
func seedRollup(t *testing.T, db *gorm.DB, username string, sessions int, eventsMiles, extraMiles float64) {
	t.Helper()
	err := db.Exec(`INSERT INTO user_rollups (platform, username, events_miles, session_count, extra_miles)
	                VALUES ('twitch', ?, ?, ?, ?)`, username, eventsMiles, sessions, extraMiles).Error
	if err != nil {
		t.Fatalf("insert rollup for %s: %v", username, err)
	}
}

func TestLifetimeStatsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	// Postgres stores microseconds; truncate so the round trip compares equal.
	base := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Microsecond)

	// A zero-time (0001-01-01) row: counted in the census,
	// ignored by since.
	sentinel := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	seedPlainEvent(t, db, "stats_alice", "login", sentinel)
	seedPlainEvent(t, db, "stats_alice", "login", base)
	seedPlainEvent(t, db, "stats_alice", "logout", base.Add(time.Hour))
	seedPlainEvent(t, db, "stats_bob", "login", base.Add(time.Minute))

	seedUser(t, db, "stats_alice", false)
	seedUser(t, db, "stats_bob", false)
	seedUser(t, db, "stats_bot", true)
	seedRollup(t, db, "stats_alice", 5, 10.5, 1.5)
	seedRollup(t, db, "stats_bob", 3, 2.0, 0)
	seedRollup(t, db, "stats_bot", 99, 999, 9)

	inside := 0.0
	seedVideo(t, db, "stats_clip_a", "Utah", "Moab", &inside)
	seedVideo(t, db, "stats_clip_b", "Utah", "", nil)
	seedVideo(t, db, "stats_clip_c", "", "", nil)
	// Two of the four clips carry a road distance; the others are unmeasured,
	// not zero-mile.
	if err := db.Exec(`UPDATE videos SET miles_driven = 1.26 WHERE slug IN ('stats_clip_a', 'stats_clip_b')`).Error; err != nil {
		t.Fatalf("set miles_driven: %v", err)
	}

	peakAt := base.Add(30 * time.Minute)
	vid := seedVideo(t, db, "stats_clip_peak", "", "", nil)
	seedSample(t, db, vid, 3, base)
	seedSample(t, db, vid, 9, peakAt)
	seedSample(t, db, vid, 9, peakAt.Add(time.Minute))  // tie: the earlier peak wins
	seedAudienceSample(t, db, "youtube", vid, 50, base) // no chatter total: never the peak

	resetLifetimeCache()
	t.Cleanup(resetLifetimeCache)
	rec := insightsGET(t, "/api/stats/lifetime", lifetimeStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got lifetimeStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}

	if got.Since == nil || !got.Since.Equal(base) {
		t.Errorf("since = %v, want %v (the sentinel row must not win)", got.Since, base)
	}
	if got.EventsTotal != 4 {
		t.Errorf("events_total = %d, want 4 (the census includes sentinel rows)", got.EventsTotal)
	}
	wantKinds := []eventKindCount{{Event: "login", Count: 3}, {Event: "logout", Count: 1}}
	if len(got.EventKinds) != len(wantKinds) {
		t.Fatalf("event_kinds = %+v, want %+v", got.EventKinds, wantKinds)
	}
	for i := range wantKinds {
		if got.EventKinds[i] != wantKinds[i] {
			t.Errorf("event_kinds[%d] = %+v, want %+v", i, got.EventKinds[i], wantKinds[i])
		}
	}

	wantUsers := lifetimeUsers{Known: 2, Bots: 1, Sessions: 8, EventsMiles: 12.5, ExtraMiles: 1.5}
	if got.Users != wantUsers {
		t.Errorf("users = %+v, want %+v (bot rollups excluded, bots counted apart)", got.Users, wantUsers)
	}

	if got.Corpus.Clips != 4 || got.Corpus.States != 1 || got.Corpus.Hours != nil {
		t.Errorf("corpus = %+v, want 4 clips, 1 state, null hours", got.Corpus)
	}
	if got.Corpus.Miles == nil || *got.Corpus.Miles != 2.5 || got.Corpus.MilesClips != 2 {
		t.Errorf("corpus miles = %v over %d clips, want 2.5 over 2", got.Corpus.Miles, got.Corpus.MilesClips)
	}

	if got.PeakChatters == nil || got.PeakChatters.Count != 9 || !got.PeakChatters.At.Equal(peakAt) {
		t.Errorf("peak_chatters = %+v, want count 9 at %v", got.PeakChatters, peakAt)
	}
}

func TestPlaybackStatsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "play_alice", false)
	seedUser(t, db, "play_bob", false)
	seedUser(t, db, "play_bot", true)
	in := time.Now().Add(-1 * time.Hour)
	out := time.Now().Add(-10 * 24 * time.Hour)

	vid := seedVideo(t, db, "stats_clip_play", "Utah", "", nil)
	seedPlay(t, db, vid, in)
	seedPlay(t, db, vid, in.Add(time.Minute))
	seedPlay(t, db, vid, out) // stale: not counted
	// A play whose clip had no DB row still counts as a play, but not as a
	// distinct clip.
	if err := db.Exec(`INSERT INTO video_plays (platform, started_at) VALUES ('twitch', ?)`, in).Error; err != nil {
		t.Fatalf("insert rowless play: %v", err)
	}

	// state_crossing is a system event: empty username, no users row.
	seedEvent(t, db, "", "state_crossing", `{"from":"utah","to":"colorado","sequential":true}`, in)
	seedEvent(t, db, "", "state_crossing", `{"from":"colorado","to":"kansas","sequential":true}`, in.Add(time.Minute))
	seedEvent(t, db, "", "state_crossing", `{"from":"kansas","to":"utah","sequential":false}`, in.Add(2*time.Minute))
	seedEvent(t, db, "", "state_crossing", `{"from":"utah","to":"idaho","sequential":true}`, out) // stale

	seedEvent(t, db, "play_alice", "timewarp", `{}`, in)
	seedEvent(t, db, "play_bot", "timewarp", `{}`, in) // bot: not counted
	seedEvent(t, db, "play_bob", "guess_submitted", `{"guessed":"utah","actual":"utah","correct":true}`, in)
	seedEvent(t, db, "play_alice", "command_run", `{"command":"!guess"}`, in)
	seedEvent(t, db, "play_alice", "command_run", `{"command":"!miles"}`, in.Add(time.Minute))
	seedEvent(t, db, "play_bot", "command_run", `{"command":"!miles"}`, in) // bot: not counted

	rec := insightsGET(t, "/api/stats/playback?days=7", playbackStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got playbackStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}

	want := playbackStatsResponse{Days: 7, Plays: 3, DistinctClips: 1,
		Crossings: 3, SequentialCrossings: 2, Timewarps: 1, Guesses: 1, Commands: 2}
	if got != want {
		t.Errorf("playback = %+v, want %+v", got, want)
	}
}

func TestPlaybackDailySince(t *testing.T) {
	now := time.Date(2026, 10, 14, 23, 30, 0, 0, time.UTC)
	if got := playbackDailySince(1, now); !got.Equal(time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("one day = today's midnight, got %v", got)
	}
	if got := playbackDailySince(7, now); !got.Equal(time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("seven days end today, got %v", got)
	}
}

// One row per day of the window, oldest first, zeros where nothing happened;
// events outside the window and bots' events count toward nothing.
func TestPlaybackDailyHandler_Buckets(t *testing.T) {
	db := testdb.New(t)
	seedUser(t, db, "daily_alice", false)
	seedUser(t, db, "daily_bot", true)
	in := time.Now().Add(-1 * time.Hour)
	// Noon, so the two sessions an hour apart below share a day bucket at any hour.
	earlier := time.Now().UTC().Truncate(24 * time.Hour).Add(-3*24*time.Hour + 12*time.Hour)
	out := time.Now().Add(-40 * 24 * time.Hour)

	vid := seedVideo(t, db, "stats_clip_daily", "Utah", "", nil)
	seedPlay(t, db, vid, in)
	seedPlay(t, db, vid, out)
	seedEvent(t, db, "", "state_crossing", `{"sequential":true}`, earlier)
	seedEvent(t, db, "daily_alice", "timewarp", `{}`, earlier)
	seedEvent(t, db, "daily_alice", "guess_submitted", `{"correct":true}`, in)
	seedEvent(t, db, "daily_alice", "command_run", `{"command":"!guess"}`, in)
	seedEvent(t, db, "daily_alice", "command_run", `{"command":"!miles"}`, in)
	seedEvent(t, db, "daily_bot", "command_run", `{"command":"!miles"}`, in)
	seedEvent(t, db, "daily_alice", "command_run", `{"command":"!miles"}`, out)
	seedSession(t, db, "twitch", "daily_alice", earlier, 10)
	seedSession(t, db, "twitch", "daily_alice", earlier.Add(time.Hour), 30)
	seedSession(t, db, "twitch", "daily_bot", earlier, 500)
	seedSession(t, db, "twitch", "daily_alice", out, 45)

	rec := insightsGET(t, "/api/stats/playback/daily?days=7", playbackDailyHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got playbackDailyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if got.Days != 7 || len(got.Buckets) != 7 {
		t.Fatalf("days = %d, buckets = %d, want 7 and 7: %s", got.Days, len(got.Buckets), rec.Body.String())
	}
	var sum playbackDay
	busy := 0
	for i, b := range got.Buckets {
		if i > 0 && b.Day <= got.Buckets[i-1].Day {
			t.Errorf("buckets out of order at %d: %s after %s", i, b.Day, got.Buckets[i-1].Day)
		}
		sum.Plays += b.Plays
		sum.Crossings += b.Crossings
		sum.Timewarps += b.Timewarps
		sum.Guesses += b.Guesses
		sum.Commands += b.Commands
		sum.Visits += b.Visits
		sum.MedianMinutes += b.MedianMinutes
		if b.Commands > 0 {
			busy++
		}
	}
	want := playbackDay{Plays: 1, Crossings: 1, Timewarps: 1, Guesses: 1, Commands: 2, Visits: 2, MedianMinutes: 20}
	if sum != want {
		t.Errorf("window totals = %+v, want %+v", sum, want)
	}
	if busy != 1 {
		t.Errorf("commands landed on %d days, want 1", busy)
	}
}

// seedMilesUser writes a users row with a display-miles total and leaderboard
// eligibility flags.
func seedMilesUser(t *testing.T, db *gorm.DB, username string, miles float64, isBot, optedOut bool) {
	t.Helper()
	err := db.Exec(`INSERT INTO users (username, platform, miles, is_bot, exclude_from_leaderboard)
	                VALUES (?, 'twitch', ?, ?, ?)`, username, miles, isBot, optedOut).Error
	if err != nil {
		t.Fatalf("insert user %s: %v", username, err)
	}
}

func seedSnapshot(t *testing.T, db *gorm.DB, board string, rank int, username string, value float64) {
	t.Helper()
	seedSnapshotOn(t, db, "twitch", board, rank, username, value)
}

func seedSnapshotOn(t *testing.T, db *gorm.DB, platform, board string, rank int, username string, value float64) {
	t.Helper()
	err := db.Exec(`INSERT INTO scoreboard_snapshots (scoreboard_name, platform, rank, username, value)
	                VALUES (?, ?, ?, ?, ?)`, board, platform, rank, username, value).Error
	if err != nil {
		t.Fatalf("insert snapshot %s rank %d: %v", board, rank, err)
	}
}

// TestCommunityStatsHandler_TopMilesPrevRank reconstructs each row's place 24
// hours ago: a viewer who climbed shows where they started, including from just
// off the displayed board, and a viewer who earned nothing keeps their rank.
func TestCommunityStatsHandler_TopMilesPrevRank(t *testing.T) {
	db := testdb.New(t)
	for i := 1; i <= 9; i++ {
		seedMilesUser(t, db, fmt.Sprintf("prev_u%02d", i), float64(1000-i), false, false)
	}
	seedMilesUser(t, db, "prev_climber", 105, false, false) // 10th now, 11th before its correction
	seedMilesUser(t, db, "prev_passed", 100, false, false)  // 11th now: off the board
	err := db.Exec(`INSERT INTO events (platform, username, event, date_created, extra_miles_earned)
	                VALUES ('twitch', 'prev_climber', 'correction', ?, 10)`, time.Now().Add(-time.Hour)).Error
	if err != nil {
		t.Fatalf("insert correction: %v", err)
	}

	rec := insightsGET(t, "/api/stats/community", communityServer.communityStatsHandler)
	var got communityStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if len(got.TopMiles) != topMilesSize {
		t.Fatalf("top_miles has %d rows, want %d", len(got.TopMiles), topMilesSize)
	}
	if got.TopMiles[9].Username != "prev_climber" {
		t.Fatalf("top_miles[9] = %+v, want prev_climber", got.TopMiles[9])
	}
	for i, row := range got.TopMiles {
		want := i + 1
		if i == 9 {
			want = 11
		}
		if row.PrevRank == nil || *row.PrevRank != want {
			t.Errorf("%s (rank %d) prev_rank = %v, want %d", row.Username, i+1, row.PrevRank, want)
		}
	}
}

// ?top_miles_days picks the window the previous place is measured over: a
// correction three days ago moves nobody against yesterday's board but
// climbs a place over the week, and a window outside the offered set falls
// back to a day.
func TestCommunityStatsHandler_TopMilesWindow(t *testing.T) {
	db := testdb.New(t)
	seedMilesUser(t, db, "win_leader", 110, false, false)
	seedMilesUser(t, db, "win_climber", 115, false, false) // passed win_leader three days ago
	err := db.Exec(`INSERT INTO events (platform, username, event, date_created, extra_miles_earned)
	                VALUES ('twitch', 'win_climber', 'correction', ?, 10)`, time.Now().Add(-72*time.Hour)).Error
	if err != nil {
		t.Fatalf("insert correction: %v", err)
	}
	for _, c := range []struct {
		query    string
		days     int
		climbers int
	}{
		{"", 1, 1},
		{"?top_miles_days=7", 7, 2},
		{"?top_miles_days=30", 30, 2},
		{"?top_miles_days=3", 1, 1},
		{"?top_miles_days=abc", 1, 1},
	} {
		rec := insightsGET(t, "/api/stats/community"+c.query, communityServer.communityStatsHandler)
		var got communityStatsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%q: decode: %v\n%s", c.query, err, rec.Body.String())
		}
		if got.TopMilesDays != c.days {
			t.Errorf("%q: top_miles_days = %d, want %d", c.query, got.TopMilesDays, c.days)
		}
		if len(got.TopMiles) != 2 || got.TopMiles[0].Username != "win_climber" ||
			got.TopMiles[0].PrevRank == nil || *got.TopMiles[0].PrevRank != c.climbers {
			t.Errorf("%q: top_miles = %+v, want win_climber first with prev_rank %d", c.query, got.TopMiles, c.climbers)
		}
	}
}

func TestCommunityStatsHandler_Aggregates(t *testing.T) {
	db := testdb.New(t)
	seedMilesUser(t, db, "comm_alice", 500.5, false, false)
	seedMilesUser(t, db, "comm_bob", 100, false, false)
	seedMilesUser(t, db, "comm_bot", 999, true, false)    // bot: never listed
	seedMilesUser(t, db, "comm_optout", 998, false, true) // opted out: never listed
	in := time.Now().Add(-1 * time.Hour)
	out := time.Now().Add(-40 * 24 * time.Hour)

	seedPlainEvent(t, db, "comm_alice", "subscribe", in)
	seedPlainEvent(t, db, "comm_alice", "subscribe", in.Add(time.Minute))
	seedPlainEvent(t, db, "comm_bob", "unsubscribe", in)
	seedPlainEvent(t, db, "comm_alice", "correction", in)
	seedPlainEvent(t, db, "comm_bot", "subscribe", in)  // bot: not counted
	seedPlainEvent(t, db, "comm_bob", "subscribe", out) // stale: not counted

	// Two months of snapshots: only 2026_07 (the latest) reports, capped at
	// the top 5 of miles_2026_07's seven ranks.
	seedSnapshot(t, db, "miles_2026_06", 1, "old_winner", 50)
	for rank, entry := range []struct {
		name  string
		value float64
	}{{"comm_alice", 70}, {"comm_bob", 60}, {"g3", 50}, {"g4", 40}, {"g5", 30}, {"g6", 20}, {"g7", 10}} {
		seedSnapshot(t, db, "miles_2026_07", rank+1, entry.name, entry.value)
	}
	seedSnapshot(t, db, "guess_state_2026_07", 1, "comm_bob", 12)
	seedSnapshot(t, db, "guess_state_2026_07", 2, "comm_alice", 3)

	rec := insightsGET(t, "/api/stats/community", communityServer.communityStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got communityStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}

	if got.Days != 30 || got.Subscribes != 2 || got.Unsubscribes != 1 || got.Corrections != 1 {
		t.Errorf("counts = %+v, want days 30, subscribes 2, unsubscribes 1, corrections 1", got)
	}

	wantTop := []topMilesEntry{
		{Username: "comm_alice", Platform: "twitch", Miles: 500.5},
		{Username: "comm_bob", Platform: "twitch", Miles: 100},
	}
	if len(got.TopMiles) != len(wantTop) {
		t.Fatalf("top_miles = %+v, want %+v (bots and opted-out excluded)", got.TopMiles, wantTop)
	}
	for i := range wantTop {
		// Nobody earned miles in the window, so each row held its place.
		wantTop[i].PrevRank = &[]int{i + 1}[0]
		if !reflect.DeepEqual(got.TopMiles[i], wantTop[i]) {
			t.Errorf("top_miles[%d] = %+v, want %+v", i, got.TopMiles[i], wantTop[i])
		}
	}

	if len(got.Boards) != 2 {
		t.Fatalf("boards = %+v, want the two 2026_07 boards", got.Boards)
	}
	guess, miles := got.Boards[0], got.Boards[1] // name order: guess_state before miles
	if guess.Board != "guess_state_2026_07" || len(guess.Rows) != 2 {
		t.Errorf("boards[0] = %+v, want guess_state_2026_07 with 2 rows", guess)
	}
	if miles.Board != "miles_2026_07" || len(miles.Rows) != 5 {
		t.Fatalf("boards[1] = %+v, want miles_2026_07 capped at 5 rows", miles)
	}
	wantRow := boardRow{Rank: 1, Username: "comm_alice", Value: 70}
	if miles.Rows[0] != wantRow {
		t.Errorf("miles rows[0] = %+v, want %+v", miles.Rows[0], wantRow)
	}
	if miles.Rows[4].Rank != 5 || miles.Rows[4].Username != "g5" {
		t.Errorf("miles rows[4] = %+v, want rank 5 g5", miles.Rows[4])
	}
}

// communityServer answers /api/stats/community as the twitch instance.
var communityServer = New(&c.TripbotConfig{Environment: "testing", Platform: "twitch"})

// Snapshots rank each platform separately, so the boards carry only the
// asking instance's platform: one player per rank, and a newer month frozen
// on another platform doesn't hide this one's latest.
func TestCommunityStatsHandler_BoardsAreThisPlatforms(t *testing.T) {
	db := testdb.New(t)
	seedSnapshotOn(t, db, "twitch", "miles_2026_07", 1, "alice", 70)
	seedSnapshotOn(t, db, "twitch", "miles_2026_07", 2, "carol", 50)
	seedSnapshotOn(t, db, "kick", "miles_2026_07", 1, "bob", 90)
	seedSnapshotOn(t, db, "kick", "miles_2026_08", 1, "dave", 10)

	rec := insightsGET(t, "/api/stats/community", communityServer.communityStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got communityStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	want := []boardRow{{Rank: 1, Username: "alice", Value: 70}, {Rank: 2, Username: "carol", Value: 50}}
	if len(got.Boards) != 1 || got.Boards[0].Board != "miles_2026_07" || !slices.Equal(got.Boards[0].Rows, want) {
		t.Fatalf("boards = %+v, want only twitch's miles_2026_07 rows %+v", got.Boards, want)
	}
}

// seedSongRun writes a command_run row for !song carrying the track it named;
// an empty title writes a run that named nothing.
func seedSongRun(t *testing.T, db *gorm.DB, username, title, artist string, at time.Time) {
	t.Helper()
	meta := `{"command":"!song"}`
	if title != "" {
		b, _ := json.Marshal(map[string]any{"command": "!song",
			"detail": map[string]string{"bed": "radio", "title": title, "artist": artist}})
		meta = string(b)
	}
	err := db.Exec(`INSERT INTO events (platform, username, event, meta, date_created)
	                VALUES ('twitch', ?, 'command_run', ?::jsonb, ?)`, username, meta, at).Error
	if err != nil {
		t.Fatalf("insert !song run for %s: %v", username, err)
	}
}

// The song board ranks against the 90 days before its own: Colorado Sunrise
// overtakes Big Wow this window and Lost Highway is new in it.
func TestGatherSongStats_PrevRank(t *testing.T) {
	db := testdb.New(t)
	seedMilesUser(t, db, "song_alice", 0, false, false)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	yesterday, today := now.Add(-48*time.Hour), now.Add(-time.Hour)
	ask := func(title string, n int, at time.Time) {
		for i := range n {
			seedSongRun(t, db, "song_alice", title, "Fifty Horizons", at.Add(time.Duration(i)*time.Second))
		}
	}
	for _, at := range []time.Time{now.Add(-100 * 24 * time.Hour), yesterday} {
		ask("Big Wow", 2, at)
		ask("Colorado Sunrise", 1, at)
	}
	ask("Colorado Sunrise", 3, today)
	ask("Lost Highway", 1, today)

	got, err := gatherSongStats(context.Background(), 90, now)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, s := range got.Songs {
		titles = append(titles, s.Title)
	}
	if !slices.Equal(titles, []string{"Colorado Sunrise", "Big Wow", "Lost Highway"}) {
		t.Fatalf("songs = %v", titles)
	}
	if ranks := prevRanks(got.Songs, func(s songCount) *int { return s.PrevRank }); !slices.Equal(ranks, []int{2, 1, 0}) {
		t.Errorf("songs prev_rank = %v, want [2 1 0]", ranks)
	}
}

func TestSongStatsHandler_RanksTheNamedTracks(t *testing.T) {
	db := testdb.New(t)
	seedMilesUser(t, db, "song_alice", 0, false, false)
	seedMilesUser(t, db, "song_bob", 0, false, false)
	seedMilesUser(t, db, "song_bot", 0, true, false)
	in := time.Now().Add(-1 * time.Hour)

	seedSongRun(t, db, "song_alice", "Big Wow", "Steve Cobby", in)
	seedSongRun(t, db, "song_alice", "Big Wow", "Steve Cobby", in.Add(time.Minute))
	seedSongRun(t, db, "song_bob", "Big Wow", "Steve Cobby", in.Add(2*time.Minute))
	seedSongRun(t, db, "song_bob", "Colorado Sunrise", "Fifty Horizons", in)
	seedSongRun(t, db, "song_bot", "Colorado Sunrise", "Fifty Horizons", in)             // bot: not counted
	seedSongRun(t, db, "song_bob", "", "", in)                                           // named nothing
	seedSongRun(t, db, "song_bob", "Stale", "Nobody", time.Now().Add(-100*24*time.Hour)) // outside the window

	rec := insightsGET(t, "/api/stats/songs", songStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got songStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if got.Days != 90 || len(got.Songs) != 2 {
		t.Fatalf("got %+v, want days 90 and two songs", got)
	}
	if s := got.Songs[0]; s.Title != "Big Wow" || s.Artist != "Steve Cobby" || s.Count != 3 || s.Askers != 2 {
		t.Errorf("songs[0] = %+v, want Big Wow ×3 by 2 askers", s)
	}
	if s := got.Songs[1]; s.Title != "Colorado Sunrise" || s.Count != 1 || s.Askers != 1 {
		t.Errorf("songs[1] = %+v, want Colorado Sunrise ×1 (bot excluded)", s)
	}
}
