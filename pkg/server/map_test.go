package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/video"
	"gorm.io/gorm"
)

// withCorpusRoute stages the route the handler reads, and clears the built
// response either side of the test. Without the reset a second test would be
// served the first one's cached body — the cache is process-wide by design, so
// staging a route is only meaningful alongside dropping it.
func withCorpusRoute(t *testing.T, pts [][2]float64) {
	t.Helper()
	withRoutePoints(t, trusted(pts))
}

// withRoutePoints is the banded form; withCorpusRoute is the shorthand for the
// common case where every point is a read one.
func withRoutePoints(t *testing.T, pts []video.RoutePoint) {
	t.Helper()
	saved := corpusRoute
	t.Cleanup(func() { corpusRoute = saved; resetCorpusCache() })
	corpusRoute = func(context.Context) []video.RoutePoint { return pts }
	resetCorpusCache()
}

// trusted tags plain coordinates as read ones, so a test that doesn't care
// about banding doesn't have to say so at every point.
func trusted(pts [][2]float64) []video.RoutePoint {
	out := make([]video.RoutePoint, len(pts))
	for i, p := range pts {
		out[i] = video.RoutePoint{Lat: p[0], Lng: p[1], Band: video.BandTrusted}
	}
	return out
}

func resetCorpusCache() {
	corpusCache.Lock()
	defer corpusCache.Unlock()
	corpusCache.body, corpusCache.trimmed, corpusCache.builtAt = nil, nil, time.Time{}
}

func TestMapCorpusHandler(t *testing.T) {
	withCorpusRoute(t, [][2]float64{{41.5, -110.2}, {41.6, -110.3}})

	rec := httptest.NewRecorder()
	mapCorpusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil))

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var got []routeSegment
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body not valid JSON: %v\n%s", err, rec.Body.String())
	}
	// The two seeded points are ~9 miles apart (< the gap threshold) and share
	// a band, so they stay in a single segment.
	if len(got) != 1 || len(got[0].Points) != 2 ||
		got[0].Points[0][0] != 41.5 || got[0].Points[1][1] != -110.3 {
		t.Errorf("route = %v, want one segment of the two seeded points", got)
	}
	if got[0].Band != video.BandTrusted {
		t.Errorf("band = %q, want %q", got[0].Band, video.BandTrusted)
	}
}

// A bridged stretch has to arrive as its own segment, or the map cannot color
// it: a Leaflet polyline is one color, so the split is what carries the band.
// The boundary point belongs to both, so the two colors meet rather than
// leaving a hole in a line the van never stopped driving.
func TestSplitOnGaps_SplitsWhereTheBandChanges(t *testing.T) {
	pts := []video.RoutePoint{
		{Lat: 41.50, Lng: -110.20, Band: video.BandTrusted},
		{Lat: 41.51, Lng: -110.21, Band: video.BandTrusted},
		{Lat: 41.52, Lng: -110.22, Band: video.BandSynthetic},
		{Lat: 41.53, Lng: -110.23, Band: video.BandTrusted},
	}
	segs := splitOnGaps(pts, maxRouteGapMiles)

	if len(segs) != 3 {
		t.Fatalf("got %d segments, want 3: %v", len(segs), segs)
	}
	bands := []string{segs[0].Band, segs[1].Band, segs[2].Band}
	want := []string{video.BandTrusted, video.BandSynthetic, video.BandTrusted}
	for i := range want {
		if bands[i] != want[i] {
			t.Errorf("segment %d band = %q, want %q", i, bands[i], want[i])
		}
	}
	// Each boundary point is repeated, so consecutive segments share an end.
	if segs[0].Points[len(segs[0].Points)-1] != segs[1].Points[0] {
		t.Errorf("segments 0 and 1 do not meet: %v vs %v", segs[0].Points, segs[1].Points)
	}
	if segs[1].Points[len(segs[1].Points)-1] != segs[2].Points[0] {
		t.Errorf("segments 1 and 2 do not meet: %v vs %v", segs[1].Points, segs[2].Points)
	}
}

