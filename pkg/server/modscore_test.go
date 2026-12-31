package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/events"
)

func TestTallyModScore(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	day := func(d string, n int) modScoreDay { return modScoreDay{Day: d, N: n} }
	for name, tc := range map[string]struct {
		days []modScoreDay
		want modScore
	}{
		"nothing": {nil, modScore{}},
		"run ending today": {
			[]modScoreDay{day("2026-12-27", 2), day("2026-12-26", 1), day("2026-12-24", 5)},
			modScore{Total: 8, Today: 2, Streak: 2},
		},
		"yesterday's run is still alive": {
			[]modScoreDay{day("2026-12-26", 1), day("2026-12-25", 1)},
			modScore{Total: 2, Streak: 2},
		},
		"a run that ended two days ago is over": {
			[]modScoreDay{day("2026-12-25", 3)},
			modScore{Total: 3},
		},
		"a run crosses a month boundary": {
			[]modScoreDay{day("2026-12-27", 1), day("2026-12-26", 1), day("2026-11-30", 1)},
			modScore{Total: 3, Today: 1, Streak: 2},
		},
		"fastest is the least of the days": {
			[]modScoreDay{{"2026-12-27", 1, f(9)}, {"2026-12-20", 1, f(2.5)}, {"2026-12-01", 1, nil}},
			modScore{Total: 3, Today: 1, Streak: 1, FastestSec: f(2.5)},
		},
	} {
		got := tallyModScore(tc.days, "2026-12-27")
		if got.Total != tc.want.Total || got.Today != tc.want.Today || got.Streak != tc.want.Streak {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
		if (got.FastestSec == nil) != (tc.want.FastestSec == nil) ||
			(got.FastestSec != nil && *got.FastestSec != *tc.want.FastestSec) {
			t.Errorf("%s: fastest = %v, want %v", name, got.FastestSec, tc.want.FastestSec)
		}
	}
}

func TestModerationScoreHandler_RejectsBadZone(t *testing.T) {
	if rec := insightsGET(t, "/api/moderation/score?tz=Mars/Olympus", moderationScoreHandler); rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// Only the named moderator's chat deletes count, a report with no principal
// scores under who = ”, and the fastest delete is timed from the chat log.
func TestModerationScoreHandler_CountsOnePrincipal(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	cfg := &c.TripbotConfig{Platform: "twitch"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(events.RecordChat(ctx, cfg, events.ChatLine{Username: "spammer", MessageID: "m1", Text: "buy followers"}))
	must(db.Exec(`UPDATE chat_messages SET emitted_at = ? WHERE message_id = 'm1'`, time.Now().Add(-4*time.Second)).Error)
	del := func(principal, id string) events.ConsoleActionMeta {
		return events.ConsoleActionMeta{Action: "chat_delete", Target: "twitch", Detail: id, Principal: principal}
	}
	must(events.ConsoleAction(ctx, cfg, del("twitch:dana", "m1")))
	must(events.ConsoleAction(ctx, cfg, del("twitch:dana", "gone-from-the-log")))
	must(events.ConsoleAction(ctx, cfg, del("twitch:bob", "m9")))
	must(events.ConsoleAction(ctx, cfg, del("", "m8")))
	must(events.ConsoleAction(ctx, cfg, events.ConsoleActionMeta{Action: "chat_ban", Target: "twitch", Principal: "twitch:dana"}))

	get := func(path string) modScore {
		t.Helper()
		rec := insightsGET(t, path, moderationScoreHandler)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", path, rec.Code, rec.Body.String())
		}
		var s modScore
		must(json.Unmarshal(rec.Body.Bytes(), &s))
		return s
	}
	s := get("/api/moderation/score?who=twitch:dana&tz=America/Denver")
	if s.Total != 2 || s.Today != 2 || s.Streak != 1 {
		t.Errorf("dana = %+v", s)
	}
	if s.FastestSec == nil || *s.FastestSec < 3 || *s.FastestSec > 30 {
		t.Errorf("fastest = %v, want about 4s", s.FastestSec)
	}
	if s := get("/api/moderation/score"); s.Total != 1 || s.FastestSec != nil {
		t.Errorf("unnamed owner = %+v", s)
	}
	if s := get("/api/moderation/score?who=twitch:nobody"); s.Total != 0 || s.Streak != 0 {
		t.Errorf("nobody = %+v", s)
	}
}
