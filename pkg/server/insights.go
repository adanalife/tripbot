package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/adanalife/tripbot/pkg/database"
)

// The insights endpoints serve read-only aggregates over the append-only
// analytics tables (events, video_plays, viewer_samples) for the standalone
// tripbot-console's insights panels. Like the rest of /api they're internal-only
// (in-namespace Service), and the console's client gives them a 2-second
// budget — every query here is bounded by a date window the events_event_date /
// viewstats date indexes (migrations 048/049) can scan.
//
// All numbers are fleet-wide: events carry their platform, and "which commands
// perform well" is a question about the project, not one instance. Bots are
// excluded from every event-derived number, per the events-table design; the
// users join below is the events-shaped analog of the is_bot filter
// pkg/rollups' snapshot read applies.

// Insights windows are clamped so an arbitrary ?days can't turn a window scan
// into a table scan. The insight endpoints themselves also take days=0, "all
// time": footage and regions only settle over many plays, and the tables
// behind them grow by a sample a minute per platform — a few hundred thousand
// rows a year, which a whole-table aggregate reads in well under the
// console's budget. The stats and presence reads keep the clamp.
const (
	insightsMinDays = 1
	insightsMaxDays = 90
	insightsAllTime = 0

	commandInsightsDefaultDays = 7
	guessInsightsDefaultDays   = 30
	footageInsightsDefaultDays = 7
	// Regions default to a wider window than clips: the rollup exists because a
	// state needs many plays before its churn settles, and a week of airtime
	// spread over ~50 states rarely gets there.
	regionInsightsDefaultDays = 30
	// Sessions are counted per visit, so a week is plenty of them.
	sessionInsightsDefaultDays = 7
)

// insightsDays parses ?days, falling back to def when absent or unparseable
// and clamping to [insightsMinDays, insightsMaxDays].
func insightsDays(r *http.Request, def int) int {
	return queryInt(r, "days", def, insightsMinDays, insightsMaxDays)
}

// insightsWindowDays is insightsDays for the insight endpoints, where 0 (or
// anything below the minimum) asks for all time.
func insightsWindowDays(r *http.Request, def int) int {
	return queryInt(r, "days", def, insightsAllTime, insightsMaxDays)
}

// insightsSince is the window's lower bound as a timestamp: `days` before now,
// or the epoch for all time. A timestamp rather than an interval in the SQL
// keeps the predicate a plain range the date indexes scan, whichever the
// window is.
func insightsSince(now time.Time, days int) time.Time {
	if days <= insightsAllTime {
		return time.Unix(0, 0).UTC()
	}
	return now.AddDate(0, 0, -days)
}

// openBefore is the upper bound of a window that runs to the present.
var openBefore = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// prevWindow is the window a ranked list's trend chevrons compare [since, now)
// against: the window of the same length that ends where this one starts, so
// a 90-day board is set beside the 90 days before it. All time has no earlier
// window, so it is compared with all time as it stood a day ago.
func prevWindow(since, now time.Time) (time.Time, time.Time) {
	if since.Equal(time.Unix(0, 0)) {
		return since, now.Add(-24 * time.Hour)
	}
	return since.Add(-now.Sub(since)), since
}

// stampPrevRanks stamps each row with its 1-based place in prev, or 0 when prev
// doesn't list it; a caller with no previous board skips it, so the field is
// absent and the console draws no chevrons rather than all "new".
func stampPrevRanks[T any, K comparable](rows, prev []T, key func(T) K, set func(*T, *int)) {
	rank := make(map[K]int, len(prev))
	for i, p := range prev {
		rank[key(p)] = i + 1
	}
	for i := range rows {
		r := rank[key(rows[i])]
		set(&rows[i], &r)
	}
}

// queryInt parses the named integer query parameter, falling back to def when
// absent or unparseable and clamping to [lo, hi].
func queryInt(r *http.Request, key string, def, lo, hi int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return min(max(n, lo), hi)
}

// insightsBucket parses ?bucket for the reads that can add a trend: "" (no
// series), "day" or "week". ok is false for any other value.
func insightsBucket(r *http.Request) (bucket string, ok bool) {
	switch b := r.URL.Query().Get("bucket"); b {
	case "", "day", "week":
		return b, true
	}
	return "", false
}

// badBucket answers an unknown ?bucket.
func badBucket(w http.ResponseWriter) {
	http.Error(w, `bucket must be "day" or "week"`, http.StatusBadRequest)
}

// bucketCount is one bucket of a read's ?bucket series. Day is the bucket's
// first day (a week starts on Monday) on the database session's calendar (UTC
// on the cluster), as in playbackDay.
type bucketCount struct {
	Day   string `json:"day"`
	Count int64  `json:"count"`
}

// guessBucket is a guesses series bucket: Count guesses, Correct of them right.
type guessBucket struct {
	Day     string `json:"day"`
	Count   int64  `json:"count"`
	Correct int64  `json:"correct"`
}

// bucketSeriesSQL counts the rows of a `hits (at, correct)` CTE per @bucket and
// joins the counts onto a generated calendar, as playbackDailySQL does, so
// every bucket from the window's first through the current one is a row,
// oldest first. All time has no start to fill from, so its calendar begins at
// the first bucket holding a row, or the current one when none does.
func bucketSeriesSQL(hits string) string {
	return `
WITH ` + hits + `,
counts AS (
    SELECT date_trunc(CAST(@bucket AS text), at)::date AS bucket,
           COUNT(*)                        AS n,
           COUNT(*) FILTER (WHERE correct) AS correct
    FROM hits
    GROUP BY 1
),
calendar AS (
    SELECT generate_series(
               CASE WHEN CAST(@all_time AS boolean)
                    THEN COALESCE((SELECT MIN(bucket) FROM counts), date_trunc(CAST(@bucket AS text), now())::date)
                    ELSE date_trunc(CAST(@bucket AS text), CAST(@since AS timestamptz))::date
               END,
               date_trunc(CAST(@bucket AS text), now())::date,
               CAST('1 ' || CAST(@bucket AS text) AS interval))::date AS bucket
)
SELECT to_char(c.bucket, 'YYYY-MM-DD') AS day,
       COALESCE(n.n, 0)       AS count,
       COALESCE(n.correct, 0) AS correct
FROM calendar c
LEFT JOIN counts n ON n.bucket = c.bucket
ORDER BY c.bucket`
}