// Trimmed footage stays out of the default route, which is the same line it
// was without it, and ?trimmed=1 serves only those stretches — each one
// carrying the aired point it meets, so the map draws it touching the route.
func TestMapCorpusHandler_TrimmedIsItsOwnAsk(t *testing.T) {
	withRoutePoints(t, []video.RoutePoint{
		{Lat: 41.50, Lng: -110.20, Band: video.BandTrimmed, Season: video.CorpusS2},
		{Lat: 41.51, Lng: -110.21, Band: video.BandTrusted, Season: video.CorpusS2},
		{Lat: 41.52, Lng: -110.22, Band: video.BandTrusted, Season: video.CorpusS2},
		{Lat: 41.53, Lng: -110.23, Band: video.BandTrimmed, Season: video.CorpusS2},
	})
	get := func(url string) []routeSegment {
		t.Helper()
		rec := httptest.NewRecorder()
		mapCorpusHandler(rec, httptest.NewRequest(http.MethodGet, url, nil))
		var got []routeSegment
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: body not valid JSON: %v\n%s", url, err, rec.Body.String())
		}
		return got
	}

	route := get("/admin/map/corpus")
	if want := [][2]float64{{41.51, -110.21}, {41.52, -110.22}}; len(route) != 1 ||
		route[0].Band != video.BandTrusted || !reflect.DeepEqual(route[0].Points, want) {
		t.Errorf("route = %v, want one trusted segment of the two aired points", route)
	}

	trims := get("/admin/map/corpus?trimmed=1")
	want := []routeSegment{
		{Band: video.BandTrimmed, Season: video.CorpusS2, Points: [][2]float64{{41.50, -110.20}, {41.51, -110.21}}},
		{Band: video.BandTrimmed, Season: video.CorpusS2, Points: [][2]float64{{41.53, -110.23}}},
	}
	if !reflect.DeepEqual(trims, want) {
		t.Errorf("trims = %v, want %v", trims, want)
	}
}

// A corpus with nothing trimmed answers the trimmed ask with an empty array,
// not null.
func TestMapCorpusHandler_NothingTrimmedIsAnEmptyArray(t *testing.T) {
	withCorpusRoute(t, [][2]float64{{41.5, -110.2}, {41.6, -110.3}})
	rec := httptest.NewRecorder()
	mapCorpusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/map/corpus?trimmed=1", nil))
	if body := rec.Body.String(); body != "[]" {
		t.Errorf("body = %q, want []", body)
	}
}

// The seasons are separate trips: where one ends and the next begins is a new
// segment carrying its own season, with no shared point bridging the two.
func TestSplitOnGaps_SplitsWhereTheSeasonChanges(t *testing.T) {
	pts := []video.RoutePoint{
		{Lat: 41.50, Lng: -110.20, Band: video.BandTrusted, Season: video.CorpusS1},
		{Lat: 41.51, Lng: -110.21, Band: video.BandTrusted, Season: video.CorpusS1},
		{Lat: 41.52, Lng: -110.22, Band: video.BandTrusted, Season: video.CorpusS2},
	}
	segs := splitOnGaps(pts, maxRouteGapMiles)
	if len(segs) != 2 {
		t.Fatalf("got %d segments, want 2: %v", len(segs), segs)
	}
	if segs[0].Season != video.CorpusS1 || segs[1].Season != video.CorpusS2 {
		t.Errorf("seasons = %q,%q, want s1,s2", segs[0].Season, segs[1].Season)
	}
	if len(segs[0].Points) != 2 || len(segs[1].Points) != 1 {
		t.Errorf("segment sizes = %d,%d, want 2,1", len(segs[0].Points), len(segs[1].Points))
	}
}

func TestSplitOnGaps(t *testing.T) {
	// Two clusters of nearby points separated by a cross-country jump should
	// split into two segments.
	pts := [][2]float64{
		{41.50, -110.20}, {41.51, -110.21}, // Wyoming
		{34.05, -118.24}, {34.06, -118.25}, // Los Angeles — ~700mi away
	}
	segs := splitOnGaps(trusted(pts), maxRouteGapMiles)
	if len(segs) != 2 {
		t.Fatalf("got %d segments, want 2: %v", len(segs), segs)
	}
	if len(segs[0].Points) != 2 || len(segs[1].Points) != 2 {
		t.Errorf("segment sizes = %d,%d, want 2,2", len(segs[0].Points), len(segs[1].Points))
	}

	// A contiguous run under the threshold stays a single segment.
	near := [][2]float64{{41.50, -110.20}, {41.55, -110.25}, {41.60, -110.30}}
	if segs := splitOnGaps(trusted(near), maxRouteGapMiles); len(segs) != 1 {
		t.Errorf("contiguous run split into %d segments, want 1", len(segs))
	}

	// Empty input returns a non-nil empty slice (encodes as [] not null).
	if segs := splitOnGaps(nil, maxRouteGapMiles); segs == nil || len(segs) != 0 {
		t.Errorf("empty input = %v, want non-nil empty slice", segs)
	}
}

