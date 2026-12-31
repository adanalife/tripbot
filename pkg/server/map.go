package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/adanalife/tripbot/pkg/database"
	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/adanalife/tripbot/pkg/video"
)

// corpusRoute is the data seam the map-overlay endpoint reads through,
// overridable in tests so the handler renders without a DB.
var corpusRoute = video.CorpusRoute

// corpusEpsilonMeters is how far the drawn line may stray from the real one.
// Simplification keeps whichever points are needed to hold that bound, so the
// budget is spent on curves and switchbacks and nothing is spent on the
// straight interstate runs — which is what an evenly-spaced sample gets
// backwards. Measured over the corpus: 100 m keeps 9,465 of 398,684 points
// (65 KB gzipped) with every real bend intact. Lower it for more fidelity;
// 50 m roughly doubles the point count.
const corpusEpsilonMeters = 100

// maxCorpusPoints is a backstop on the simplified polyline, not the thing that
// decides its shape — corpusEpsilonMeters does that, and lands well under this.
// It exists so a future corpus several times the size can't quietly turn into a
// multi-megabyte response; if it ever binds, raise the epsilon rather than this.
const maxCorpusPoints = 25000

// corpusTTL is how long a built response is reused. The corpus only changes
// when new footage is ingested, and the handler's own Cache-Control promises
// the same hour downstream.
const corpusTTL = time.Hour

// corpusBuildTimeout bounds the read behind a build, which does not end with
// the request that started it.
const corpusBuildTimeout = time.Minute

// maxRouteGapMiles is the jump between consecutive clips above which the route
// is split into a new segment. The van often resumed recording hundreds of
// miles away (a new trip), and drawing a straight line across that gap is a
// rendering artifact, not real driving. Normal inter-clip spacing is a few
// miles, so this threshold cleanly separates trip boundaries from real travel.
const maxRouteGapMiles = 25

// corpusCache holds the built response so the route is read and simplified
// once an hour rather than once per click. Reading a few hundred thousand
// track points and simplifying them takes long enough to be worth not doing on
// a toggle, and the corpus only changes at ingest. Holding the encoded bytes
// (not the points) also keeps the JSON encode off the request path.
var corpusCache struct {
	sync.Mutex
	body []byte
	// trimmed is the trimmed-footage body, built from the same read.
	trimmed []byte
	// builtAt is zero until the first successful build; a failed read isn't
	// cached, so a DB blip doesn't pin an empty route for an hour.
	builtAt time.Time
}

// corpusBody returns the encoded route — or, with trimmed, only the stretches
// the trims left off the air — building both if the cache is cold or stale.
// A failed build serves the body it was meant to replace; with none yet it
// yields nil, which the handler serves as an empty route — the overlay is
// decoration, so it degrades rather than failing the page.
//
// The route itself is split without the trimmed points, so a trim never moves
// the line the map draws. The trimmed stretches are cut out of a split with them
// in, which carries a shared point across each band change: each one meets the
// route at the moment the trim cut it off.
func corpusBody(ctx context.Context, trimmed bool) []byte {
	corpusCache.Lock()
	defer corpusCache.Unlock()
	cached := func() []byte {
		if trimmed {
			return corpusCache.trimmed
		}
		return corpusCache.body
	}
	if corpusCache.body == nil || time.Since(corpusCache.builtAt) >= corpusTTL {
		// Every later ask is served from this build, so it outlives the one
		// that started it: a caller that hangs up mid-read would otherwise
		// cancel the query, and the next ask would start it over.
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), corpusBuildTimeout)
		defer cancel()
		pts := corpusRoute(buildCtx)
		if len(pts) == 0 {
			return cached()
		}
		aired := make([]video.RoutePoint, 0, len(pts))
		for _, p := range pts {
			if p.Band != video.BandTrimmed {
				aired = append(aired, p)
			}
		}
		var cut []routeSegment
		for _, seg := range splitOnGaps(pts, maxRouteGapMiles) {
			if seg.Band == video.BandTrimmed {
				cut = append(cut, seg)
			}
		}
		body, errBody := encodeSegments(splitOnGaps(aired, maxRouteGapMiles))
		trimmedBody, errTrimmed := encodeSegments(cut)
		if errBody != nil || errTrimmed != nil {
			slog.ErrorContext(ctx, "couldn't encode corpus route", "err", cmp.Or(errBody, errTrimmed))
			return cached()
		}
		slog.InfoContext(ctx, "built corpus route",
			"raw_points", len(pts), "trimmed_points", len(pts)-len(aired),
			"bytes", len(body), "trimmed_bytes", len(trimmedBody))
		corpusCache.body, corpusCache.trimmed, corpusCache.builtAt = body, trimmedBody, time.Now()
	}
	return cached()
}