// gatherBucketSeries runs bucketSeriesSQL over hits from since.
func gatherBucketSeries[T any](ctx context.Context, hits, bucket string, since time.Time) ([]T, error) {
	out := []T{}
	err := database.GormDB().WithContext(ctx).
		Raw(bucketSeriesSQL(hits), sql.Named("bucket", bucket), sql.Named("since", since),
			sql.Named("all_time", since.Equal(time.Unix(0, 0)))).
		Scan(&out).Error
	return out, err
}

// The rows each read's series counts, under the same window and bot filter as
// that read's totals: commands bucket command runs, guesses bucket guesses
// (and the correct ones), sessions bucket closed visits by login day.
const (
	commandRunHits = `hits AS (
    SELECT e.date_created AS at, false AS correct
    FROM events e
    JOIN users u ON u.platform = e.platform AND u.username = e.username
    WHERE e.event = 'command_run'
      AND e.date_created >= @since
      AND u.is_bot = false
)`
	guessHits = `hits AS (
    SELECT e.date_created AS at, COALESCE(e.meta->>'correct' = 'true', false) AS correct
    FROM events e
    JOIN users u ON u.platform = e.platform AND u.username = e.username
    WHERE e.event = 'guess_submitted'
      AND e.date_created >= @since
      AND u.is_bot = false
)`
	visitHits = visitsCTE + `,
hits AS (
    SELECT day::timestamp AS at, false AS correct
    FROM visits
)`
)

// commandUsage is one command's in-window activity: how often it ran, how many
// distinct non-bot chatters ran it, and how often it was refused (gates,
// cooldowns, typos that resolved to it). Command strings pass through verbatim
// from the stored meta.
type commandUsage struct {
	Command  string `json:"command"`
	Runs     int64  `json:"runs"`
	Users    int64  `json:"users"`
	Refusals int64  `json:"refusals"`
	// PrevRank is the command's place on the same board over the window
	// before this one (prevWindow), 0 when it wasn't on it; absent when that
	// board couldn't be read.
	PrevRank *int `json:"prev_rank,omitempty"`
}

// refusalReason is one command_refused reason's in-window count.
type refusalReason struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// unknownCommand is one token viewers reach for that no command answers —
// the signal that seeds new commands and aliases.
type unknownCommand struct {
	Typed string `json:"typed"`
	Count int64  `json:"count"`
	// PrevRank is as commandUsage's.
	PrevRank *int `json:"prev_rank,omitempty"`
}

// commandInsightsResponse is the wire shape of GET /api/insights/commands.
// The console renders these fields by name; empty result sets are empty
// arrays, never null.
type commandInsightsResponse struct {
	Days            int              `json:"days"`
	Commands        []commandUsage   `json:"commands"`
	RefusalReasons  []refusalReason  `json:"refusal_reasons"`
	UnknownCommands []unknownCommand `json:"unknown_commands"`
}

// commandUsageSQL joins command_run and command_refused counts per command.
// The FULL OUTER JOIN keeps commands that only have refusals (runs 0), so a
// gate-heavy command still shows up.
const commandUsageSQL = `
WITH runs AS (
    SELECT COALESCE(e.meta->>'command', '') AS command,
           COUNT(*)                   AS runs,
           COUNT(DISTINCT e.username) AS users
    FROM events e
    JOIN users u ON u.platform = e.platform AND u.username = e.username
    WHERE e.event = 'command_run'
      AND e.date_created >= @since
      AND e.date_created < @before
      AND u.is_bot = false
    GROUP BY 1
),
refused AS (
    SELECT COALESCE(e.meta->>'command', '') AS command,
           COUNT(*) AS refusals
    FROM events e
    JOIN users u ON u.platform = e.platform AND u.username = e.username
    WHERE e.event = 'command_refused'
      AND e.date_created >= @since
      AND e.date_created < @before
      AND u.is_bot = false
    GROUP BY 1
)
SELECT COALESCE(r.command, f.command) AS command,
       COALESCE(r.runs, 0)            AS runs,
       COALESCE(r.users, 0)           AS users,
       COALESCE(f.refusals, 0)        AS refusals
FROM runs r
FULL OUTER JOIN refused f ON f.command = r.command
ORDER BY runs DESC, refusals DESC, command
LIMIT @limit`

const refusalReasonsSQL = `
SELECT COALESCE(e.meta->>'reason', '') AS reason,
       COUNT(*) AS count
FROM events e
JOIN users u ON u.platform = e.platform AND u.username = e.username
WHERE e.event = 'command_refused'
  AND e.date_created >= @since
  AND u.is_bot = false
GROUP BY 1
ORDER BY count DESC, reason`

// unknownCommandsSQL surfaces what viewers type that nothing answers. An
// unknown refusal stores the raw token in meta's command field (there is no
// canonical form to report) and omits typed, which only carries an alias when
// it differs — so the token viewers actually typed is typed when present,
// command otherwise.
const unknownCommandsSQL = `
SELECT COALESCE(e.meta->>'typed', e.meta->>'command', '') AS typed,
       COUNT(*) AS count
FROM events e
JOIN users u ON u.platform = e.platform AND u.username = e.username
WHERE e.event = 'command_refused'
  AND e.meta->>'reason' = 'unknown'
  AND e.date_created >= @since
  AND e.date_created < @before
  AND u.is_bot = false
GROUP BY 1
ORDER BY count DESC, typed
LIMIT @limit`

// How many rows each command list shows, and how deep its previous board
// reads so a row that climbs into the list isn't called new.
const (
	commandUsageShown    = 20
	commandUsagePrev     = 80
	unknownCommandsShown = 10
	// unknownCommandsMax caps ?unknown, the caller's way to read past the
	// default list into the tail of rarely-typed tokens.
	unknownCommandsMax = 200
	// unknownCommandsPrevFactor sizes the earlier window's list against the
	// current one, so a token that slipped a few places still finds its old rank.
	unknownCommandsPrevFactor = 4
)