func TestDownsample(t *testing.T) {
	short := [][2]float64{{1, 1}, {2, 2}}
	if out := downsample(short, 10); len(out) != 2 {
		t.Errorf("short input: len = %d, want 2 (unchanged)", len(out))
	}
	if out := downsample(short, 0); len(out) != 2 {
		t.Errorf("max<=0: should return input unchanged")
	}

	big := make([][2]float64, 1000)
	for i := range big {
		big[i] = [2]float64{float64(i), 0}
	}
	out := downsample(big, 100)
	if len(out) > 101 {
		t.Errorf("downsampled len = %d, want <= 101", len(out))
	}
	if out[len(out)-1] != big[len(big)-1] {
		t.Errorf("last point not preserved: got %v want %v", out[len(out)-1], big[len(big)-1])
	}
}

// The route is read once and reused: a click on the toggle shouldn't re-read a
// few hundred thousand track points from the DB.
func TestMapCorpusHandler_CachesTheBuiltRoute(t *testing.T) {
	reads := 0
	saved := corpusRoute
	t.Cleanup(func() { corpusRoute = saved; resetCorpusCache() })
	corpusRoute = func(context.Context) []video.RoutePoint {
		reads++
		return trusted([][2]float64{{41.5, -110.2}, {41.6, -110.3}})
	}
	resetCorpusCache()

	for range 3 {
		mapCorpusHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil))
	}
	if reads != 1 {
		t.Errorf("read the route %d times, want 1", reads)
	}
}

// The hourly rebuild failing must not blank a route the map already had.
func TestMapCorpusHandler_AFailedRefreshServesThePreviousRoute(t *testing.T) {
	pts := trusted([][2]float64{{41.5, -110.2}, {41.6, -110.3}})
	saved := corpusRoute
	t.Cleanup(func() { corpusRoute = saved; resetCorpusCache() })
	corpusRoute = func(context.Context) []video.RoutePoint { return pts }
	resetCorpusCache()

	get := func() string {
		rec := httptest.NewRecorder()
		mapCorpusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil))
		return rec.Body.String()
	}
	built := get()
	if !strings.Contains(built, "41.5") {
		t.Fatalf("body = %s, want the built route", built)
	}

	pts = nil
	corpusCache.Lock()
	corpusCache.builtAt = time.Now().Add(-2 * corpusTTL)
	corpusCache.Unlock()
	if got := get(); got != built {
		t.Errorf("body after a failed refresh = %s, want the previous route %s", got, built)
	}
}

// A failed read must not be cached, or one DB blip pins an empty overlay for
// the whole TTL.
func TestMapCorpusHandler_EmptyRouteIsNotCached(t *testing.T) {
	reads := 0
	saved := corpusRoute
	t.Cleanup(func() { corpusRoute = saved; resetCorpusCache() })
	corpusRoute = func(context.Context) []video.RoutePoint { reads++; return nil }
	resetCorpusCache()

	rec := httptest.NewRecorder()
	mapCorpusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil))
	mapCorpusHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil))

	if reads != 2 {
		t.Errorf("read the route %d times, want 2 (a failed read isn't cached)", reads)
	}
	if body := rec.Body.String(); body != "[]" {
		t.Errorf("body = %q, want [] for an unavailable route", body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store so the browser asks again", cc)
	}
}