// encodeSegments simplifies each segment in place and encodes the list; nil
// encodes as [] so a corpus with nothing trimmed still serves a JSON array.
func encodeSegments(segs []routeSegment) ([]byte, error) {
	if segs == nil {
		segs = []routeSegment{}
	}
	for i, seg := range segs {
		segs[i].Points = downsample(simplify(seg.Points, corpusEpsilonMeters), maxCorpusPoints)
	}
	return json.Marshal(segs)
}

// mapCorpusHandler serves GET /admin/map/corpus: the full dashcam route as JSON
// [{"band":…,"season":…,"points":[[lat,lng],…]},…] — a list of segments, broken
// wherever consecutive points jump more than maxRouteGapMiles (trip boundaries)
// or the band or season changes. One band and season per segment is what lets
// Leaflet color it: a polyline is a single color, so the split does the work
// a gradient would otherwise. Loaded lazily by the map's per-season route
// toggles, cached an hour (the corpus rarely changes).
//
// ?trimmed=1 serves, in the same shape, only the "trimmed" segments: footage
// the trims left off the air. It is a separate ask rather than a band in the
// default response because a reader that doesn't know the band draws it as a
// trusted or untrusted stretch of the route.
func mapCorpusHandler(w http.ResponseWriter, r *http.Request) {
	body := corpusBody(r.Context(), r.URL.Query().Get("trimmed") == "1")
	w.Header().Set("Content-Type", "application/json")
	if body == nil {
		// An unavailable route is retried on the next ask here, so the browser
		// must not hold the empty answer for the hour a built one is good for.
		body = []byte("[]")
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	if _, err := w.Write(body); err != nil {
		slog.ErrorContext(r.Context(), "couldn't write corpus route", "err", err)
	}
}

// corpusStats is the data seam the per-corpus stats endpoint reads through,
// overridable in tests.
var corpusStats = video.CorpusStats

// corpusStatsResponse is the wire shape of GET /admin/corpus/stats. Corpora is
// always an array, ordered by corpus name.
type corpusStatsResponse struct {
	Corpora []video.CorpusStat `json:"corpora"`
}

// corpusStatsHandler serves GET /admin/corpus/stats: per-corpus row counts by
// pipeline stage, for the console's pipeline page. Parked rows of a corpus
// that isn't airing yet are counted under their own name, so the page can
// read how far each one has come without them inflating the one on air.
func corpusStatsHandler(w http.ResponseWriter, r *http.Request) {
	stats, err := corpusStats(r.Context())
	if err != nil {
		logQueryFailure(r.Context(), "corpus stats query failed", err)
		insightsError(w, "couldn't count the corpora")
		return
	}
	writeInsights(w, r, corpusStatsResponse{Corpora: stats})
}

// routeSegment is one drawable run of the route: points that are contiguous in
// space and share a band and a season, so the whole thing renders as one
// colored polyline.
type routeSegment struct {
	Band   string       `json:"band"`
	Season string       `json:"season"`
	Points [][2]float64 `json:"points"`
}

// splitOnGaps breaks an ordered point list into contiguous segments, starting a
// new segment whenever the great-circle distance between consecutive points
// exceeds maxMiles, or the band or season changes. Returns an empty (non-nil) slice for
// empty input so the JSON is [] rather than null.
//
// A band change repeats the boundary point in both segments. Without it the
// line has a hole at every transition — and with 139 bridged clips scattered
// through the corpus that is 139 visible breaks in a line that never stopped.
func splitOnGaps(pts []video.RoutePoint, maxMiles float64) []routeSegment {
	segs := make([]routeSegment, 0)
	if len(pts) == 0 {
		return segs
	}
	cur := routeSegment{Band: pts[0].Band, Season: pts[0].Season, Points: [][2]float64{{pts[0].Lat, pts[0].Lng}}}
	for i := 1; i < len(pts); i++ {
		prev, p := pts[i-1], pts[i]
		xy := [2]float64{p.Lat, p.Lng}
		switch {
		case helpers.MilesBetween(prev.Lat, prev.Lng, p.Lat, p.Lng) > maxMiles, p.Season != cur.Season:
			// A season change is a different trip, so the two never join.
			segs = append(segs, cur)
			cur = routeSegment{Band: p.Band, Season: p.Season, Points: [][2]float64{xy}}
		case p.Band != cur.Band:
			// Carry the shared point across so the two colors meet.
			cur.Points = append(cur.Points, xy)
			segs = append(segs, cur)
			cur = routeSegment{Band: p.Band, Season: p.Season, Points: [][2]float64{xy}}
		default:
			cur.Points = append(cur.Points, xy)
		}
	}
	return append(segs, cur)
}

// simplify drops the points that don't change the shape of the line:
// Ramer–Douglas–Peucker, keeping every point that would otherwise sit more than
// epsilon meters from the simplified path. Endpoints are always kept, so a
// segment never shortens.
//
// This is the opposite trade to downsample. An evenly-spaced sample spends the
// same number of points on a straight interstate run as on a switchback, so
// raising its budget mostly buys more points on the straight parts; this spends
// them where the road actually bends.
func simplify(pts [][2]float64, epsilon float64) [][2]float64 {
	if len(pts) < 3 {
		return pts
	}
	keep := make([]bool, len(pts))
	keep[0], keep[len(pts)-1] = true, true

	// Explicit stack rather than recursion: the corpus is a few hundred
	// thousand points, and a pathological near-collinear run would recurse
	// once per point.
	type span struct{ i, j int }
	stack := []span{{0, len(pts) - 1}}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if s.j <= s.i+1 {
			continue
		}
		worst, at := 0.0, s.i
		for k := s.i + 1; k < s.j; k++ {
			if d := perpMeters(pts[k], pts[s.i], pts[s.j]); d > worst {
				worst, at = d, k
			}
		}
		if worst > epsilon {
			keep[at] = true
			stack = append(stack, span{s.i, at}, span{at, s.j})
		}
	}

	out := make([][2]float64, 0, len(pts)/8)
	for i, k := range keep {
		if k {
			out = append(out, pts[i])
		}
	}
	return out
}