func gatherCommandInsights(ctx context.Context, days, unknownShown int, now time.Time) (commandInsightsResponse, error) {
	out := commandInsightsResponse{
		Days:            days,
		Commands:        []commandUsage{},
		RefusalReasons:  []refusalReason{},
		UnknownCommands: []unknownCommand{},
	}
	db := database.GormDB().WithContext(ctx)
	since := insightsSince(now, days)
	prevSince, prevBefore := prevWindow(since, now)
	if err := db.Raw(commandUsageSQL, sql.Named("since", since), sql.Named("before", openBefore),
		sql.Named("limit", commandUsageShown)).Scan(&out.Commands).Error; err != nil {
		return out, fmt.Errorf("command usage: %w", err)
	}
	var prevCommands []commandUsage
	if err := db.Raw(commandUsageSQL, sql.Named("since", prevSince), sql.Named("before", prevBefore),
		sql.Named("limit", commandUsagePrev)).Scan(&prevCommands).Error; err != nil {
		logQueryFailure(ctx, "previous command usage query failed", err, "days", days)
	} else {
		stampPrevRanks(out.Commands, prevCommands, func(c commandUsage) string { return c.Command },
			func(c *commandUsage, r *int) { c.PrevRank = r })
	}
	if err := db.Raw(refusalReasonsSQL, sql.Named("since", since)).Scan(&out.RefusalReasons).Error; err != nil {
		return out, fmt.Errorf("refusal reasons: %w", err)
	}
	if err := db.Raw(unknownCommandsSQL, sql.Named("since", since), sql.Named("before", openBefore),
		sql.Named("limit", unknownShown)).Scan(&out.UnknownCommands).Error; err != nil {
		return out, fmt.Errorf("unknown commands: %w", err)
	}
	var prevUnknown []unknownCommand
	if err := db.Raw(unknownCommandsSQL, sql.Named("since", prevSince), sql.Named("before", prevBefore),
		sql.Named("limit", unknownShown*unknownCommandsPrevFactor)).Scan(&prevUnknown).Error; err != nil {
		logQueryFailure(ctx, "previous unknown commands query failed", err, "days", days)
	} else {
		stampPrevRanks(out.UnknownCommands, prevUnknown, func(c unknownCommand) string { return c.Typed },
			func(c *unknownCommand, r *int) { c.PrevRank = r })
	}
	return out, nil
}

// stateGuesses is one state's in-window !guess activity, grouped by the state
// that was actually on screen — "which states are hard to guess".
type stateGuesses struct {
	State   string `json:"state"`
	Guesses int64  `json:"guesses"`
	Correct int64  `json:"correct"`
	// PrevRank is the state's place on the same board earlier, 0 when it
	// wasn't on it: for ?month=current the month counted through the end of
	// yesterday, otherwise the window before this one (prevWindow). Absent
	// when there is nothing to compare (the first of the month) or that board
	// couldn't be read, so a caller can tell "nothing to compare" from "new" (0).
	PrevRank *int `json:"prev_rank,omitempty"`
}

// guessInsightsResponse is the wire shape of GET /api/insights/guesses.
type guessInsightsResponse struct {
	Days int `json:"days"`
	// Month is the calendar month the window covers ("2006-01") when the
	// caller asked for ?month=current, in which case Days is ignored.
	Month   string `json:"month,omitempty"`
	Total   int64  `json:"total"`
	Correct int64  `json:"correct"`
	// Revealed counts the correct guesses made after a chat command named the
	// answer on the same clip; Piggybacked is how many of those someone other
	// than the guesser revealed.
	Revealed    int64          `json:"revealed"`
	Piggybacked int64          `json:"piggybacked"`
	Players     int64          `json:"players"`
	States      []stateGuesses `json:"states"`
}

// meta->>'correct' reads 'true' whether the writer stored a JSON boolean or
// the string "true", so the predicate is stable across either encoding.
const guessTotalsSQL = `
SELECT COUNT(*) AS total,
       COUNT(*) FILTER (WHERE e.meta->>'correct' = 'true') AS correct,
       COUNT(*) FILTER (WHERE e.meta->>'correct' = 'true'
                          AND e.meta->'reveal' IS NOT NULL) AS revealed,
       COUNT(*) FILTER (WHERE e.meta->>'correct' = 'true'
                          AND lower(e.meta->'reveal'->>'by') <> lower(e.username)) AS piggybacked,
       COUNT(DISTINCT e.username) AS players
FROM events e
JOIN users u ON u.platform = e.platform AND u.username = e.username
WHERE e.event = 'guess_submitted'
  AND e.date_created >= @since
  AND u.is_bot = false`

const guessStatesSQL = `
SELECT COALESCE(e.meta->>'actual', '') AS state,
       COUNT(*) AS guesses,
       COUNT(*) FILTER (WHERE e.meta->>'correct' = 'true') AS correct
FROM events e
JOIN users u ON u.platform = e.platform AND u.username = e.username
WHERE e.event = 'guess_submitted'
  AND e.date_created >= @since
  AND e.date_created < @before
  AND u.is_bot = false
GROUP BY 1
ORDER BY correct DESC, guesses DESC, state
LIMIT @limit`

// guessStatesShown is how many states the board lists; the previous ranking
// reads further so a state that climbs into the list isn't called new.
const (
	guessStatesShown = 15
	guessStatesPrev  = 60
)

// gatherGuessInsights counts from since; a prevBefore after prevSince also
// ranks the states over [prevSince, prevBefore), for the board's trend
// chevrons.
func gatherGuessInsights(ctx context.Context, days int, since, prevSince, prevBefore time.Time) (guessInsightsResponse, error) {
	out := guessInsightsResponse{Days: days, States: []stateGuesses{}}
	db := database.GormDB().WithContext(ctx)
	var totals struct {
		Total       int64
		Correct     int64
		Revealed    int64
		Piggybacked int64
		Players     int64
	}
	if err := db.Raw(guessTotalsSQL, sql.Named("since", since)).Scan(&totals).Error; err != nil {
		return out, fmt.Errorf("guess totals: %w", err)
	}
	out.Total, out.Correct, out.Players = totals.Total, totals.Correct, totals.Players
	out.Revealed, out.Piggybacked = totals.Revealed, totals.Piggybacked
	if err := db.Raw(guessStatesSQL, sql.Named("since", since), sql.Named("before", openBefore),
		sql.Named("limit", guessStatesShown)).Scan(&out.States).Error; err != nil {
		return out, fmt.Errorf("guess states: %w", err)
	}
	if prevBefore.After(prevSince) {
		var prev []stateGuesses
		if err := db.Raw(guessStatesSQL, sql.Named("since", prevSince), sql.Named("before", prevBefore),
			sql.Named("limit", guessStatesPrev)).Scan(&prev).Error; err != nil {
			logQueryFailure(ctx, "previous guess states query failed", err, "days", days)
		} else {
			stampPrevRanks(out.States, prev, func(s stateGuesses) string { return s.State },
				func(s *stateGuesses, r *int) { s.PrevRank = r })
		}
	}
	return out, nil
}

