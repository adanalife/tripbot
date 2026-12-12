package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/adanalife/tripbot/pkg/database"
)

// The event log endpoint pages stored events rows newest-first for the
// console's audit page. Rows are shared by every platform's instance, so any
// one instance answers for all of them, like chat history does.

const (
	eventLogDefaultRows = 100
	eventLogMaxRows     = 200
	// eventLogMaxKinds bounds the ?event list; a real page asks for a handful.
	eventLogMaxKinds = 32
)

// eventKindRe is what an event type name looks like. pkg/events keeps no
// registry of kinds, so a name is checked for shape (the column is
// VARCHAR(64)) rather than membership.
var eventKindRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// eventLogRow is one stored event. Meta is the row's JSON payload as stored,
// {} when the row has none.
type eventLogRow struct {
	ID          int64           `json:"id"`
	Event       string          `json:"event"`
	Username    string          `json:"username"`
	Platform    string          `json:"platform"`
	DateCreated string          `json:"date_created"`
	Meta        json.RawMessage `json:"meta"`
}

// A page: rows newest-first, and the cursor for the page after them (0 when
// no older row matches).
type eventLogPage struct {
	Events     []eventLogRow `json:"events"`
	NextBefore int64         `json:"next_before"`
}

// @who matches the row's username or, for console_action rows, the acting
// principal the console reported in meta. @before = 0 means "from the
// newest". LIMIT is n+1 so a page knows whether an older row exists.
const eventLogSQL = `
SELECT id, event, username, platform, date_created,
       COALESCE(meta, '{}'::jsonb)::text AS meta
FROM events
WHERE event = ANY(@kinds)
  AND (@before = 0 OR id < @before)
  AND (@who = '' OR username = @who OR meta->>'principal' = @who)
ORDER BY id DESC
LIMIT @n`

func eventLog(ctx context.Context, kinds []string, who string, before int64, n int) (eventLogPage, error) {
	var rows []struct {
		ID          int64
		Event       string
		Username    string
		Platform    string
		DateCreated *time.Time
		Meta        string
	}
	err := database.GormDB().WithContext(ctx).
		Raw(eventLogSQL, sql.Named("kinds", pq.Array(kinds)), sql.Named("who", who),
			sql.Named("before", before), sql.Named("n", n+1)).
		Scan(&rows).Error
	if err != nil {
		return eventLogPage{}, err
	}
	page := eventLogPage{Events: make([]eventLogRow, 0, min(len(rows), n))}
	for i, r := range rows {
		if i == n {
			page.NextBefore = page.Events[n-1].ID
			break
		}
		row := eventLogRow{ID: r.ID, Event: r.Event, Username: r.Username, Platform: r.Platform, Meta: json.RawMessage(r.Meta)}
		if r.DateCreated != nil {
			row.DateCreated = r.DateCreated.UTC().Format(time.RFC3339)
		}
		page.Events = append(page.Events, row)
	}
	return page, nil
}

// eventLogKinds parses ?event: a comma-separated list of event type names.
// ok is false when the list is empty, too long, or names something that isn't
// shaped like an event type.
func eventLogKinds(raw string) (kinds []string, ok bool) {
	for k := range strings.SplitSeq(raw, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if !eventKindRe.MatchString(k) {
			return nil, false
		}
		kinds = append(kinds, k)
	}
	return kinds, len(kinds) > 0 && len(kinds) <= eventLogMaxKinds
}

// eventLogHandler serves GET /api/events?event=<k1,k2>&who=&before=<id>&n=.
// `event` is required: the log is never dumped across every kind at once.
func eventLogHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kinds, ok := eventLogKinds(q.Get("event"))
	if !ok {
		http.Error(w, `{"error":"event is a comma-separated list of event types"}`, http.StatusBadRequest)
		return
	}
	n := queryInt(r, "n", eventLogDefaultRows, 1, eventLogMaxRows)
	before := int64(queryInt(r, "before", 0, 0, int(^uint(0)>>1)))
	page, err := eventLog(r.Context(), kinds, strings.TrimSpace(q.Get("who")), before, n)
	if err != nil {
		logQueryFailure(r.Context(), "event log query failed", err, "before", before, "n", n)
		http.Error(w, `{"error":"couldn't read events"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(page); err != nil {
		logQueryFailure(r.Context(), "event log encode failed", err)
	}
}
