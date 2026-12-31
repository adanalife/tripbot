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

	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/video"
	"github.com/gorilla/mux"
)

func videoGET(t *testing.T, id string) *httptest.ResponseRecorder {
	t.Helper()
	r := mux.NewRouter()
	r.Handle("/api/videos/{id}", http.HandlerFunc(videoHandler)).Methods("GET")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/videos/"+id, nil))
	return rec
}

// One clip's record: its place, its neighbors and their tracks, every airing
// on every platform, counted, and its filming time both as the dashcam's clock
// read it and as the real UTC instant — 22:48 in Moab in May is MDT, UTC-6.
func TestVideoHandler(t *testing.T) {
	db := testdb.New(t)
	// Clips 6 → 7 → 8 are chained by next_vid alone, as the corpus is: clip 7
	// finds 6 as the clip whose next_vid names it. Clip 6 has no track, so its
	// side reads empty rather than failing the page.
	orig, origSource := clipTrack, clipSourceTrack
	t.Cleanup(func() { clipTrack, clipSourceTrack = orig, origSource })
	clipTrack = func(_ context.Context, v video.Video) []video.TrackPoint {
		switch v.ID {
		case 7:
			return []video.TrackPoint{{Sec: 0, Lat: 38.5, Lng: -109.5}, {Sec: 30, Lat: 38.6, Lng: -109.6}}
		case 8:
			return []video.TrackPoint{{Sec: 0, Lat: 38.7, Lng: -109.7}}
		}
		return nil
	}
	// Clip 7 was cut 10 s into its recording: the source track is longer and
	// on the recording's clock.
	clipSourceTrack = func(_ context.Context, v video.Video) []video.TrackPoint {
		if v.ID == 7 {
			return []video.TrackPoint{{Sec: 0, Lat: 38.4, Lng: -109.4}, {Sec: 10, Lat: 38.5, Lng: -109.5}, {Sec: 40, Lat: 38.6, Lng: -109.6}}
		}
		return nil
	}
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO videos (id, slug, state, lat, lng, next_vid) VALUES (6, '2018_0514_224501_012', 'Utah', 38.5, -109.5, 7)`,
		`INSERT INTO videos (id, slug, state, city, city_m, lat, lng, next_vid, date_filmed, coord_source, coord_confidence)
		 VALUES (7, '2018_0514_224801_013', 'Utah', 'Moab', 0, 38.57, -109.55, 8, '2018-05-14 22:48:01+00', 'track', 0.5)`,
		`INSERT INTO videos (id, slug, state, lat, lng) VALUES (8, '2018_0514_225101_014', 'Utah', 38.7, -109.7)`,
		`INSERT INTO video_plays (platform, video_id, started_at) VALUES
		 ('twitch', 7, '2026-10-01 00:00:00+00'), ('youtube', 7, '2026-10-02 00:00:00+00'), ('twitch', 9, now())`,
	} {
		if err := db.WithContext(ctx).Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}

	rec := videoGET(t, "7")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got videoDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	zero, half, prev, next := 0.0, 0.5, int64(6), int64(8)
	want := videoDetail{
		ID: 7, File: "2018_0514_224801_013.MP4", State: "Utah", City: "Moab", CityM: &zero,
		Place: "Moab, Utah", Lat: 38.57, Lng: -109.55, Corpus: "s1",
		CoordSource: "track", CoordConfidence: &half,
		RecordedAt: "2018-05-14T22:48:01Z", RecordedAtUTC: "2018-05-15T04:48:01Z",
		PrevID: &prev, NextID: &next,
		Plays: 2, LastPlayedAt: "2026-10-02T00:00:00Z",
		Track:       [][3]float64{{0, 38.5, -109.5}, {30, 38.6, -109.6}},
		SourceTrack: [][3]float64{{0, 38.4, -109.4}, {10, 38.5, -109.5}, {40, 38.6, -109.6}},
		PrevTrack:   [][3]float64{},
		NextTrack:   [][3]float64{{0, 38.7, -109.7}},
		Moments:     []moment{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestVideoHandler_Misses(t *testing.T) {
	testdb.New(t)
	if rec := videoGET(t, "404"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id: status = %d, want 404", rec.Code)
	}
	if rec := videoGET(t, "abc"); rec.Code != http.StatusBadRequest {
		t.Errorf("non-numeric id: status = %d, want 400", rec.Code)
	}
}

func momentPOST(t *testing.T, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := mux.NewRouter()
	r.Handle("/api/videos/{id}/moments", http.HandlerFunc(videoMomentsHandler)).Methods("POST")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/videos/"+id+"/moments", strings.NewReader(body)))
	return rec
}

// A mark is stored on the original recording's clock and read back on the
// clip's: clip 7 is a trim starting 15s into its original, so a star at 30s
// into the clip lands at 45s and reads back at 30s. Marking it again replaces
// its note; removing it takes it off.
func TestVideoMomentsHandler(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, state, lat, lng) VALUES (7, '2018_0514_224801_013', 'Utah', 38.57, -109.55)`,
		`INSERT INTO video_coords (video_id, ts_sec, source_ts_sec, lat, lng, source) VALUES (7, 10, 25, 38.5, -109.5, 'ocr')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	moments := func() []moment {
		t.Helper()
		got, err := momentsOf(context.Background(), db, 7)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	for _, body := range []string{
		`{"kind":"star","sec":30}`,
		`{"kind":"star","sec":30,"note":"the canyon opens up"}`,
		`{"kind":"bad_coord","sec":10.1}`,
	} {
		if rec := momentPOST(t, "7", body); rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	var src float64
	db.Raw(`SELECT source_ts_sec FROM video_moments WHERE kind = 'star'`).Scan(&src)
	if src != 45 {
		t.Errorf("stored source_ts_sec = %v, want 45", src)
	}
	got := moments()
	if len(got) != 2 || got[0].Kind != "bad_coord" || math.Abs(*got[0].Sec-10.1) > 0.01 ||
		got[1].Kind != "star" || *got[1].Sec != 30 || got[1].Note != "the canyon opens up" {
		t.Errorf("got %+v", got)
	}

	// A fractional second read back (REAL, so not exactly 10.1) still
	// removes its mark.
	for _, body := range []string{
		`{"kind":"star","sec":30,"remove":true}`,
		fmt.Sprintf(`{"kind":"bad_coord","sec":%v,"remove":true}`, *got[0].Sec),
	} {
		if rec := momentPOST(t, "7", body); rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", body, rec.Code)
		}
	}
	if got := moments(); len(got) != 0 {
		t.Errorf("after remove got %+v, want none", got)
	}

	for body, code := range map[string]int{
		`{"kind":"nope","sec":1}`:  http.StatusBadRequest,
		`{"kind":"star"}`:          http.StatusBadRequest,
		`{"kind":"star","sec":-1}`: http.StatusBadRequest,
	} {
		if rec := momentPOST(t, "7", body); rec.Code != code {
			t.Errorf("%s: status = %d, want %d", body, rec.Code, code)
		}
	}
	if rec := momentPOST(t, "99", `{"kind":"star","sec":1}`); rec.Code != http.StatusNotFound {
		t.Errorf("missing clip: status = %d, want 404", rec.Code)
	}
}

func sourceGET(t *testing.T, stem string) *httptest.ResponseRecorder {
	t.Helper()
	r := mux.NewRouter()
	r.Handle("/api/sources/{stem}", http.HandlerFunc(sourceHandler)).Methods("GET")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sources/"+stem, nil))
	return rec
}

// One original's pieces, in offset order, with the ingested originals either
// side in film order; a stem that differs by one digit doesn't match through
// the LIKE wildcard, and an original with nothing ingested yet is a 404. The
// source carries its corpus and every airing of its own clips; each clip its
// place and filming times, where a clip with no fix has no real-UTC time.
func TestSourceHandler(t *testing.T) {
	db := testdb.New(t)
	orig := clipTracks
	t.Cleanup(func() { clipTracks = orig })
	clipTracks = func(context.Context, []video.Video) (track, source map[int][]video.TrackPoint) {
		return map[int][]video.TrackPoint{3: {{Sec: 0, Lat: 35.1, Lng: -106.6}, {Sec: 20, Lat: 35.2, Lng: -106.7}}}, nil
	}
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus, lat, lng, state, city, city_m, date_filmed)
		 VALUES (3, '20260501120000_000123_s0120', 's2', 35.1, -106.6, 'New Mexico', 'Albuquerque', 0, '2026-05-01 12:02:00+00')`,
		`INSERT INTO videos (id, slug, corpus, date_filmed) VALUES (2, '20260501120000_000123_s0000', 's2', '2026-05-01 12:00:00+00')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (4, '20260501120000_010123_s0000', 's2')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (5, '20260430090000_000001_s0300', 's2fast')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (6, '20260430090000_000001_s0000', 's2fast')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (7, '2018_0514_224801_013', 's1')`,
		`INSERT INTO video_plays (platform, video_id, started_at) VALUES
		 ('twitch', 2, now()), ('twitch', 3, now()), ('youtube', 3, now()), ('twitch', 4, now())`,
		`INSERT INTO video_cuts (slug, proposal, ruling) VALUES
		 ('20260501120000_000123_s0000', '{"verdict":"keep"}', NULL),
		 ('20260501120000_000123_s0300', '{"verdict":"drop"}', '{"verdict":"drop"}'),
		 ('20260502080000_000124_s0000', '{"verdict":"drop"}', NULL)`,
		`INSERT INTO piece_tracks (slug, confidence, points) VALUES
		 ('20260501120000_000123_s0300', 0.9, '[[0, 35.3, -106.8], [10, 35.4, -106.9]]'),
		 ('20260501120000_000123_s0000', 0.5, '[[0, 1, 1]]')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := sourceGET(t, "20260501120000_000123")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got sourceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := sourceResponse{Stem: "20260501120000_000123", Corpus: "s2", Clips: []sourceClip{
		{ID: 2, Slug: "20260501120000_000123_s0000", RecordedAt: "2026-05-01T12:00:00Z",
			Track: [][3]float64{}, SourceTrack: [][3]float64{}},
		{ID: 3, Slug: "20260501120000_000123_s0120", Lat: 35.1, Lng: -106.6,
			Place: "Albuquerque, New Mexico", RecordedAt: "2026-05-01T12:02:00Z", RecordedAtUTC: "2026-05-01T18:02:00Z",
			Track: [][3]float64{{0, 35.1, -106.6}, {20, 35.2, -106.7}}, SourceTrack: [][3]float64{}},
	}, Plays: 3, Prev: "20260430090000_000001", Next: "20260501120000_010123"}
	// A dropped piece has a cut row and no clip; the cuts are checked apart
	// because jsonb hands back its own spacing.
	cuts := got.Cuts
	got.Cuts = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if len(cuts) != 2 || cuts[0].Slug != "20260501120000_000123_s0000" || cuts[1].Slug != "20260501120000_000123_s0300" {
		t.Fatalf("cuts = %+v", cuts)
	}
	if string(cuts[0].Ruling) != "null" || !strings.Contains(string(cuts[1].Ruling), `"drop"`) {
		t.Errorf("rulings = %s, %s", cuts[0].Ruling, cuts[1].Ruling)
	}
	// A dropped piece carries its own track; one below the confidence bar
	// carries none.
	if string(cuts[0].Track) != "[]" || strings.ReplaceAll(string(cuts[1].Track), " ", "") != "[[0,35.3,-106.8],[10,35.4,-106.9]]" {
		t.Errorf("tracks = %s, %s", cuts[0].Track, cuts[1].Track)
	}
	// Every piece of a source dropped: no clips, still its cuts.
	if rec := sourceGET(t, "20260502080000_000124"); rec.Code != http.StatusOK {
		t.Errorf("all-dropped source: status = %d, want 200", rec.Code)
	}
	// The first original has nothing before it; season 1 is never a neighbor.
	rec = sourceGET(t, "20260430090000_000001")
	got = sourceResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Prev != "" || got.Next != "20260501120000_000123" {
		t.Errorf("first source: prev %q next %q", got.Prev, got.Next)
	}
	if rec := sourceGET(t, "20260501120000_999999"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown stem: status = %d, want 404", rec.Code)
	}
	if rec := sourceGET(t, "2018_0514_224801_013"); rec.Code != http.StatusBadRequest {
		t.Errorf("season-1 slug: status = %d, want 400", rec.Code)
	}
}

func footageGET(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := mux.NewRouter()
	r.Handle("/api/footage/days", http.HandlerFunc(footageDaysHandler)).Methods("GET")
	r.Handle("/api/footage/days/{day}", http.HandlerFunc(footageDayHandler)).Methods("GET")
	r.Handle("/api/footage/dropped", http.HandlerFunc(footageDroppedHandler)).Methods("GET")
	r.Handle("/api/footage/proposals", http.HandlerFunc(footageProposalsHandler)).Methods("GET")
	r.Handle("/api/footage/rulings", http.HandlerFunc(footageRulingsHandler)).Methods("GET")
	r.Handle("/api/footage/reports", http.HandlerFunc(footageReportsHandler)).Methods("GET")
	r.Handle("/api/footage/near", http.HandlerFunc(footageNearHandler)).Methods("GET")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// Days come off the slug's own clock for both cameras, so a season-2 clip at
// 23:30 on the camera stays on its day whatever date_filmed says in UTC; a
// slug of neither shape is on no day.
func TestFootageDays(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus, date_filmed) VALUES (2, '20260307233000_000009_s0120', 's2', '2026-03-08 06:30:00+00')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (1, '20260307154839_000001_s0000', 's2')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (3, '2018_0514_224801_013', 's1')`,
		`INSERT INTO videos (id, slug, corpus) VALUES (4, 'odd-name', 's1')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := footageGET(t, "/api/footage/days")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var days []footageDay
	if err := json.Unmarshal(rec.Body.Bytes(), &days); err != nil {
		t.Fatal(err)
	}
	if want := []footageDay{{"2018-05-14", 1}, {"2026-03-07", 2}}; !reflect.DeepEqual(days, want) {
		t.Errorf("days = %+v, want %+v", days, want)
	}

	rec = footageGET(t, "/api/footage/days/2026-03-07")
	var day footageDayResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &day); err != nil {
		t.Fatal(err)
	}
	if len(day.Clips) != 2 || day.Clips[0].ID != 1 || day.Clips[1].ID != 2 {
		t.Errorf("day clips = %+v, want ids 1 then 2", day.Clips)
	}
	if rec := footageGET(t, "/api/footage/days/2026-03-09"); rec.Code != http.StatusNotFound {
		t.Errorf("empty day: status = %d, want 404", rec.Code)
	}
	if rec := footageGET(t, "/api/footage/days/march"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad day: status = %d, want 400", rec.Code)
	}
}

// The clips nearest a point come back nearest first, with no fix-less or
// flagged clip among them; at 45°N a degree of longitude is ~0.7 of a degree
// of latitude, so the clip 0.13° east beats the one 0.1° north.
func TestFootageNear(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, lat, lng) VALUES (1, '2018_0514_224801_001', 45.1, -100)`,
		`INSERT INTO videos (id, slug, lat, lng) VALUES (2, '2018_0514_224801_002', 45, -99.87)`,
		`INSERT INTO videos (id, slug, lat, lng) VALUES (3, '2018_0514_224801_003', 46, -100)`,
		`INSERT INTO videos (id, slug, lat, lng) VALUES (4, '2018_0514_224801_004', 0, 0)`,
		`INSERT INTO videos (id, slug, lat, lng, flagged) VALUES (5, '2018_0514_224801_005', 45, -100, true)`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	ids := func(path string) []int {
		t.Helper()
		rec := footageGET(t, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", path, rec.Code, rec.Body.String())
		}
		var clips []sourceClip
		if err := json.Unmarshal(rec.Body.Bytes(), &clips); err != nil {
			t.Fatal(err)
		}
		out := []int{}
		for _, c := range clips {
			out = append(out, c.ID)
		}
		return out
	}
	if got, want := ids("/api/footage/near?lat=45&lng=-100"), []int{2, 1, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("near = %v, want %v", got, want)
	}
	if got, want := ids("/api/footage/near?lat=45&lng=-100&n=1"), []int{2}; !reflect.DeepEqual(got, want) {
		t.Errorf("n=1 = %v, want %v", got, want)
	}
	for _, bad := range []string{"?lat=45", "?lat=91&lng=0", "?lat=45&lng=-100&n=0", "?lat=x&lng=1"} {
		if rec := footageGET(t, "/api/footage/near"+bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", bad, rec.Code)
		}
	}
}

