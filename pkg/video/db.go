package video

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/adanalife/tripbot/pkg/database"
	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/helpers"
	"gorm.io/gorm"
)

// LoadOrCreate() will look up the video in the DB,
// or add it to the DB if it's not there yet
func LoadOrCreate(ctx context.Context, path string) (Video, error) {
	slug := slug(path)

	vid, err := load(ctx, "slug = ?", slug)
	if err != nil {
		// create a new video
		vid, err = create(ctx, slug)
	}

	return vid, err
}

// load() fetches a Video from the DB by the given GORM conditions: a primary
// key, or a query fragment and its args.
func load(ctx context.Context, conds ...any) (Video, error) {
	var vid Video
	result := database.GormDB().WithContext(ctx).First(&vid, conds...)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return Video{}, errors.New("no matches found")
	}
	return vid, result.Error
}

// create will create a new Video from a slug. The returned Video is the
// inserted row: save() fills in the derived fields, the DB-assigned ID, and
// the autoCreateTime date_created.
func create(ctx context.Context, file string) (Video, error) {
	if file == "" {
		return Video{}, errors.New("no file provided")
	}
	slug := slug(file)

	// validate the dash string
	if err := validate(slug); err != nil {
		return Video{}, err
	}

	// DateCreated is left unset so GORM's autoCreateTime stamps it on insert
	// (see Video struct in type.go).
	newVid := Video{Slug: slug}
	if err := newVid.save(ctx); err != nil {
		slog.ErrorContext(ctx, "error saving to DB", "err", err)
		return Video{}, err
	}
	return newVid, nil
}

// save() fills in the fields derived from the slug, then inserts the video.
// It writes through the receiver, so a caller holding a freshly built Video
// gets the DB-assigned ID and date_created back.
func (v *Video) save(ctx context.Context) error {
	// Nothing runs OCR at runtime, so a clip created here has no GPS fix.
	v.Flagged = true
	v.CoordSource = CoordSourceMissing

	if v.Corpus == "" {
		v.Corpus = slugCorpus(v.Slug)
	}
	v.DateFilmed = v.toDate()
	return database.GormDB().WithContext(ctx).Create(v).Error
}

// nextUnflaggedQuery walks the next_vid chain server-side from a starting id
// and stops at the first unflagged clip. The path array is the cycle guard: a
// chain that loops back on itself ends the recursion rather than spinning.
// The deepest row reached is either the unflagged answer or the dead end that
// explains why there isn't one — chain_next names the id the walk could not
// follow, and next_exists tells a dangling link apart from a closed loop.
const nextUnflaggedQuery = `
	WITH RECURSIVE walk AS (
		SELECT v.id, v.next_vid, v.flagged, ARRAY[v.id] AS path
		FROM videos v
		WHERE v.id = @start
	UNION ALL
		SELECT n.id, n.next_vid, n.flagged, w.path || n.id
		FROM walk w
		JOIN videos n ON n.id = w.next_vid
		WHERE w.flagged AND NOT n.id = ANY(w.path)
	)
	SELECT v.*,
	       w.next_vid AS chain_next,
	       EXISTS (SELECT 1 FROM videos x WHERE x.id = w.next_vid) AS next_exists
	FROM walk w
	JOIN videos v ON v.id = w.id
	ORDER BY array_length(w.path, 1) DESC
	LIMIT 1`

// NextUnflagged() finds the next unflagged video by following the next_vid
// chain forward from this one. The walk happens in a single statement, so the
// number of hops costs no extra round trips. A broken chain or a cycle of
// flagged videos returns an error naming where the walk stopped.
func (v Video) NextUnflagged(ctx context.Context) (Video, error) {
	startID := v.NextVid.Int64

	var row struct {
		Video
		ChainNext  sql.NullInt64
		NextExists bool
	}
	result := database.GormDB().WithContext(ctx).
		Raw(nextUnflaggedQuery, sql.Named("start", startID)).Scan(&row)
	if result.Error != nil {
		return Video{}, result.Error
	}
	if result.RowsAffected == 0 {
		return Video{}, fmt.Errorf("broken next_vid chain at id %d: no matches found", startID)
	}
	if !row.Flagged {
		return row.Video, nil
	}
	if !row.NextExists {
		return Video{}, fmt.Errorf("broken next_vid chain at id %d", row.ChainNext.Int64)
	}
	return Video{}, errors.New("no unflagged video found in next_vid chain")
}

