package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/events"
)

func eventLogGET(t *testing.T, path string) eventLogPage {
	t.Helper()
	rec := insightsGET(t, path, eventLogHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status = %d, want 200: %s", path, rec.Code, rec.Body.String())
	}
	var page eventLogPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func eventKinds(page eventLogPage) []string {
	out := make([]string, len(page.Events))
	for i, e := range page.Events {
		out[i] = e.Event + ":" + e.Username
	}
	return out
}

// A missing, empty or malformed ?event list is refused before any query.
func TestEventLogHandler_RejectsBadKinds(t *testing.T) {
	for _, path := range []string{
		"/api/events",
		"/api/events?event=",
		"/api/events?event=,%20,",
		"/api/events?event=follow,DROP%20TABLE",
		"/api/events?event=follow;login",
		"/api/events?event=" + strings.Repeat("a", 65),
	} {
		if rec := insightsGET(t, path, eventLogHandler); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, rec.Code)
		}
	}
}

// The empty-data contract: events is [], never null, and the cursor is 0.
func TestEventLogHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/api/events?event=follow", eventLogHandler)
	if body := rec.Body.String(); body != "{\"events\":[],\"next_before\":0}\n" {
		t.Errorf("body = %s", body)
	}
}

// Only the asked-for kinds come back, newest first; a row with no meta reads
// {}, and who matches a username or a console action's principal.
func TestEventLogHandler_FiltersAndShape(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()
	cfg := &c.TripbotConfig{Platform: "twitch"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(events.Follow(ctx, cfg, "alice", events.Airing{}))
	must(events.Subscribe(ctx, cfg, "alice", events.Airing{}))
	must(events.ConsoleAction(ctx, cfg, events.ConsoleActionMeta{Action: "skip", Target: "twitch", Principal: "alice"}))
	must(events.Follow(ctx, cfg, "bob", events.Airing{}))
	must(events.ConsoleAction(ctx, cfg, events.ConsoleActionMeta{Action: "skip", Target: "twitch", Principal: "bob"}))

	page := eventLogGET(t, "/api/events?event=follow,console_action")
	want := []string{"console_action:", "follow:bob", "console_action:", "follow:alice"}
	if got := eventKinds(page); len(got) != len(want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("kinds = %v, want %v", got, want)
			}
		}
	}
	if page.NextBefore != 0 {
		t.Errorf("next_before = %d on the only page", page.NextBefore)
	}
	for i := 1; i < len(page.Events); i++ {
		if page.Events[i].ID >= page.Events[i-1].ID {
			t.Errorf("not newest-first: %+v", page.Events)
		}
	}
	follow := page.Events[1]
	if string(follow.Meta) != "{}" || follow.Platform != "twitch" || follow.DateCreated == "" {
		t.Errorf("follow row = %+v", follow)
	}
	var meta events.ConsoleActionMeta
	if err := json.Unmarshal(page.Events[0].Meta, &meta); err != nil || meta.Principal != "bob" {
		t.Errorf("console_action meta = %s (%v)", page.Events[0].Meta, err)
	}

	page = eventLogGET(t, "/api/events?event=follow,console_action,subscribe&who=alice")
	if got := eventKinds(page); len(got) != 3 || got[0] != "console_action:" || got[1] != "subscribe:alice" || got[2] != "follow:alice" {
		t.Errorf("who=alice = %v", got)
	}
}

// The cursor walks back page by page; the page that reaches the oldest
// matching row ends the walk with next_before 0, and n is clamped.
func TestEventLogHandler_PagesBack(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()
	cfg := &c.TripbotConfig{Platform: "twitch"}
	for i := range 5 {
		if err := events.Follow(ctx, cfg, "u"+strconv.Itoa(i), events.Airing{}); err != nil {
			t.Fatal(err)
		}
	}
	var seen []string
	path := "/api/events?event=follow&n=2"
	for range 3 {
		page := eventLogGET(t, path)
		for _, e := range page.Events {
			seen = append(seen, e.Username)
		}
		if page.NextBefore == 0 {
			break
		}
		if page.NextBefore != page.Events[len(page.Events)-1].ID {
			t.Fatalf("next_before = %d, want the last row's id", page.NextBefore)
		}
		path = "/api/events?event=follow&n=2&before=" + strconv.FormatInt(page.NextBefore, 10)
	}
	if want := "u4 u3 u2 u1 u0"; strings.Join(seen, " ") != want {
		t.Errorf("walk = %q, want %q", strings.Join(seen, " "), want)
	}

	// Exactly n rows left: the page is full yet next_before is 0.
	if page := eventLogGET(t, "/api/events?event=follow&n=5"); len(page.Events) != 5 || page.NextBefore != 0 {
		t.Errorf("n=5 page = %d rows, next_before %d", len(page.Events), page.NextBefore)
	}
	if page := eventLogGET(t, "/api/events?event=follow&n=0"); len(page.Events) != 1 {
		t.Errorf("n=0 clamps to 1, got %d rows", len(page.Events))
	}
}

// n is capped at eventLogMaxRows however large the ask.
func TestEventLogHandler_ClampsN(t *testing.T) {
	db := testdb.New(t)
	if err := db.Exec(`INSERT INTO events (username, event) SELECT 'x', 'follow' FROM generate_series(1, ?)`, eventLogMaxRows+5).Error; err != nil {
		t.Fatal(err)
	}
	if page := eventLogGET(t, "/api/events?event=follow&n=100000"); len(page.Events) != eventLogMaxRows || page.NextBefore == 0 {
		t.Errorf("n=100000 = %d rows, next_before %d", len(page.Events), page.NextBefore)
	}
	if page := eventLogGET(t, "/api/events?event=follow"); len(page.Events) != eventLogDefaultRows {
		t.Errorf("default n = %d rows", len(page.Events))
	}
}