// A piece is listed when either auto-trim or a reviewer dropped it whole,
// newest footage first, with the clip it aired as when a reviewer kept it.
// The review queue is the unruled trims and drops in film order: a keep
// needs no ruling, and a ruled piece is done whatever the ruling said.
func TestFootageProposals(t *testing.T) {
	db := testdb.New(t)
	if err := db.Exec(`INSERT INTO video_cuts (slug, proposal, ruling) VALUES
		 ('20260502080000_000124_s0000', '{"verdict":"drop"}', NULL),
		 ('20260501120000_000123_s0180', '{"verdict":"trim","cuts":[{"start":0,"end":25}]}', NULL),
		 ('20260501120000_000123_s0000', '{"verdict":"keep"}', NULL),
		 ('20260501120000_000123_s0360', '{"verdict":"drop"}', '{"verdict":"keep"}')`).Error; err != nil {
		t.Fatal(err)
	}
	rec := footageGET(t, "/api/footage/proposals")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got []proposedCut
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, c := range got {
		slugs = append(slugs, c.Slug)
	}
	want := []string{"20260501120000_000123_s0180", "20260502080000_000124_s0000"}
	if !reflect.DeepEqual(slugs, want) {
		t.Fatalf("slugs = %v, want %v", slugs, want)
	}
	if !strings.Contains(string(got[0].Proposal), `"cuts"`) {
		t.Fatalf("proposal passed through = %s", got[0].Proposal)
	}
}