func (v Video) SetNextVid(ctx context.Context, nextVid Video) error {
	return database.GormDB().WithContext(ctx).Model(&v).Update("next_vid", nextVid.ID).Error
}

// validate accepts a slug in one season's filename shape. A season-2
// original (no _s offset) is not a clip and is refused along with everything
// else, so the runtime fallback can never mint a row for one.
func validate(slug string) error {
	if slugCorpus(slug) == "" {
		return fmt.Errorf("slug %q is in no season's filename shape", slug)
	}
	return nil
}

// randomByStateQuery picks one clip filmed in a state by skipping a random
// number of its rows, so the database reads a single row out of the match set
// rather than sorting the whole set to take the first. The count and the skip
// share one statement, so no clip can be added or removed between them.
const randomByStateQuery = `
	SELECT * FROM videos
	WHERE state = ? AND corpus IN ?
	OFFSET floor(random() * (SELECT count(*) FROM videos WHERE state = ? AND corpus IN ?))
	LIMIT 1`

// FindRandomByState returns a random clip filmed in `state` from the live
// corpora — the set playout airs, so the pick is never a clip playout would
// refuse. A clip airs whether or not anyone has reviewed it.
func FindRandomByState(ctx context.Context, state string, live []string) (Video, error) {
	var vid Video

	// convert to long form
	if len(state) == 2 {
		state = helpers.StateAbbrevToState(state)
		if state == "" {
			return vid, fmt.Errorf("unable to parse state abbrev")
		}
	}
	// title-case the state (it's stored in the DB like that)
	state = helpers.TitlecaseState(state)

	result := database.GormDB().WithContext(ctx).
		Raw(randomByStateQuery, state, live, state, live).
		Scan(&vid)
	if result.Error != nil {
		slog.ErrorContext(ctx, "error fetching vid from DB", "err", result.Error)
		return vid, result.Error
	}
	if result.RowsAffected == 0 {
		return vid, terrors.ErrNoFootageForState
	}
	return vid, nil
}

// nextDaytimeScanLimit caps how many upcoming clips FindNextDaytime pulls in
// one query. A day of driving is at most a few hundred three-minute clips, so
// this is far more than enough to reach the following morning even across multi-day gaps in
// the trip, while bounding the scan for a chat command.
const nextDaytimeScanLimit = 5000

// FindNextDaytime returns the first daytime clip filmed on a later local
// calendar day than `after` — the "skip to the next morning" target behind
// !daytime. The dashcam corpus is daytime driving footage, so from a dusk or
// night clip the next daylight is the following day's first daylight clip; this
// walks clips in film order and returns it. Clips without a GPS fix are skipped
// (daytime needs coords to resolve sunrise/sunset), and so are clips outside
// the live corpora. Returns a terrors.ErrNoDaytimeFound when no later daytime
// clip exists in the scanned window.
func FindNextDaytime(ctx context.Context, after Video, live []string) (Video, error) {
	// Baseline calendar day: the current clip's local day when it has a fix,
	// else its raw filmed day (a flagged clip has no coords to localize).
	afterDay := time.Date(after.DateFilmed.Year(), after.DateFilmed.Month(), after.DateFilmed.Day(), 0, 0, 0, 0, time.UTC)
	if after.Lat != 0 || after.Lng != 0 {
		afterDay = helpers.LocalDate(after.DateFilmed, after.Lat, after.Lng)
	}

	var clips []Video
	err := database.GormDB().WithContext(ctx).
		Where("corpus IN ? AND date_filmed > ? AND NOT flagged AND (lat != 0 OR lng != 0)", live, after.DateFilmed).
		Order("date_filmed").
		Limit(nextDaytimeScanLimit).
		Find(&clips).Error
	if err != nil {
		return Video{}, err
	}

	for _, clip := range clips {
		if !helpers.LocalDate(clip.DateFilmed, clip.Lat, clip.Lng).After(afterDay) {
			continue // same (or earlier) local day as the current clip
		}
		if helpers.IsDaytime(clip.DateFilmed, clip.Lat, clip.Lng) {
			return clip, nil
		}
	}
	return Video{}, terrors.ErrNoDaytimeFound
}