// perpMeters is the distance in meters from p to the segment a–b. Degrees are
// scaled to meters about a's latitude and treated as flat — over the
// kilometer-scale spans this is asked about, the error from ignoring curvature
// is far below the epsilon it's compared against.
func perpMeters(p, a, b [2]float64) float64 {
	const metersPerDegreeLat = 110540
	metersPerDegreeLng := 111320 * math.Cos(a[0]*math.Pi/180)

	px := (p[1] - a[1]) * metersPerDegreeLng
	py := (p[0] - a[0]) * metersPerDegreeLat
	bx := (b[1] - a[1]) * metersPerDegreeLng
	by := (b[0] - a[0]) * metersPerDegreeLat

	lenSq := bx*bx + by*by
	if lenSq == 0 {
		return math.Hypot(px, py)
	}
	// Clamped projection, so a point beyond either end measures to that end
	// rather than to the infinite line through them.
	t := (px*bx + py*by) / lenSq
	t = min(max(t, 0), 1)
	return math.Hypot(px-t*bx, py-t*by)
}

// downsample returns at most max evenly-spaced points, always keeping the last
// one so the route reaches its end. max <= 0 or a short input is returned as-is.
func downsample(pts [][2]float64, max int) [][2]float64 {
	if max <= 0 || len(pts) <= max {
		return pts
	}
	step := (len(pts) + max - 1) / max
	out := make([][2]float64, 0, max+1)
	for i := 0; i < len(pts); i += step {
		out = append(out, pts[i])
	}
	if last := pts[len(pts)-1]; out[len(out)-1] != last {
		out = append(out, last)
	}
	return out
}

// mapRecentDefaultPoints matches the console's MAP_TRAIL_SIZE — the ring it is
// seeding holds this many breadcrumbs per platform, so asking for more would
// only fill a buffer that drops the excess on the next clip change.
const mapRecentDefaultPoints = 1000

// mapRecentMaxPoints bounds what a caller can ask for. The response is two
// float64s per point per platform, so the ceiling is a few hundred KB even
// with every platform live.
const mapRecentMaxPoints = 5000

// recentTrailsSQL returns the last @n breadcrumbs of each platform, oldest
// first within a platform so a caller can append them to a trail in order.
//
// The WHERE clause is the SQL form of the console's has_fix: a flagged clip is
// deliberately not on the map, and 0/0 is the no-GPS sentinel rather than a
// point in the Gulf of Guinea. video_plays denormalizes flagged/lat/lng at play
// time, so these are the values the clip carried on screen — which is what the
// live trail was drawn from too, and the reason this seed and the ring agree.
const recentTrailsSQL = `
SELECT platform, lat, lng
FROM (
    SELECT platform, lat, lng, started_at,
           ROW_NUMBER() OVER (PARTITION BY platform ORDER BY started_at DESC) AS rn
    FROM video_plays
    WHERE NOT flagged
      AND (lat <> 0 OR lng <> 0)
) recent
WHERE rn <= @n
ORDER BY platform, started_at`