// simplify has to keep the shape and drop the filler: a corner survives, the
// points along a straight run don't, and the endpoints are never dropped.
func TestSimplify(t *testing.T) {
	// An L: east along a parallel, then north. The corner is the only interior
	// point that carries shape.
	corner := [][2]float64{{40.0, -105.0}, {40.0, -104.99}, {40.0, -104.98}, {40.01, -104.98}, {40.02, -104.98}}
	got := simplify(corner, 100)
	if len(got) != 3 {
		t.Errorf("simplified an L to %d points, want 3 (both ends + the corner): %v", len(got), got)
	}
	if got[0] != corner[0] || got[len(got)-1] != corner[len(corner)-1] {
		t.Errorf("endpoints changed: %v", got)
	}
	if len(got) == 3 && got[1] != corner[2] {
		t.Errorf("kept %v as the corner, want %v", got[1], corner[2])
	}

	// A dead-straight run collapses to its endpoints whatever its length.
	straight := make([][2]float64, 500)
	for i := range straight {
		straight[i] = [2]float64{40.0, -105.0 + float64(i)*0.001}
	}
	if got := simplify(straight, 100); len(got) != 2 {
		t.Errorf("simplified a straight line to %d points, want 2", len(got))
	}

	// A tighter bound keeps more of the same curve — the knob has to work in
	// the direction the comment claims.
	curve := make([][2]float64, 200)
	for i := range curve {
		f := float64(i) / 199
		curve[i] = [2]float64{40.0 + 0.05*f*f, -105.0 + 0.2*f}
	}
	loose, tight := simplify(curve, 250), simplify(curve, 25)
	if len(tight) <= len(loose) {
		t.Errorf("epsilon 25 kept %d points, epsilon 250 kept %d; tighter must keep more", len(tight), len(loose))
	}

	// Too short to have an interior point comes back untouched.
	for _, short := range [][][2]float64{nil, {{1, 2}}, {{1, 2}, {3, 4}}} {
		if got := simplify(short, 100); len(got) != len(short) {
			t.Errorf("simplify(%v) = %v, want it unchanged", short, got)
		}
	}
}

// Every kept point must be within epsilon of the line the simplified route
// draws — the guarantee the endpoint's payload budget is chosen against.
func TestSimplify_HonorsTheErrorBound(t *testing.T) {
	pts := make([][2]float64, 1000)
	for i := range pts {
		f := float64(i) / 999
		pts[i] = [2]float64{40.0 + 0.3*math.Sin(f*6), -105.0 + 0.5*f}
	}
	const eps = 100
	out := simplify(pts, eps)
	if len(out) >= len(pts) {
		t.Fatalf("simplify kept %d of %d points, expected a real reduction", len(out), len(pts))
	}

	// Walk the original, measuring each point against the simplified span it
	// falls inside.
	j, worst := 0, 0.0
	for _, p := range pts {
		if j+1 < len(out) && p == out[j+1] {
			j++
		}
		if j+1 >= len(out) {
			break
		}
		if d := perpMeters(p, out[j], out[j+1]); d > worst {
			worst = d
		}
	}
	if worst > eps {
		t.Errorf("a dropped point sits %.0f m off the simplified line, want <= %d m", worst, eps)
	}
}