// clipInsight is one clip's in-window footage performance. AvgChatters /
// MaxChatters aggregate viewer_samples.count — the number of people who've
// spoken in chat while the clip aired, sampled every ~61s — which is an
// engagement signal, not a concurrent-viewer count. The pointer fields are
// the columns that arrived after the table did, and are null when no
// in-window row carried them, for the same reasons regionInsight gives.
type clipInsight struct {
	VideoID     int     `json:"video_id"`
	Label       string  `json:"label"`
	Plays       int64   `json:"plays"`
	AvgChatters float64 `json:"avg_chatters"`
	MaxChatters int64   `json:"max_chatters"`
	Samples     int64   `json:"samples"`
	// AvgViewers and MaxViewers aggregate viewer_samples.viewers, the
	// platform's own concurrent-viewer number, over ticks not positively
	// reported offline.
	AvgViewers *float64 `json:"avg_viewers"`
	MaxViewers *int64   `json:"max_viewers"`
	// ChatPerMin is chat messages per sampled minute: viewer_samples.
	// chat_messages is the count for the ~61s tick ending at the row, so
	// averaging it over the ticks that carried one is a per-minute rate.
	ChatPerMin *float64 `json:"chat_per_min"`
	// ClosedPlays is the subset of Plays whose end was observed;
	// AvgPlayedSeconds is their mean airing, and is null when none closed. A
	// play with no ended_at is a restart mid-clip, not a clip still airing, so
	// it stays out of the mean rather than reading as infinitely long.
	ClosedPlays      int64    `json:"closed_plays"`
	AvgPlayedSeconds *float64 `json:"avg_played_seconds"`
	// PrevRank is the clip's place on the same board over the window ending a
	// day earlier, 0 when it wasn't on it; absent when that board couldn't be
	// read.
	PrevRank *int `json:"prev_rank,omitempty"`
}

// footageInsightsResponse is the wire shape of GET /api/insights/footage.
type footageInsightsResponse struct {
	Days  int           `json:"days"`
	Clips []clipInsight `json:"clips"`
	// Platforms are the platforms whose chat actually fed the window's samples,
	// in name order. It exists because the chatter figures read as fleet-wide
	// and are not: a platform running bot-less has no chatters to sample, so it
	// contributes nothing and says nothing about it. Reported rather than
	// asserted so a platform that starts sampling joins the list on its own.
	Platforms []string `json:"platforms"`
}

// footageMinSamples drops clips seen fewer than this many sample ticks in the
// window: a single ~61s sample says nothing about how a clip performs.
const footageMinSamples = 3

// footageSQL aggregates chatter samples per clip, joined with the window's
// play counts and the clip's place columns for a label. samples is the
// driving side so a clip whose plays all predate the window (it was already
// airing when the window opened) still reports.
//
// live IS NOT FALSE on the viewer figures, as in regionsSQL: the column
// postdates the table, and a NULL says nobody reported, not offline. AVG
// skips NULLs on its own, so chat_per_min and avg_played_seconds come back
// NULL — not 0 — when no row in the window carried the column.
const footageSQL = `
WITH samples AS (
    SELECT video_id,
           AVG(count) AS avg_chatters,
           MAX(count) AS max_chatters,
           COUNT(*)   AS samples,
           AVG(viewers) FILTER (WHERE live IS NOT FALSE) AS avg_viewers,
           MAX(viewers) FILTER (WHERE live IS NOT FALSE) AS max_viewers,
           AVG(chat_messages) AS chat_per_min
    FROM viewer_samples
    WHERE video_id IS NOT NULL
      AND sampled_at >= @since
      AND sampled_at < @before
    GROUP BY video_id
    HAVING COUNT(*) >= @min_samples
),
plays AS (
    SELECT video_id,
           COUNT(*)         AS plays,
           COUNT(ended_at)  AS closed_plays,
           AVG(EXTRACT(EPOCH FROM (ended_at - started_at))) AS avg_played_seconds
    FROM video_plays
    WHERE video_id IS NOT NULL
      AND started_at >= @since
      AND started_at < @before
    GROUP BY video_id
)
SELECT s.video_id,
       COALESCE(p.plays, 0)                       AS plays,
       COALESCE(p.closed_plays, 0)                AS closed_plays,
       ROUND(p.avg_played_seconds::numeric, 0)::float8 AS avg_played_seconds,
       ROUND(COALESCE(s.avg_chatters, 0)::numeric, 1)::float8 AS avg_chatters,
       COALESCE(s.max_chatters, 0)                AS max_chatters,
       s.samples,
       ROUND(s.avg_viewers::numeric, 1)::float8   AS avg_viewers,
       s.max_viewers,
       ROUND(s.chat_per_min::numeric, 1)::float8  AS chat_per_min,
       COALESCE(v.state, '') AS state,
       COALESCE(v.city, '')  AS city,
       v.city_m
FROM samples s
LEFT JOIN plays p ON p.video_id = s.video_id
LEFT JOIN videos v ON v.id = s.video_id
ORDER BY s.avg_chatters DESC NULLS LAST, s.video_id
LIMIT @limit`

// footageShown is how many clips the board lists; the previous board reads
// further so a clip that climbs into the list isn't called new.
const (
	footageShown = 15
	footagePrev  = 60
)

// footagePlatformsSQL names the platforms that contributed samples to the
// window. Deliberately not filtered by min_samples or joined to the clip list:
// the question is which chats were being sampled at all, and a platform whose
// every clip fell under the threshold was still being sampled.
const footagePlatformsSQL = `
SELECT DISTINCT platform
FROM viewer_samples
WHERE video_id IS NOT NULL
  AND count IS NOT NULL
  AND sampled_at >= @since
ORDER BY platform`

// clipLabelNearLimitM matches pkg/video's nearPlaceLimit: beyond 10 km the
// nearest town isn't an honest name for where the clip is.
const clipLabelNearLimitM = 10000

// clipLabel renders a clip's place columns as a short table label: the city
// when the geocode pass named one close enough to claim ("Moab, Utah"),
// otherwise the state alone, otherwise empty. Same nearness rule as
// video.Moment.Place, without the chat phrasing — a table cell wants the
// place, not a sentence. A city without a distance degrades to the state,
// for the same honesty reason Video.Place does.
func clipLabel(state, city string, cityM *float64) string {
	if city != "" && cityM != nil && *cityM <= clipLabelNearLimitM {
		if state != "" {
			return city + ", " + state
		}
		return city
	}
	return state
}