// recentTrails reads the last n breadcrumbs per platform out of video_plays.
func recentTrails(ctx context.Context, n int) (map[string][][2]float64, error) {
	var rows []struct {
		Platform string
		Lat      float64
		Lng      float64
	}
	if err := database.GormDB().WithContext(ctx).
		Raw(recentTrailsSQL, sql.Named("n", n)).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string][][2]float64)
	for _, r := range rows {
		out[r.Platform] = append(out[r.Platform], [2]float64{r.Lat, r.Lng})
	}
	return out, nil
}

// mapRecentHandler serves GET /admin/map/recent?n=: {"twitch":[[lat,lng],…],…},
// each platform's recent breadcrumbs oldest first.
//
// The console draws its map trail from an in-memory ring the hub fills off the
// NATS video stream, so a fresh console pod's line is only as long as the
// stream's retention lets it replay — and all platforms share one subject, so
// the per-platform share of that is smaller still. This endpoint is the durable
// answer to the same question: trail length becomes a property of the database
// rather than of stream retention and console uptime.
func mapRecentHandler(w http.ResponseWriter, r *http.Request) {
	n := queryInt(r, "n", mapRecentDefaultPoints, 1, mapRecentMaxPoints)
	trails, err := recentTrails(r.Context(), n)
	if err != nil {
		logQueryFailure(r.Context(), "recent trails query failed", err, "n", n)
		http.Error(w, `{"error":"couldn't read recent trails"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(trails); err != nil {
		slog.ErrorContext(r.Context(), "couldn't write recent trails", "err", err)
	}
}

// mapMomentsDefaultHours and mapMomentsMaxHours bound how far back
// /admin/map/moments looks; mapMomentsLimit caps the pins a busy window can
// put on the map, newest kept.
const (
	mapMomentsDefaultHours = 24
	mapMomentsMaxHours     = 7 * 24
	mapMomentsLimit        = 200
)

// mapMoment is one viewer action placed where it belongs on the map: a
// timewarp at the clip it landed on, a guess at the clip being guessed.
type mapMoment struct {
	// Kind is "timewarp" or "guess".
	Kind     string    `json:"kind"`
	Username string    `json:"username"`
	Platform string    `json:"platform"`
	At       time.Time `json:"at"`
	Lat      float64   `json:"lat"`
	Lng      float64   `json:"lng"`
	// State is the state the clip is in: where a warp landed, or a guess's answer.
	State string `json:"state"`
	// Guessed and Correct are set on guesses only.
	Guessed string `json:"guessed,omitempty"`
	Correct bool   `json:"correct"`
}

// A timewarp row's video_id is the clip the warp left; meta.to is where it
// landed, which is where the pin goes. A correct guess warps as its reward, and
// that warp is left out: the guess already marks the moment. Flagged clips and
// the 0/0 no-GPS sentinel are skipped for the same reasons recentTrailsSQL
// skips them.
const mapMomentsSQL = `
SELECT CASE e.event WHEN 'timewarp' THEN 'timewarp' ELSE 'guess' END AS kind,
       e.username, e.platform, e.date_created AS at,
       v.lat, v.lng, COALESCE(v.state, '') AS state,
       COALESCE(e.meta->>'guessed', '') AS guessed,
       COALESCE((e.meta->>'correct')::boolean, false) AS correct
FROM events e
JOIN videos v ON v.id = CASE e.event
                          WHEN 'timewarp' THEN (e.meta->>'to')::int
                          ELSE e.video_id
                        END
WHERE e.event IN ('timewarp', 'guess_submitted')
  AND e.date_created > now() - make_interval(hours => @hours)
  AND NOT (e.event = 'timewarp' AND e.meta->>'source' = 'guess')
  AND NOT v.flagged
  AND (v.lat <> 0 OR v.lng <> 0)
ORDER BY e.date_created DESC
LIMIT @limit`

// mapMoments reads the last hours of timewarps and guesses, newest first.
func mapMoments(ctx context.Context, hours int) ([]mapMoment, error) {
	moments := []mapMoment{}
	err := database.GormDB().WithContext(ctx).
		Raw(mapMomentsSQL, sql.Named("hours", hours), sql.Named("limit", mapMomentsLimit)).
		Scan(&moments).Error
	return moments, err
}

// mapMomentsHandler serves GET /admin/map/moments?hours=: the recent timewarps
// and guesses as a JSON list, each with the coordinates of the clip it belongs
// at, for the console's map pins.
func mapMomentsHandler(w http.ResponseWriter, r *http.Request) {
	hours := queryInt(r, "hours", mapMomentsDefaultHours, 1, mapMomentsMaxHours)
	moments, err := mapMoments(r.Context(), hours)
	if err != nil {
		logQueryFailure(r.Context(), "map moments query failed", err, "hours", hours)
		http.Error(w, `{"error":"couldn't read map moments"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(moments); err != nil {
		slog.ErrorContext(r.Context(), "couldn't write map moments", "err", err)
	}
}