func TestFootageDropped(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus) VALUES (9, '20260502080000_000124_s0180', 's2')`,
		`INSERT INTO video_cuts (slug, proposal, ruling) VALUES
		 ('20260501120000_000123_s0000', '{"verdict":"drop"}', NULL),
		 ('20260501120000_000123_s0180', '{"verdict":"trim"}', NULL),
		 ('20260502080000_000124_s0000', '{"verdict":"keep"}', '{"verdict":"drop"}'),
		 ('20260502080000_000124_s0180', '{"verdict":"drop"}', '{"verdict":"keep"}')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := footageGET(t, "/api/footage/dropped")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got []droppedCut
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, c := range got {
		slugs = append(slugs, c.Slug)
	}
	want := []string{"20260502080000_000124_s0180", "20260502080000_000124_s0000", "20260501120000_000123_s0000"}
	if !reflect.DeepEqual(slugs, want) {
		t.Fatalf("slugs = %v, want %v", slugs, want)
	}
	if got[0].VideoID != 9 || got[1].VideoID != 0 || !strings.Contains(string(got[1].Ruling), "drop") {
		t.Errorf("got %+v", got)
	}
}

// Only ruled pieces are listed, the newest ruling first; a ruling with no
// time follows the timed ones, newest footage first.
func TestFootageRulings(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus) VALUES (9, '20260501120000_000123_s0000', 's2')`,
		`INSERT INTO video_cuts (slug, proposal, ruling) VALUES
		 ('20260501120000_000123_s0000', '{"verdict":"drop"}', '{"verdict":"keep","at":"2026-12-17T09:00:00Z"}'),
		 ('20260501120000_000123_s0180', '{"verdict":"trim"}', NULL),
		 ('20260502080000_000124_s0000', '{"verdict":"trim"}', '{"verdict":"drop"}'),
		 ('20260501120000_000123_s0360', '{"verdict":"drop"}', '{"verdict":"drop"}'),
		 ('20260430120000_000122_s0000', '{"verdict":"drop"}', '{"verdict":"drop","at":"2026-12-18T09:00:00Z"}')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := footageGET(t, "/api/footage/rulings")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got []droppedCut
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, c := range got {
		slugs = append(slugs, c.Slug)
	}
	want := []string{
		"20260430120000_000122_s0000",
		"20260501120000_000123_s0000",
		"20260502080000_000124_s0000",
		"20260501120000_000123_s0360",
	}
	if !reflect.DeepEqual(slugs, want) {
		t.Fatalf("slugs = %v, want %v", slugs, want)
	}
	if got[1].VideoID != 9 || !strings.Contains(string(got[1].Ruling), "keep") {
		t.Errorf("got %+v", got[1])
	}
}