// A clip with a per-moment track worth drawing contributes that whole track;
// one without contributes the single fix it has, so a gap in the coords stage's
// coverage bends the route slightly rather than breaking the line. Ordering is
// (film time, offset into the clip) — by clip alone the points inside a clip
// come back in whatever order the scan found them, which draws a scribble.
//
// The confidence rides along so the map can band the line by where each stretch
// came from. It is the clip's, repeated on every one of that clip's points,
// which is what makes a band a contiguous run rather than a per-point property.
//
// Trimmed footage rides along, marked: a clip's track covers the whole piece it
// was cut from, and a row with no ts_sec is a second the trim left out. Ordering
// by source_ts_sec puts a trimmed head or tail exactly where it was driven. The
// third branch is a season-2 piece auto-trim dropped whole — it has no clip, so
// its track lives in piece_tracks, placed in film order by the start its slug
// names (stem clock plus the piece's offset, the same sum date_filmed holds).
// A piece that later aired has its track on its clip, so it is skipped here.
const corpusRouteQuery = `
SELECT lat, lng, coord_confidence, corpus, trimmed FROM (
    SELECT c.lat, c.lng, v.coord_confidence, v.corpus, v.date_filmed, c.source_ts_sec AS sec,
           c.ts_sec IS NULL AS trimmed
    FROM video_coords c JOIN videos v ON v.id = c.video_id
    WHERE NOT v.flagged AND v.coord_confidence >= @minConfidence
  UNION ALL
    SELECT v.lat, v.lng, v.coord_confidence, v.corpus, v.date_filmed, 0, false
    FROM videos v
    WHERE NOT v.flagged AND (v.lat != 0 OR v.lng != 0)
      AND (v.coord_confidence IS NULL OR v.coord_confidence < @minConfidence)
  UNION ALL
    SELECT (p->>1)::float8, (p->>2)::float8, t.confidence, 's2',
           to_timestamp(left(t.slug, 14), 'YYYYMMDDHH24MISS')::timestamp AT TIME ZONE 'UTC'
             + substring(t.slug from '_s([0-9]+)$')::int * interval '1 second',
           (p->>0)::float8, true
    FROM piece_tracks t CROSS JOIN jsonb_array_elements(t.points) p
    WHERE t.confidence >= @minConfidence
      AND NOT EXISTS (SELECT 1 FROM videos v WHERE v.slug = t.slug)
) t ORDER BY date_filmed, sec`

// CorpusRoute returns the GPS coordinates of the whole route the van drove,
// ordered along it — the admin map's background-route overlay.
//
// This is the per-moment track, not one point per clip: at clip granularity
// every curve, switchback and cloverleaf of the trip is drawn as a straight
// chord between points ~4 miles apart. Flagged clips and 0/0 are excluded.
// Returns nil on error.
//
// Each point carries the band its clip falls in, so the caller can draw the
// bridged stretches differently from the read ones, and its season, so the
// caller can draw each trip on its own. A synthetic track is drawn
// because the map wants the road's shape, which it has; it is still far too
// coarse to answer a question with, which is why CoordAt keeps the higher bar.
// Footage the trims left out is BandTrimmed whatever its confidence, since
// what it says is "not on air", not how well it was read.
//
// The result is large — a few hundred thousand points — and callers are
// expected to simplify before serving it. See pkg/server's map handler.
func CorpusRoute(ctx context.Context) []RoutePoint {
	type coord struct {
		Lat             float64
		Lng             float64
		CoordConfidence *float64
		Corpus          string
		Trimmed         bool
	}
	var rows []coord
	err := database.GormDB().WithContext(ctx).
		Raw(corpusRouteQuery, sql.Named("minConfidence", minRouteConfidence)).
		Scan(&rows).Error
	if err != nil {
		slog.ErrorContext(ctx, "corpus route query failed", "err", err)
		return nil
	}
	out := make([]RoutePoint, len(rows))
	for i, r := range rows {
		band := RouteBand(r.CoordConfidence)
		if r.Trimmed {
			band = BandTrimmed
		}
		out[i] = RoutePoint{Lat: r.Lat, Lng: r.Lng, Band: band, Season: Season(r.Corpus)}
	}
	return out
}