func gatherFootageInsights(ctx context.Context, days int, now time.Time) (footageInsightsResponse, error) {
	out := footageInsightsResponse{Days: days, Clips: []clipInsight{}, Platforms: []string{}}
	type footageRow struct {
		VideoID          int
		Plays            int64
		ClosedPlays      int64
		AvgPlayedSeconds *float64
		AvgChatters      float64
		MaxChatters      int64
		Samples          int64
		AvgViewers       *float64
		MaxViewers       *int64
		ChatPerMin       *float64
		State            string
		City             string
		CityM            *float64
	}
	board := func(since, before time.Time, limit int) ([]footageRow, error) {
		var rows []footageRow
		err := database.GormDB().WithContext(ctx).
			Raw(footageSQL, sql.Named("since", since), sql.Named("before", before),
				sql.Named("min_samples", footageMinSamples), sql.Named("limit", limit)).
			Scan(&rows).Error
		return rows, err
	}
	since := insightsSince(now, days)
	rows, err := board(since, openBefore, footageShown)
	if err != nil {
		return out, fmt.Errorf("footage: %w", err)
	}
	for _, r := range rows {
		out.Clips = append(out.Clips, clipInsight{
			VideoID:          r.VideoID,
			Label:            clipLabel(r.State, r.City, r.CityM),
			Plays:            r.Plays,
			AvgChatters:      r.AvgChatters,
			MaxChatters:      r.MaxChatters,
			Samples:          r.Samples,
			AvgViewers:       r.AvgViewers,
			MaxViewers:       r.MaxViewers,
			ChatPerMin:       r.ChatPerMin,
			ClosedPlays:      r.ClosedPlays,
			AvgPlayedSeconds: r.AvgPlayedSeconds,
		})
	}
	prevSince, prevBefore := prevWindow(since, now)
	if prev, err := board(prevSince, prevBefore, footagePrev); err != nil {
		logQueryFailure(ctx, "previous footage query failed", err, "days", days)
	} else {
		prevClips := make([]clipInsight, len(prev))
		for i, p := range prev {
			prevClips[i].VideoID = p.VideoID
		}
		stampPrevRanks(out.Clips, prevClips, func(c clipInsight) int { return c.VideoID },
			func(c *clipInsight, r *int) { c.PrevRank = r })
	}
	if err := database.GormDB().WithContext(ctx).
		Raw(footagePlatformsSQL, sql.Named("since", since)).
		Scan(&out.Platforms).Error; err != nil {
		return out, fmt.Errorf("footage platforms: %w", err)
	}
	return out, nil
}

// writeInsights writes an insights payload the way the other /api endpoints
// do: JSON, uncached.
func writeInsights(w http.ResponseWriter, r *http.Request, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.ErrorContext(r.Context(), "couldn't encode insights payload", "err", err)
	}
}

// logQueryFailure logs a failed read query. It logs at error level, or at warn
// when the request's context is already done: a caller that hangs up cancels
// the query mid-flight (lib/pq reports it as 57014, "canceling statement due
// to user request"), and that is the caller's timeout, not a fault here. Warn
// still reaches the logs but stays out of Sentry's event stream.
func logQueryFailure(ctx context.Context, msg string, err error, args ...any) {
	level := slog.LevelError
	if ctx.Err() != nil {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, msg, append([]any{"err", err}, args...)...)
}

// insightsError reports a failed insights query as a JSON 500. The message
// stays generic — the detail goes to the log, not to the wire.
func insightsError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// commandInsightsHandler serves GET /api/insights/commands: per-command run /
// distinct-user / refusal counts, refusal reasons, and the top unknown tokens
// over the ?days window. ?bucket=day|week adds a series of command runs.
func commandInsightsHandler(w http.ResponseWriter, r *http.Request) {
	bucket, ok := insightsBucket(r)
	if !ok {
		badBucket(w)
		return
	}
	days := insightsWindowDays(r, commandInsightsDefaultDays)
	now := time.Now()
	unknownShown := queryInt(r, "unknown", unknownCommandsShown, 1, unknownCommandsMax)
	payload, err := gatherCommandInsights(r.Context(), days, unknownShown, now)
	if err != nil {
		logQueryFailure(r.Context(), "command insights query failed", err, "days", days)
		insightsError(w, "couldn't gather command insights")
		return
	}
	if bucket == "" {
		writeInsights(w, r, payload)
		return
	}
	series, err := gatherBucketSeries[bucketCount](r.Context(), commandRunHits, bucket, insightsSince(now, days))
	if err != nil {
		logQueryFailure(r.Context(), "command series query failed", err, "days", days, "bucket", bucket)
		insightsError(w, "couldn't gather command insights")
		return
	}
	writeInsights(w, r, struct {
		commandInsightsResponse
		Series []bucketCount `json:"series"`
	}{payload, series})
}

// guessInsightsHandler serves GET /api/insights/guesses: !guess volume,
// accuracy, distinct players, and the per-state breakdown over the ?days
// window, or over the month in progress with ?month=current — the same
// calendar month, on the same clock, the monthly leaderboards count.
// ?bucket=day|week adds a series of guesses and correct guesses.
func guessInsightsHandler(w http.ResponseWriter, r *http.Request) {
	bucket, ok := insightsBucket(r)
	if !ok {
		badBucket(w)
		return
	}
	days := insightsWindowDays(r, guessInsightsDefaultDays)
	now := time.Now()
	since := insightsSince(now, days)
	month := ""
	prevSince, prevBefore := prevWindow(since, now)
	if r.URL.Query().Get("month") == "current" {
		// The month so far against the month through the end of yesterday.
		since = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		month = now.Format("2006-01")
		prevSince = since
		prevBefore = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	}
	payload, err := gatherGuessInsights(r.Context(), days, since, prevSince, prevBefore)
	payload.Month = month
	if err != nil {
		logQueryFailure(r.Context(), "guess insights query failed", err, "days", days)
		insightsError(w, "couldn't gather guess insights")
		return
	}
	if bucket == "" {
		writeInsights(w, r, payload)
		return
	}
	series, err := gatherBucketSeries[guessBucket](r.Context(), guessHits, bucket, since)
	if err != nil {
		logQueryFailure(r.Context(), "guess series query failed", err, "days", days, "bucket", bucket)
		insightsError(w, "couldn't gather guess insights")
		return
	}
	writeInsights(w, r, struct {
		guessInsightsResponse
		Series []guessBucket `json:"series"`
	}{payload, series})
}