// seedTrailPlay inserts a video_plays row with the coordinates the clip carried
// on screen — the shape the map trail is drawn from.
func seedTrailPlay(t *testing.T, db *gorm.DB, platform string, lat, lng float64, flagged bool, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO video_plays (platform, lat, lng, flagged, started_at)
	                VALUES (?, ?, ?, ?, ?)`, platform, lat, lng, flagged, at).Error
	if err != nil {
		t.Fatalf("insert play for %s: %v", platform, err)
	}
}

func TestRecentTrails(t *testing.T) {
	db := testdb.New(t)
	base := time.Now().Add(-time.Hour)

	// Two platforms interleaved in time, so a per-platform partition is the
	// only thing that returns three points each rather than the newest six.
	for i := range 3 {
		seedTrailPlay(t, db, "twitch", 40+float64(i), -100, false, base.Add(time.Duration(2*i)*time.Minute))
		seedTrailPlay(t, db, "youtube", 30+float64(i), -90, false, base.Add(time.Duration(2*i+1)*time.Minute))
	}
	// Neither of these belongs on a map: a flagged clip is deliberately hidden,
	// and 0/0 is the no-GPS sentinel.
	seedTrailPlay(t, db, "twitch", 41, -101, true, base.Add(time.Hour))
	seedTrailPlay(t, db, "twitch", 0, 0, false, base.Add(2*time.Hour))

	got, err := recentTrails(t.Context(), 10)
	if err != nil {
		t.Fatalf("recentTrails: %v", err)
	}
	want := map[string][][2]float64{
		"twitch":  {{40, -100}, {41, -100}, {42, -100}},
		"youtube": {{30, -90}, {31, -90}, {32, -90}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recentTrails = %v, want %v", got, want)
	}
}

func TestRecentTrailsKeepsTheNewestNPerPlatform(t *testing.T) {
	db := testdb.New(t)
	base := time.Now().Add(-time.Hour)
	for i := range 5 {
		seedTrailPlay(t, db, "twitch", float64(i), -100, false, base.Add(time.Duration(i)*time.Minute))
	}

	got, err := recentTrails(t.Context(), 2)
	if err != nil {
		t.Fatalf("recentTrails: %v", err)
	}
	// The two newest, still oldest-first — a trail is appended to, so the order
	// within the window is not the order the window was chosen by.
	want := map[string][][2]float64{"twitch": {{3, -100}, {4, -100}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recentTrails(n=2) = %v, want %v", got, want)
	}
}

func TestMapRecentHandlerServesEmptyObjectWithNoPlays(t *testing.T) {
	testdb.New(t)

	rec := httptest.NewRecorder()
	mapRecentHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/map/recent", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "{}" {
		t.Errorf("body = %q, want %q", got, "{}")
	}
}

// seedMapVideo inserts a clip with a place on the map and returns its id.
func seedMapVideo(t *testing.T, db *gorm.DB, slug, state string, lat, lng float64, flagged bool) int {
	t.Helper()
	id := seedVideo(t, db, slug, state, "", nil)
	if err := db.Exec(`UPDATE videos SET lat = ?, lng = ?, flagged = ? WHERE id = ?`, lat, lng, flagged, id).Error; err != nil {
		t.Fatalf("place video %s: %v", slug, err)
	}
	return id
}

// seedMoment inserts a timewarp or guess_submitted row airing over videoID.
func seedMoment(t *testing.T, db *gorm.DB, username, event string, videoID int, meta string, at time.Time) {
	t.Helper()
	err := db.Exec(`INSERT INTO events (platform, username, event, video_id, meta, date_created)
	                VALUES ('twitch', ?, ?, ?, ?, ?)`, username, event, videoID, meta, at).Error
	if err != nil {
		t.Fatalf("insert %s for %s: %v", event, username, err)
	}
}

func TestMapMoments(t *testing.T) {
	db := testdb.New(t)
	now := time.Now()
	kansas := seedMapVideo(t, db, "2018_0514_224501_001", "Kansas", 38.5, -98.2, false)
	texas := seedMapVideo(t, db, "2018_0515_224501_002", "Texas", 31.1, -97.3, false)
	hidden := seedMapVideo(t, db, "2018_0516_224501_003", "Ohio", 40.1, -82.9, true)
	noGPS := seedMapVideo(t, db, "2018_0517_224501_004", "Utah", 0, 0, false)
	to := func(id int) string { return fmt.Sprintf(`{"source":"command","to":%d}`, id) }

	// A warp is pinned where it landed, not at the clip it left.
	seedMoment(t, db, "alice", "timewarp", texas, to(kansas), now.Add(-3*time.Hour))
	// A guess is pinned at the clip being guessed.
	seedMoment(t, db, "bob", "guess_submitted", texas, `{"guessed":"Ohio","actual":"Texas","correct":false}`, now.Add(-2*time.Hour))
	// A correct guess and the warp it earned are one moment: the guess.
	seedMoment(t, db, "carol", "guess_submitted", texas, `{"guessed":"Texas","actual":"Texas","correct":true}`, now.Add(-time.Hour))
	seedMoment(t, db, "carol", "timewarp", texas, fmt.Sprintf(`{"source":"guess","to":%d}`, kansas), now.Add(-time.Hour))
	// None of these has a place on the map: a hidden clip, the no-GPS
	// sentinel, a warp that recorded no landing, and one outside the window.
	seedMoment(t, db, "dave", "timewarp", texas, to(hidden), now.Add(-time.Hour))
	seedMoment(t, db, "dave", "timewarp", texas, to(noGPS), now.Add(-time.Hour))
	seedMoment(t, db, "dave", "timewarp", texas, `{"source":"command"}`, now.Add(-time.Hour))
	seedMoment(t, db, "erin", "timewarp", texas, to(kansas), now.Add(-30*time.Hour))

	got, err := mapMoments(t.Context(), 24)
	if err != nil {
		t.Fatalf("mapMoments: %v", err)
	}
	for i := range got {
		got[i].At = time.Time{}
	}
	want := []mapMoment{
		{Kind: "guess", Username: "carol", Platform: "twitch", Lat: 31.1, Lng: -97.3, State: "Texas", Guessed: "Texas", Correct: true},
		{Kind: "guess", Username: "bob", Platform: "twitch", Lat: 31.1, Lng: -97.3, State: "Texas", Guessed: "Ohio"},
		{Kind: "timewarp", Username: "alice", Platform: "twitch", Lat: 38.5, Lng: -98.2, State: "Kansas"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mapMoments(24) =\n %+v, want\n %+v", got, want)
	}

	wider, err := mapMoments(t.Context(), 48)
	if err != nil {
		t.Fatalf("mapMoments: %v", err)
	}
	if len(wider) != 4 || wider[3].Username != "erin" {
		t.Errorf("mapMoments(48) = %+v, want the three above then erin's warp", wider)
	}
}

// The console iterates the list without a null check.
func TestMapMomentsHandlerServesEmptyListWithNoEvents(t *testing.T) {
	testdb.New(t)

	rec := insightsGET(t, "/admin/map/moments", mapMomentsHandler)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
		t.Errorf("body = %q, want %q", got, "[]")
	}
}

// Each corpus is counted on its own, with every counter a filter over the
// same rows: a parked season-2 clip lands under s2, not in s1's total.
func TestCorpusStatsHandler(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	zeros := "[" + strings.TrimSuffix(strings.Repeat("0,", 1152), ",") + "]"
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus, reviewed_at, flagged, coord_confidence) VALUES
		 (1, '2018_0514_224501_001', 's1', now(), false, 0.95),
		 (2, '2018_0514_224801_002', 's1', now(), true, 0.5),
		 (3, '2026_0101_120000_003', 's2', NULL, false, NULL),
		 (4, '2026_0101_120300_004', 's2', now(), false, 0.8)`,
		`INSERT INTO frame_embeddings (video_id, ts_sec, source_ts_sec, embedding, model) VALUES
		 (1, 0, 0, '` + zeros + `', 'test'), (1, 1, 1, '` + zeros + `', 'test'), (4, 0, 0, '` + zeros + `', 'test')`,
	} {
		if err := db.WithContext(ctx).Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}

	rec := insightsGET(t, "/admin/corpus/stats", corpusStatsHandler)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got corpusStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []video.CorpusStat{
		{Corpus: "s1", Rows: 2, Reviewed: 2, Flagged: 1, Tracked: 1, Embedded: 1},
		{Corpus: "s2", Rows: 2, Reviewed: 1, Flagged: 0, Tracked: 1, Embedded: 1},
	}
	if !reflect.DeepEqual(got.Corpora, want) {
		t.Errorf("got  %+v\nwant %+v", got.Corpora, want)
	}
}

