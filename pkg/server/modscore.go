package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/database"
)

// The moderation score endpoint counts one moderator's chat deletes out of
// the console_action rows the console already reports, so the console can
// keep score without a table of its own.

// modScore is one moderator's tally. Days are the caller's calendar days.
type modScore struct {
	Total int `json:"total"`
	Today int `json:"today"`
	// Streak is the run of consecutive days with a delete, ending today, or
	// yesterday while today's first delete hasn't happened yet.
	Streak int `json:"streak"`
	// FastestSec is the shortest gap between a line being said and its
	// delete; nil when no deleted line is in the chat log.
	FastestSec *float64 `json:"fastest_s"`
}

// One row per day the moderator deleted anything, newest first. A report with
// no principal is the unauthenticated owner, who scores under who = ”. The
// chat log names the line a delete's detail carries, which dates it; a
// message id logged twice would repeat the event row, hence DISTINCT.
// shortcut: chat_messages has no message_id index, so this hash-joins the
// whole chat log; index it if the read gets slow.
const modScoreSQL = `
SELECT to_char((e.date_created AT TIME ZONE @tz)::date, 'YYYY-MM-DD') AS day,
       COUNT(DISTINCT e.id) AS n,
       MIN(EXTRACT(EPOCH FROM e.date_created - m.emitted_at))
         FILTER (WHERE m.emitted_at <= e.date_created) AS fastest
FROM events e
LEFT JOIN chat_messages m
  ON m.message_id <> ''
 AND m.message_id = e.meta->>'detail'
 AND m.platform = e.meta->>'target'
WHERE e.event = 'console_action'
  AND e.meta->>'action' = 'chat_delete'
  AND COALESCE(e.meta->>'principal', '') = @who
GROUP BY 1
ORDER BY 1 DESC`

type modScoreDay struct {
	Day     string
	N       int
	Fastest *float64
}

// tallyModScore folds the per-day rows (newest first) into a score, with
// `today` the caller's current day as YYYY-MM-DD.
func tallyModScore(days []modScoreDay, today string) modScore {
	var s modScore
	next, _ := time.Parse(time.DateOnly, today)
	running := true
	for i, d := range days {
		s.Total += d.N
		if d.Day == today {
			s.Today = d.N
		}
		if d.Fastest != nil && (s.FastestSec == nil || *d.Fastest < *s.FastestSec) {
			s.FastestSec = d.Fastest
		}
		if !running {
			continue
		}
		if i == 0 && d.Day != today {
			// Nothing yet today: a run that reached yesterday is still alive.
			next = next.AddDate(0, 0, -1)
		}
		if d.Day == next.Format(time.DateOnly) {
			s.Streak++
			next = next.AddDate(0, 0, -1)
		} else {
			running = false
		}
	}
	return s
}

func moderationScore(ctx context.Context, who string, loc *time.Location) (modScore, error) {
	var days []modScoreDay
	err := database.GormDB().WithContext(ctx).
		Raw(modScoreSQL, sql.Named("who", who), sql.Named("tz", loc.String())).
		Scan(&days).Error
	if err != nil {
		return modScore{}, err
	}
	return tallyModScore(days, time.Now().In(loc).Format(time.DateOnly)), nil
}

// moderationScoreHandler serves GET /api/moderation/score?who=&tz=. `tz` is
// the IANA zone the caller's days turn over in, UTC when absent.
func moderationScoreHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	loc := time.UTC
	if tz := strings.TrimSpace(q.Get("tz")); tz != "" && tz != "Local" {
		var err error
		if loc, err = time.LoadLocation(tz); err != nil {
			http.Error(w, `{"error":"tz is an IANA time zone name"}`, http.StatusBadRequest)
			return
		}
	}
	score, err := moderationScore(r.Context(), strings.TrimSpace(q.Get("who")), loc)
	if err != nil {
		logQueryFailure(r.Context(), "moderation score query failed", err)
		http.Error(w, `{"error":"couldn't read the score"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(score); err != nil {
		logQueryFailure(r.Context(), "moderation score encode failed", err)
	}
}