// footageInsightsHandler serves GET /api/insights/footage: per-clip play
// counts and airing, chatter, viewer and chat-rate aggregates over the ?days
// window.
func footageInsightsHandler(w http.ResponseWriter, r *http.Request) {
	days := insightsWindowDays(r, footageInsightsDefaultDays)
	payload, err := gatherFootageInsights(r.Context(), days, time.Now())
	if err != nil {
		logQueryFailure(r.Context(), "footage insights query failed", err, "days", days)
		insightsError(w, "couldn't gather footage insights")
		return
	}
	writeInsights(w, r, payload)
}

// regionInsight is one state's in-window footage performance. It answers the
// question the per-clip report above structurally can't: any single clip plays
// too rarely for its average to settle, while a state accumulates enough
// airtime to be acted on ("Utah desert holds viewers; Nebraska highway sheds
// them").
//
// State comes from the clip's current videos.state rather than the state
// denormalized onto video_plays at play time. The play row is the better
// record of one play, but a rollup needs all three of its sub-aggregates
// keyed the same way, and viewer_samples and events carry only video_id — so
// resolving every side through videos keeps a clip whose state was backfilled
// after it aired from splitting across an empty group and a named one.
type regionInsight struct {
	State string `json:"state"`
	// Plays is every play that started in the window; ClosedPlays is the
	// subset whose end was observed, which is the part AirtimeHours can be
	// summed from. They diverge when tripbot restarted mid-clip.
	Plays        int64   `json:"plays"`
	ClosedPlays  int64   `json:"closed_plays"`
	AirtimeHours float64 `json:"airtime_hours"`
	Samples      int64   `json:"samples"`
	// LiveSamples counts ticks that positively reported something was
	// broadcasting. It exists to price the other figures rather than to
	// filter them: viewer_samples.live only started being written at
	// migration 047, so a window reaching back before that has samples it
	// cannot vouch for, and a caller comparing the two numbers can see how
	// much of the average rests on ticks that predate the column.
	LiveSamples int64 `json:"live_samples"`
	// AvgViewers and MaxViewers aggregate viewer_samples.viewers — the
	// platform's own concurrent-viewer number. Null when no in-window tick
	// carried one: a platform with no such endpoint, a gateway too old to
	// serve it, or rows written before migration 047.
	AvgViewers *float64 `json:"avg_viewers"`
	MaxViewers *int64   `json:"max_viewers"`
	// AvgChatters aggregates viewer_samples.count, which is the *chatter*
	// total — an engagement signal, and a self-selecting slice biased toward
	// whatever provokes typing. Kept beside the viewer figures because it is
	// the only series with history: it has been collected since 2026-07-06.
	AvgChatters float64 `json:"avg_chatters"`
	// Joins and Leaves are non-bot session starts and ends stamped with a
	// clip in this state, so Net is the audience the state gained while it
	// held the screen. Net is the "best performing" figure because raw
	// viewer count is dominated by time-of-day, raids and
	// day-of-week, which churn differences out.
	Joins  int64 `json:"joins"`
	Leaves int64 `json:"leaves"`
	Net    int64 `json:"net"`
	// NetPerHour normalizes Net by airtime, because a state that aired ten
	// times longer collects more joins without performing any better. Null
	// when no play in the window closed, leaving no airtime to divide by.
	NetPerHour *float64 `json:"net_per_hour"`
	// PrevRank is the state's place on the same board over the window before
	// this one (prevWindow), 0 when it wasn't on it; absent when that board
	// couldn't be read.
	PrevRank *int `json:"prev_rank,omitempty"`
}

// regionInsightsResponse is the wire shape of GET /api/insights/regions.
type regionInsightsResponse struct {
	Days    int             `json:"days"`
	Regions []regionInsight `json:"regions"`
	// Platforms are the platforms whose samples fed the window, in name
	// order — same honesty check as the per-clip report's list.
	Platforms []string `json:"platforms"`
}

// regionMinSamples drops states seen fewer than this many sample ticks in the
// window. Higher than footageMinSamples because the whole point of rolling up
// to a state is that it clears a bar a clip can't: ten ticks is ~10 minutes of
// having been on screen.
const regionMinSamples = 10

// regionsSQL rolls the three raw signals up per state: airtime from
// video_plays, audience from viewer_samples, churn from the airing-stamped
// login/logout events. Samples drive the join because they are what measures
// performance — a state that aired but was never sampled has nothing to say.
//
// live IS NOT FALSE rather than live: the column only started being written at
// migration 047, so filtering on it strictly would throw away every earlier
// tick and quietly return nothing on a window that reaches back past it. NULL
// means "nobody reported", which is not the same claim as "offline" — the
// rows that positively say offline are the ones worth excluding, and
// live_samples reports how much of the window could be vouched for.
const regionsSQL = `
WITH samples AS (
    SELECT v.state                                            AS state,
           COUNT(*)                                           AS samples,
           COUNT(*) FILTER (WHERE s.live)                     AS live_samples,
           AVG(s.viewers) FILTER (WHERE s.live IS NOT FALSE)   AS avg_viewers,
           MAX(s.viewers) FILTER (WHERE s.live IS NOT FALSE)   AS max_viewers,
           AVG(s.count)   FILTER (WHERE s.live IS NOT FALSE)   AS avg_chatters
    FROM viewer_samples s
    JOIN videos v ON v.id = s.video_id
    WHERE s.video_id IS NOT NULL
      AND v.state <> ''
      AND s.sampled_at >= @since
      AND s.sampled_at < @before
    GROUP BY v.state
    HAVING COUNT(*) >= @min_samples
),
airtime AS (
    SELECT v.state   AS state,
           COUNT(*)  AS plays,
           COUNT(p.ended_at) AS closed_plays,
           COALESCE(SUM(EXTRACT(EPOCH FROM (p.ended_at - p.started_at))), 0) / 3600.0 AS airtime_hours
    FROM video_plays p
    JOIN videos v ON v.id = p.video_id
    WHERE p.video_id IS NOT NULL
      AND v.state <> ''
      AND p.started_at >= @since
      AND p.started_at < @before
    GROUP BY v.state
),
churn AS (
    SELECT v.state AS state,
           COUNT(*) FILTER (WHERE e.event = 'login')  AS joins,
           COUNT(*) FILTER (WHERE e.event = 'logout') AS leaves
    FROM events e
    JOIN users u  ON u.platform = e.platform AND u.username = e.username
    JOIN videos v ON v.id = e.video_id
    WHERE e.event IN ('login', 'logout')
      AND e.video_id IS NOT NULL
      AND v.state <> ''
      AND u.is_bot = false
      AND e.date_created >= @since
      AND e.date_created < @before
    GROUP BY v.state
)
SELECT s.state,
       COALESCE(a.plays, 0)                              AS plays,
       COALESCE(a.closed_plays, 0)                       AS closed_plays,
       ROUND(COALESCE(a.airtime_hours, 0)::numeric, 2)::float8 AS airtime_hours,
       s.samples,
       s.live_samples,
       ROUND(s.avg_viewers::numeric, 1)::float8          AS avg_viewers,
       s.max_viewers,
       ROUND(COALESCE(s.avg_chatters, 0)::numeric, 1)::float8 AS avg_chatters,
       COALESCE(c.joins, 0)                              AS joins,
       COALESCE(c.leaves, 0)                             AS leaves,
       COALESCE(c.joins, 0) - COALESCE(c.leaves, 0)      AS net,
       ROUND(((COALESCE(c.joins, 0) - COALESCE(c.leaves, 0))
              / NULLIF(a.airtime_hours, 0))::numeric, 2)::float8 AS net_per_hour
FROM samples s
LEFT JOIN airtime a ON a.state = s.state
LEFT JOIN churn   c ON c.state = s.state
ORDER BY net_per_hour DESC NULLS LAST, avg_viewers DESC NULLS LAST, s.state
LIMIT @limit`