// An empty table is {"corpora":[]}, never null — the console iterates it.
func TestCorpusStatsHandler_EmptyDataShape(t *testing.T) {
	testdb.New(t)
	rec := insightsGET(t, "/admin/corpus/stats", corpusStatsHandler)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"corpora":[]}` {
		t.Errorf("status = %d, body = %s, want 200 {\"corpora\":[]}", rec.Code, rec.Body.String())
	}
}

// A caller that hangs up mid-read must not take the build with it: the read
// goes on, and the next ask is served from the cache instead of starting over.
func TestMapCorpusHandler_ABuildOutlivesTheAskThatStartedIt(t *testing.T) {
	reads := 0
	saved := corpusRoute
	t.Cleanup(func() { corpusRoute = saved; resetCorpusCache() })
	corpusRoute = func(ctx context.Context) []video.RoutePoint {
		reads++
		if ctx.Err() != nil {
			return nil // what CorpusRoute returns for a canceled query
		}
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("the build's read has no deadline")
		}
		return trusted([][2]float64{{41.5, -110.2}, {41.6, -110.3}})
	}
	resetCorpusCache()

	gone, hangUp := context.WithCancel(context.Background())
	hangUp()
	req := httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil).WithContext(gone)
	mapCorpusHandler(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	mapCorpusHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/map/corpus", nil))
	if reads != 1 {
		t.Errorf("corpus read %d times, want 1: the hung-up ask's build should have been kept", reads)
	}
	if rec.Body.String() == "[]" {
		t.Error("the ask after a hung-up one got an empty route")
	}
}