// CorpusStat is how far one corpus's clips have come through the pipeline:
// how many rows it holds, how many a person has reviewed, how many are
// flagged, how many carry a trusted track, and how many are embedded.
type CorpusStat struct {
	Corpus   string `json:"corpus"`
	Rows     int64  `json:"rows"`
	Reviewed int64  `json:"reviewed"`
	Flagged  int64  `json:"flagged"`
	Tracked  int64  `json:"tracked"`
	Embedded int64  `json:"embedded"`
}

// One GROUP BY over videos; each counter is a FILTER on the same scan. Tracked
// is the map's trusted band (RouteBand): a confidence at or above the gate every
// coordinate consumer applies. Embedded is an EXISTS rather than a join so a
// clip with many frames still counts once.
const corpusStatsQuery = `
SELECT v.corpus,
       COUNT(*) AS "rows",
       COUNT(*) FILTER (WHERE v.reviewed_at IS NOT NULL) AS reviewed,
       COUNT(*) FILTER (WHERE v.flagged) AS flagged,
       COUNT(*) FILTER (WHERE v.coord_confidence >= @minConfidence) AS tracked,
       COUNT(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM frame_embeddings e WHERE e.video_id = v.id)) AS embedded
FROM videos v
GROUP BY v.corpus
ORDER BY v.corpus`

// CorpusStats counts each corpus's clips by pipeline stage, ordered by corpus
// name. A corpus with no rows is absent rather than zeroed; an empty table
// yields an empty, non-nil slice.
func CorpusStats(ctx context.Context) ([]CorpusStat, error) {
	out := []CorpusStat{}
	err := database.GormDB().WithContext(ctx).
		Raw(corpusStatsQuery, sql.Named("minConfidence", MinCoordConfidence)).
		Scan(&out).Error
	return out, err
}

// nextStateQuery walks the next_vid chain from a clip to the first unflagged
// clip in another state, and totals the length of every clip that airs before
// it, the starting one included. A clip's length is its track's last fix, or
// three minutes without one, the same measure as viewstats.PlayMilesSQL. The
// hop cap bounds a chain that loops or never leaves the state.
const nextStateQuery = `
	WITH RECURSIVE walk AS (
		SELECT v.id, v.next_vid, v.state, v.flagged, 0 AS hops
		FROM videos v WHERE v.id = @start
		UNION ALL
		SELECT n.id, n.next_vid, n.state, n.flagged, w.hops + 1
		FROM walk w
		JOIN videos n ON n.id = w.next_vid
		WHERE w.hops < 2000 AND (w.hops = 0 OR w.flagged OR w.state = '' OR w.state = @state)
	), hit AS (
		SELECT hops, state FROM walk
		WHERE hops > 0 AND NOT flagged AND state <> '' AND state <> @state
		ORDER BY hops LIMIT 1
	)
	SELECT hit.state, SUM(COALESCE(
		(SELECT NULLIF(MAX(c.ts_sec), 0) FROM video_coords c
		 WHERE c.video_id = w.id AND c.ts_sec IS NOT NULL), 180)) AS seconds
	FROM hit
	JOIN walk w ON w.hops < hit.hops AND (w.hops = 0 OR NOT w.flagged)
	GROUP BY hit.state`

// NextState is the state the footage reaches next if nothing interrupts it,
// and how long the clips before it run, counted from the start of this one.
// ok is false when this clip has no state or the chain ahead never leaves it.
func (v Video) NextState(ctx context.Context) (state string, until time.Duration, ok bool) {
	if v.State == "" {
		return "", 0, false
	}
	var row struct {
		State   string
		Seconds float64
	}
	res := database.GormDB().WithContext(ctx).
		Raw(nextStateQuery, sql.Named("start", v.ID), sql.Named("state", v.State)).Scan(&row)
	if res.Error != nil {
		slog.ErrorContext(ctx, "next-state walk failed", "err", res.Error, "video_id", v.ID)
		return "", 0, false
	}
	if res.RowsAffected == 0 {
		return "", 0, false
	}
	return row.State, time.Duration(row.Seconds * float64(time.Second)), true
}