// Every kind is listed, newest report first, each at its moment in the clip
// as it airs (shifted by a trimmed clip's offset) and in the uncut piece, or
// with no moment at all for a report on the whole clip; ?kind= narrows to one
// kind and refuses one that isn't; ?who= narrows to one reporter.
func TestFootageReports(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus) VALUES (5, '20260502080000_000124_s0180', 's2'), (6, '2018_0514_224801_013', 's1')`,
		`INSERT INTO video_coords (video_id, ts_sec, source_ts_sec, lat, lng, source) VALUES (5, 0, 12, 40, -110, 'ocr')`,
		`INSERT INTO video_moments (video_id, kind, source_ts_sec, note, username, platform, created_at) VALUES
		 (5, 'trim', 42, 'fog', 'ada', 'twitch', '2026-10-30 10:00:00+00'),
		 (6, 'trim', 7, '', 'bo', 'youtube', '2026-10-31 10:00:00+00'),
		 (5, 'star', 20, '', 'cy', 'twitch', '2026-10-31 11:00:00+00'),
		 (6, 'boring', NULL, 'nothing happens', 'di', 'twitch', '2026-10-31 12:00:00+00')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	rec := footageGET(t, "/api/footage/reports")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got []report
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[0].Kind != "boring" || got[0].Sec != nil || got[0].SourceSec != nil || got[0].By != "di" ||
		got[1].Kind != "star" || got[2].VideoID != 6 || *got[2].Sec != 7 || got[2].By != "bo" {
		t.Fatalf("got %+v, want the boring clip first with no second, then the star, then the s1 trim at 7s", got)
	}
	if !strings.Contains(rec.Body.String(), `"sec":null,"source_sec":null`) {
		t.Errorf("whole-clip report body = %s, want null seconds", rec.Body.String())
	}
	if r := got[3]; r.Slug != "20260502080000_000124_s0180" || r.Kind != "trim" || *r.Sec != 30 || *r.SourceSec != 42 ||
		r.Note != "fog" || r.Platform != "twitch" {
		t.Errorf("trimmed clip's report = %+v, want sec 30 / source_sec 42", r)
	}
	rec = footageGET(t, "/api/footage/reports?kind=trim")
	got = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Kind != "trim" || got[1].Kind != "trim" {
		t.Errorf("kind=trim got %+v, want the two trims", got)
	}
	rec = footageGET(t, "/api/footage/reports?kind=trim&who=ada")
	got = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].By != "ada" || got[0].Kind != "trim" {
		t.Errorf("kind=trim&who=ada got %+v, want ada's one trim", got)
	}
	if rec := footageGET(t, "/api/footage/reports?kind=dull"); rec.Code != http.StatusBadRequest {
		t.Errorf("kind=dull status = %d, want 400", rec.Code)
	}
}