// regionsShown is how many states the board lists; the previous board reads
// further so a state that climbs into the list isn't called new.
const (
	regionsShown = 20
	regionsPrev  = 60
)

// regionPlatformsSQL names the platforms that contributed samples to the
// window. Unfiltered by min_samples for the same reason as the per-clip
// list: the question is which platforms were being sampled at all.
const regionPlatformsSQL = `
SELECT DISTINCT s.platform
FROM viewer_samples s
JOIN videos v ON v.id = s.video_id
WHERE s.video_id IS NOT NULL
  AND v.state <> ''
  AND s.sampled_at >= @since
ORDER BY s.platform`

func gatherRegionInsights(ctx context.Context, days int, now time.Time) (regionInsightsResponse, error) {
	out := regionInsightsResponse{Days: days, Regions: []regionInsight{}, Platforms: []string{}}
	db := database.GormDB().WithContext(ctx)
	since := insightsSince(now, days)
	if err := db.Raw(regionsSQL, sql.Named("since", since), sql.Named("before", openBefore),
		sql.Named("min_samples", regionMinSamples), sql.Named("limit", regionsShown)).
		Scan(&out.Regions).Error; err != nil {
		return out, fmt.Errorf("regions: %w", err)
	}
	prevSince, prevBefore := prevWindow(since, now)
	var prev []regionInsight
	if err := db.Raw(regionsSQL, sql.Named("since", prevSince), sql.Named("before", prevBefore),
		sql.Named("min_samples", regionMinSamples), sql.Named("limit", regionsPrev)).
		Scan(&prev).Error; err != nil {
		logQueryFailure(ctx, "previous region query failed", err, "days", days)
	} else {
		stampPrevRanks(out.Regions, prev, func(r regionInsight) string { return r.State },
			func(r *regionInsight, p *int) { r.PrevRank = p })
	}
	if err := db.
		Raw(regionPlatformsSQL, sql.Named("since", since)).
		Scan(&out.Platforms).Error; err != nil {
		return out, fmt.Errorf("region platforms: %w", err)
	}
	return out, nil
}

// regionInsightsHandler serves GET /api/insights/regions: per-state airtime,
// audience and join/leave churn over the ?days window.
func regionInsightsHandler(w http.ResponseWriter, r *http.Request) {
	days := insightsWindowDays(r, regionInsightsDefaultDays)
	payload, err := gatherRegionInsights(r.Context(), days, time.Now())
	if err != nil {
		logQueryFailure(r.Context(), "region insights query failed", err, "days", days)
		insightsError(w, "couldn't gather region insights")
		return
	}
	writeInsights(w, r, payload)
}

// The viewer series is the one insights endpoint that answers with a time
// series rather than a ranking: per-platform concurrent viewers and chat
// volume over a recent window, bucketed for a chart. Hours rather than days,
// because the question it answers is "how did today go".
const (
	viewerSeriesMinHours     = 1
	viewerSeriesMaxHours     = 24 * 7
	viewerSeriesDefaultHours = 24
	// How many buckets a window is cut into, whatever its length — enough to
	// draw a line on a phone, few enough that a week stays one small payload.
	viewerSeriesBuckets = 240
)

// viewerPoint is one bucket of one platform's audience.
type viewerPoint struct {
	// The bucket's start, in unix seconds.
	T int64 `json:"t"`
	// Mean concurrent viewers across the bucket's live ticks. Null when no
	// tick in the bucket carried a viewer count (a platform without the
	// endpoint, or offline the whole bucket).
	Viewers *float64 `json:"viewers"`
	// Chat messages that arrived during the bucket. Null when no tick in the
	// bucket had the counter wired.
	Chat *int64 `json:"chat"`
}

// viewerSeries is one platform's points, oldest first.
type viewerSeries struct {
	Platform string        `json:"platform"`
	Points   []viewerPoint `json:"points"`
}

type viewerSeriesResponse struct {
	Hours int `json:"hours"`
	// The bucket width in seconds, so a chart can draw gaps where a bucket
	// is missing rather than joining across them.
	Step   int            `json:"step"`
	Series []viewerSeries `json:"series"`
}

// viewerSeriesStep is the bucket width for a window: the window cut into
// viewerSeriesBuckets, rounded down to whole minutes and never under one,
// since the samples themselves land about a minute apart.
func viewerSeriesStep(hours int) int {
	return max(60, hours*3600/viewerSeriesBuckets/60*60)
}

// Offline ticks (live = false) are kept out of the viewer mean the way the
// region rollup keeps them out: an empty room and a dark channel both read
// zero and mean opposite things. Chat counts every tick — a message is a
// message whether or not the channel was live.
const viewerSeriesSQL = `
SELECT platform,
       (floor(extract(epoch FROM sampled_at) / @step) * @step)::bigint AS t,
       ROUND(AVG(viewers) FILTER (WHERE live IS NOT FALSE)::numeric, 1)::float8 AS viewers,
       SUM(chat_messages)                                                        AS chat
FROM viewer_samples
WHERE sampled_at >= now() - make_interval(hours => @hours)
GROUP BY platform, t
ORDER BY platform, t`