// Reverting takes one viewer's chat marks on one platform off every clip and
// counts them; the same name on another platform and the console's own marks
// stay. A body without both fields is refused.
func TestRevertReports(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus) VALUES (5, '2018_0514_224801_012', 's1'), (6, '2018_0514_224801_013', 's1')`,
		`INSERT INTO video_moments (video_id, kind, source_ts_sec, note, username, platform) VALUES
		 (5, 'trim', 1, '', 'ada', 'twitch'),
		 (6, 'star', 2, '', 'ada', 'twitch'),
		 (6, 'trim', 3, '', 'ada', 'youtube'),
		 (6, 'star', 4, '', '', '')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		revertReportsHandler(rec, httptest.NewRequest(http.MethodPost, "/api/footage/reports/revert", strings.NewReader(body)))
		return rec
	}
	rec := post(`{"username":" Ada ","platform":"twitch"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"removed":2`) {
		t.Fatalf("revert = %d %s, want 200 removed 2", rec.Code, rec.Body.String())
	}
	var left []struct {
		Username string
		Platform string
	}
	if err := db.Raw(`SELECT username, platform FROM video_moments ORDER BY source_ts_sec`).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0].Platform != "youtube" || left[1].Username != "" {
		t.Errorf("left %+v, want ada's youtube mark and the console's", left)
	}
	for _, body := range []string{`{"username":"ada"}`, `{"platform":"twitch"}`, `{"username":" ","platform":"twitch"}`, `nope`} {
		if rec := post(body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", body, rec.Code)
		}
	}
}