func gatherViewerSeries(ctx context.Context, hours int) (viewerSeriesResponse, error) {
	step := viewerSeriesStep(hours)
	out := viewerSeriesResponse{Hours: hours, Step: step, Series: []viewerSeries{}}
	var rows []struct {
		Platform string
		T        int64
		Viewers  *float64
		Chat     *int64
	}
	err := database.GormDB().WithContext(ctx).
		Raw(viewerSeriesSQL, sql.Named("hours", hours), sql.Named("step", step)).
		Scan(&rows).Error
	if err != nil {
		return out, fmt.Errorf("viewer series: %w", err)
	}
	// The rows arrive grouped by platform, so a change of platform starts a
	// new series.
	for _, row := range rows {
		if n := len(out.Series); n == 0 || out.Series[n-1].Platform != row.Platform {
			out.Series = append(out.Series, viewerSeries{Platform: row.Platform, Points: []viewerPoint{}})
		}
		last := &out.Series[len(out.Series)-1]
		last.Points = append(last.Points, viewerPoint{T: row.T, Viewers: row.Viewers, Chat: row.Chat})
	}
	return out, nil
}

// viewerSeriesHandler serves GET /api/insights/viewers: per-platform viewer
// and chat-volume buckets over the ?hours window.
func viewerSeriesHandler(w http.ResponseWriter, r *http.Request) {
	hours := queryInt(r, "hours", viewerSeriesDefaultHours, viewerSeriesMinHours, viewerSeriesMaxHours)
	payload, err := gatherViewerSeries(r.Context(), hours)
	if err != nil {
		logQueryFailure(r.Context(), "viewer series query failed", err, "hours", hours)
		insightsError(w, "couldn't gather the viewer series")
		return
	}
	writeInsights(w, r, payload)
}

// sessionStats is one platform's row in GET /api/insights/sessions: how long a
// human stays once they arrive, the number that says whether ambient viewing
// is working at all.
type sessionStats struct {
	Platform string `json:"platform"`
	// Sessions is the closed visits in the window: a login paired with the
	// logout carrying its session_id.
	Sessions      int     `json:"sessions"`
	MedianMinutes float64 `json:"median_minutes"`
	MeanMinutes   float64 `json:"mean_minutes"`
	P90Minutes    float64 `json:"p90_minutes"`
	// The buckets split Sessions, so they sum to it: a glance, not a
	// histogram. Under five minutes is roughly one chatter-list tick either
	// side of a visit, the drive-bys.
	Under5m    int `json:"under_5m"`
	Under30m   int `json:"under_30m"`
	Under2h    int `json:"under_2h"`
	TwoHoursUp int `json:"two_hours_up"`
}

// sessionInsightsResponse is the wire shape of GET /api/insights/sessions.
type sessionInsightsResponse struct {
	Days      int            `json:"days"`
	Platforms []sessionStats `json:"platforms"`
}

// visitsCTE pairs each login since @since with the logout sharing its
// session_id, one row per closed human visit with its platform, its login day
// and its length in minutes. Both sides are windowed, as orphanedSessionsSQL
// does it: a logout for a login in the window can only be at or after the
// window's start. Logins with no logout (an ungraceful exit, or a viewer still
// here) are left out rather than guessed at. The all-zero UUID is what a row without a session
// writes. Shared by sessionsSQL and playbackDailySQL.
const visitsCTE = `visits AS (
    SELECT l.platform,
           l.date_created::date AS day,
           EXTRACT(EPOCH FROM (o.date_created - l.date_created)) / 60.0 AS minutes
    FROM events l
    JOIN events o ON o.session_id = l.session_id
                 AND o.event = 'logout'
                 AND o.date_created >= @since
    JOIN users u  ON u.platform = l.platform AND u.username = l.username
    WHERE l.event = 'login'
      AND l.session_id IS NOT NULL
      AND l.session_id <> '00000000-0000-0000-0000-000000000000'
      AND l.date_created >= @since
      AND u.is_bot = false
      AND o.date_created >= l.date_created
)`

// sessionsSQL summarizes the visits per platform.
const sessionsSQL = `
WITH ` + visitsCTE + `
SELECT platform,
       COUNT(*) AS sessions,
       ROUND(percentile_cont(0.5) WITHIN GROUP (ORDER BY minutes)::numeric, 1)::float8 AS median_minutes,
       ROUND(AVG(minutes)::numeric, 1)::float8                                         AS mean_minutes,
       ROUND(percentile_cont(0.9) WITHIN GROUP (ORDER BY minutes)::numeric, 1)::float8 AS p90_minutes,
       COUNT(*) FILTER (WHERE minutes < 5)                     AS under5m,
       COUNT(*) FILTER (WHERE minutes >= 5  AND minutes < 30)  AS under30m,
       COUNT(*) FILTER (WHERE minutes >= 30 AND minutes < 120) AS under2h,
       COUNT(*) FILTER (WHERE minutes >= 120)                  AS two_hours_up
FROM visits
GROUP BY platform
ORDER BY platform`

func gatherSessionInsights(ctx context.Context, days int, since time.Time) (sessionInsightsResponse, error) {
	out := sessionInsightsResponse{Days: days, Platforms: []sessionStats{}}
	if err := database.GormDB().WithContext(ctx).
		Raw(sessionsSQL, sql.Named("since", since)).
		Scan(&out.Platforms).Error; err != nil {
		return out, fmt.Errorf("sessions: %w", err)
	}
	return out, nil
}

// sessionInsightsHandler serves GET /api/insights/sessions: per-platform
// human session length over the ?days window. ?bucket=day|week adds a series
// of closed visits, all platforms together, by login day.
func sessionInsightsHandler(w http.ResponseWriter, r *http.Request) {
	bucket, ok := insightsBucket(r)
	if !ok {
		badBucket(w)
		return
	}
	days := insightsWindowDays(r, sessionInsightsDefaultDays)
	since := insightsSince(time.Now(), days)
	payload, err := gatherSessionInsights(r.Context(), days, since)
	if err != nil {
		logQueryFailure(r.Context(), "session insights query failed", err, "days", days)
		insightsError(w, "couldn't gather session insights")
		return
	}
	if bucket == "" {
		writeInsights(w, r, payload)
		return
	}
	series, err := gatherBucketSeries[bucketCount](r.Context(), visitHits, bucket, since)
	if err != nil {
		logQueryFailure(r.Context(), "session series query failed", err, "days", days, "bucket", bucket)
		insightsError(w, "couldn't gather session insights")
		return
	}
	writeInsights(w, r, struct {
		sessionInsightsResponse
		Series []bucketCount `json:"series"`
	}{payload, series})
}
