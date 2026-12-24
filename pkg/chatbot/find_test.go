package chatbot

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/adanalife/tripbot/pkg/database"
	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/video"
)

// noopSearch satisfies Search for tests that don't exercise !find — it returns
// no hits.
type noopSearch struct{}

func (noopSearch) Find(_ context.Context, _ string) ([]SearchHit, error) { return nil, nil }
func (noopSearch) Similar(_ context.Context, _ string, _ float64) ([]SearchHit, error) {
	return nil, nil
}

// recordingSearch returns canned hits / error and records the queries and
// anchors it saw, so command tests can assert !find behavior without NATS or
// a model.
type recordingSearch struct {
	Hits    []SearchHit
	Err     error
	Queries []string
	Anchors []string
}

func (r *recordingSearch) Find(_ context.Context, query string) ([]SearchHit, error) {
	r.Queries = append(r.Queries, query)
	return r.Hits, r.Err
}

func (r *recordingSearch) Similar(_ context.Context, slug string, tsSec float64) ([]SearchHit, error) {
	r.Anchors = append(r.Anchors, fmt.Sprintf("%s@%v", slug, tsSec))
	return r.Hits, r.Err
}

func newFindTestApp(t *testing.T, search Search) (*App, *recordingPlayout, *recordingChat) {
	t.Helper()
	app := newTestApp(video.Video{})
	recPlayout := &recordingPlayout{}
	recChat := &recordingChat{}
	app.Playout = recPlayout
	app.Chat = recChat
	app.Search = search
	return app, recPlayout, recChat
}

func TestFindCmd_JumpsToClosestHit(t *testing.T) {
	enablePlayback(t)
	pinFindRandIntn(t, 0) // force the closest moment so the jump is assertable
	search := &recordingSearch{Hits: []SearchHit{
		{Slug: "2018_0514_224801_013", TsSec: 163.5, State: "Nevada", Distance: 0.21},
		{Slug: "2018_0601_000000_001", TsSec: 12, State: "Utah", Distance: 0.55},
	}}
	app, recPlayout, recChat := newFindTestApp(t, search)

	runAsAdmin(t, func() {
		app.findCmd(context.Background(), newAdminUser(), []string{"snowy", "mountains"})
		app.finds.Wait()
	})

	if len(search.Queries) != 1 || search.Queries[0] != "snowy mountains" {
		t.Fatalf("expected one search for %q, got %v", "snowy mountains", search.Queries)
	}
	// Lands findJumpLeadInSec ahead of the matched frame (163.5 - 12 = 151.5).
	want := `PlayFileAtTimestamp("2018_0514_224801_013.MP4", 151.5)`
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != want {
		t.Errorf("expected Playout call %q, got %v", want, recPlayout.Calls)
	}
	// The jump message must not name the state, so a viewer can still guess
	// it, nor repeat the query, which is viewer text.
	if got := recChat.Output(); !strings.Contains(got, "Jumping") || strings.Contains(got, "Nevada") || strings.Contains(got, "snowy") {
		t.Errorf("expected a jump message that omits the state and the query, got %q", got)
	}
}

func TestFindCmd_NoHits(t *testing.T) {
	enablePlayback(t)
	app, recPlayout, recChat := newFindTestApp(t, &recordingSearch{Hits: nil})

	runAsAdmin(t, func() {
		app.findCmd(context.Background(), newAdminUser(), []string{"unicorns"})
		app.finds.Wait()
	})

	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout jump on a miss, got %v", recPlayout.Calls)
	}
	if got := recChat.Output(); !strings.Contains(got, "Couldn't find") || strings.Contains(got, "unicorns") {
		t.Errorf("expected a not-found reply that omits the query, got %q", got)
	}
}

func TestFindCmd_DistanceTooFarIsAMiss(t *testing.T) {
	enablePlayback(t)
	// A hit exists but it's past the distance ceiling — treat as a miss rather
	// than yanking the stream to a bad match.
	search := &recordingSearch{Hits: []SearchHit{{Slug: "x", TsSec: 1, Distance: findMaxDistance + 0.01}}}
	app, recPlayout, recChat := newFindTestApp(t, search)

	runAsAdmin(t, func() {
		app.findCmd(context.Background(), newAdminUser(), []string{"something"})
		app.finds.Wait()
	})

	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout jump for a too-distant hit, got %v", recPlayout.Calls)
	}
	if got := recChat.Output(); !strings.Contains(got, "Couldn't find") {
		t.Errorf("expected a not-found reply, got %q", got)
	}
}

func TestFindCmd_SearchError(t *testing.T) {
	enablePlayback(t)
	app, recPlayout, recChat := newFindTestApp(t, &recordingSearch{Err: errors.New("responder down")})

	runAsAdmin(t, func() {
		app.findCmd(context.Background(), newAdminUser(), []string{"anything"})
		app.finds.Wait()
	})

	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout jump on search error, got %v", recPlayout.Calls)
	}
	if got := recChat.Output(); !strings.Contains(got, "isn't available") {
		t.Errorf("expected an unavailable reply, got %q", got)
	}
}

func TestFindCmd_NoArgsShowsUsage(t *testing.T) {
	enablePlayback(t)
	search := &recordingSearch{}
	app, recPlayout, recChat := newFindTestApp(t, search)

	runAsAdmin(t, func() {
		app.findCmd(context.Background(), newAdminUser(), nil)
	})

	if len(search.Queries) != 0 {
		t.Errorf("expected no search with empty args, got %v", search.Queries)
	}
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no Playout jump with empty args, got %v", recPlayout.Calls)
	}
	if got := recChat.Output(); !strings.Contains(strings.ToLower(got), "usage") {
		t.Errorf("expected a usage reply, got %q", got)
	}
}

// --- searchFrameEmbeddings (pgvector query) ---

func TestSearchFrameEmbeddings_ScansRows(t *testing.T) {
	mock := installMockDB(t)
	mock.ExpectQuery("frame_embeddings").
		WillReturnRows(mock.NewRows([]string{"slug", "ts_sec", "state", "distance"}).
			AddRow("2018_0514_224801_013", 163.5, "Nevada", 0.21).
			AddRow("2018_0601_000000_001", 12.0, "Utah", 0.55))

	hits, err := searchFrameEmbeddings(context.Background(), database.GormDB(),
		[]float32{0.1, 0.2, 0.3}, "model-x", s1Live, nil, nil, 5)
	if err != nil {
		t.Fatalf("searchFrameEmbeddings: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].Slug != "2018_0514_224801_013" || hits[0].TsSec != 163.5 || hits[0].State != "Nevada" {
		t.Errorf("unexpected first hit: %+v", hits[0])
	}
	if hits[0].Distance != 0.21 {
		t.Errorf("distance = %v, want 0.21", hits[0].Distance)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestSearchFrameEmbeddings_WithStateAndMonthFilters(t *testing.T) {
	mock := installMockDB(t)
	// The filtered query still hits frame_embeddings; we just confirm it builds
	// and scans cleanly with the optional clauses appended.
	mock.ExpectQuery("frame_embeddings").
		WillReturnRows(mock.NewRows([]string{"slug", "ts_sec", "state", "distance"}).
			AddRow("2018_0514_224801_013", 5.0, "Nevada", 0.3))

	hits, err := searchFrameEmbeddings(context.Background(), database.GormDB(),
		[]float32{0.1, 0.2}, "model-x", s1Live, []string{"Nevada"}, []int{5}, 5)
	if err != nil {
		t.Fatalf("searchFrameEmbeddings: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

// s1Live is the live set every deployed env airs today: season 1 alone.
var s1Live = []string{video.CorpusS1}

// The search stays inside the live corpora and nothing else gates a clip:
// a frame from a reviewed clip in a parked corpus is out, an unreviewed clip's
// frame in a live one is in.
func TestSearchFrameEmbeddings_FiltersToLiveCorpora(t *testing.T) {
	mock := installMockDB(t)
	mock.ExpectQuery(`AND v\.corpus IN \(\$3,\$4\)\s+ORDER BY`).
		WithArgs(sqlmock.AnyArg(), "model-x", video.CorpusS1, video.CorpusS2, sqlmock.AnyArg(), 5).
		WillReturnRows(mock.NewRows([]string{"slug", "ts_sec", "state", "distance"}))

	if _, err := searchFrameEmbeddings(context.Background(), database.GormDB(),
		[]float32{0.1}, "model-x", []string{video.CorpusS1, video.CorpusS2}, nil, nil, 5); err != nil {
		t.Fatalf("searchFrameEmbeddings: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestSearchFrameEmbeddings_EmptyVector(t *testing.T) {
	if _, err := searchFrameEmbeddings(context.Background(), nil, nil, "model-x", s1Live, nil, nil, 5); err == nil {
		t.Error("expected an error for an empty query vector")
	}
}

// pinFindRandIntn forces pickFindHit's random choice to a fixed index for the
// duration of a test, then restores the real source.
func pinFindRandIntn(t *testing.T, idx int) {
	t.Helper()
	orig := findRandIntn
	findRandIntn = func(int) int { return idx }
	t.Cleanup(func() { findRandIntn = orig })
}

func TestPickFindHit_CollapsesAdjacentFramesIntoOneMoment(t *testing.T) {
	// Three near-identical adjacent frames of one clip plus one distinct moment:
	// dedup should leave exactly two moments to randomize over.
	hits := []SearchHit{
		{Slug: "clipA", TsSec: 100.0, Distance: 0.20},
		{Slug: "clipA", TsSec: 101.5, Distance: 0.21},
		{Slug: "clipA", TsSec: 103.0, Distance: 0.22},
		{Slug: "clipB", TsSec: 5.0, Distance: 0.30},
	}
	pinFindRandIntn(t, 1) // second distinct moment
	if got := pickFindHit(hits); got.Slug != "clipB" {
		t.Errorf("index 1 should be the second distinct moment clipB, got %+v", got)
	}
	pinFindRandIntn(t, 0) // first distinct moment = closest frame of clipA
	if got := pickFindHit(hits); got.Slug != "clipA" || got.TsSec != 100.0 {
		t.Errorf("index 0 should be clipA@100 (closest), got %+v", got)
	}
}

func TestPickFindHit_SkipsHitsOverCeiling(t *testing.T) {
	// The nearer hit is over the ceiling; only clipB qualifies. Pinning index 0
	// must return clipB — if the over-ceiling hit were included it'd sort first.
	hits := []SearchHit{
		{Slug: "clipA", TsSec: 1, Distance: findMaxDistance + 0.01},
		{Slug: "clipB", TsSec: 1, Distance: 0.20},
	}
	pinFindRandIntn(t, 0)
	if got := pickFindHit(hits); got.Slug != "clipB" {
		t.Errorf("expected the over-ceiling clipA to be skipped, got %+v", got)
	}
}

func TestVectorLiteral(t *testing.T) {
	got := vectorLiteral([]float32{0.1, 0.2, 0.5})
	if got != "[0.1,0.2,0.5]" {
		t.Errorf("vectorLiteral = %q, want [0.1,0.2,0.5]", got)
	}
	if got := vectorLiteral(nil); got != "[]" {
		t.Errorf("vectorLiteral(nil) = %q, want []", got)
	}
}

// Find is the operator path: same search and jump as !find, silent in chat,
// with a verdict that names the state.
func TestFind_OperatorVerdicts(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		search     *recordingSearch
		wantOK     bool
		wantDetail string
		wantJump   bool
	}{
		{"jumps", "a sailboat", &recordingSearch{Hits: []SearchHit{{Slug: "2018_0514_224801_013", TsSec: 60, State: "Oregon", Distance: 0.2}}},
			true, "Found a sailboat in Oregon. Jumping there.", true},
		{"miss", "unicorns", &recordingSearch{Hits: []SearchHit{{Slug: "x", Distance: 0.99}}},
			false, "Couldn't find anything like unicorns.", false},
		{"search down", "rain", &recordingSearch{Err: errors.New("responder down")},
			false, "Search isn't available right now.", false},
		{"empty", "  ", &recordingSearch{}, false, "Find what?", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enablePlayback(t)
			pinFindRandIntn(t, 0)
			app, recPlayout, recChat := newFindTestApp(t, c.search)

			var ok bool
			var detail string
			runAsAdmin(t, func() { ok, detail = app.Find(context.Background(), c.query) })

			if ok != c.wantOK || detail != c.wantDetail {
				t.Errorf("Find(%q) = %v, %q; want %v, %q", c.query, ok, detail, c.wantOK, c.wantDetail)
			}
			if jumped := len(recPlayout.Calls) > 0; jumped != c.wantJump {
				t.Errorf("jumped = %v, want %v (calls %v)", jumped, c.wantJump, recPlayout.Calls)
			}
			if got := recChat.Output(); got != "" {
				t.Errorf("Find should say nothing in chat, got %q", got)
			}
		})
	}
}

func TestFind_OperatorStateNameJumpsToTheState(t *testing.T) {
	cases := []struct {
		name       string
		video      *recordingVideo
		wantOK     bool
		wantDetail string
		wantCalls  []string
	}{
		{"jumps", &recordingVideo{RandomVid: video.Video{Slug: "2019_0615_183000_001", State: "Utah"}},
			true, "Jumping to Utah.", []string{`PlayFileInPlaylist("2019_0615_183000_001.MP4")`}},
		{"no footage", &recordingVideo{RandomErr: terrors.ErrNoFootageForState},
			false, "No footage for Utah yet.", nil},
		{"lookup down", &recordingVideo{RandomErr: errors.New("db down")},
			false, "Couldn't look up footage for Utah.", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enablePlayback(t)
			search := &recordingSearch{}
			app, recPlayout, recChat := newFindTestApp(t, search)
			app.Video = c.video

			var ok bool
			var detail string
			runAsAdmin(t, func() { ok, detail = app.Find(context.Background(), " Utah ") })

			if ok != c.wantOK || detail != c.wantDetail {
				t.Errorf("Find = %v, %q; want %v, %q", ok, detail, c.wantOK, c.wantDetail)
			}
			if !slices.Equal(recPlayout.Calls, c.wantCalls) {
				t.Errorf("playout calls = %v, want %v", recPlayout.Calls, c.wantCalls)
			}
			if len(search.Queries) != 0 {
				t.Errorf("a state name should not reach the scene search, got %v", search.Queries)
			}
			if got := recChat.Output(); got != "" {
				t.Errorf("Find should say nothing in chat, got %q", got)
			}
		})
	}
}

// A miss doesn't warp, so it would leave the warp timer open; the find
// budget is what stops a crowd's misses from each costing an embed.
func TestFindCmd_MissSpendsTheChannelBudget(t *testing.T) {
	enablePlayback(t)
	prevWarp := lastTimewarpTime()
	setLastTimewarpTime(time.Time{})
	t.Cleanup(func() { setLastTimewarpTime(prevWarp) })
	search := &recordingSearch{Hits: nil}
	app, _, recChat := newFindTestApp(t, search)
	ctx := context.Background()

	app.findCmd(ctx, newTestUser("viewer1"), []string{"unicorns"})
	app.finds.Wait()
	app.findCmd(ctx, newTestUser("viewer2"), []string{"dragons"})
	app.finds.Wait()

	if len(search.Queries) != 1 {
		t.Errorf("searches = %v, want only the first inside the find cooldown", search.Queries)
	}
	if got := recChat.Output(); !strings.Contains(got, "One search at a time") {
		t.Errorf("second find: got %q, want the one-at-a-time reply", got)
	}
	if !app.findAllowed(time.Now().Add(findCooldown)) {
		t.Error("find still refused once the cooldown has passed")
	}
}

func TestFindCmd_EmergencySwitchOff(t *testing.T) {
	enablePlayback(t)
	prevWarp := lastTimewarpTime()
	setLastTimewarpTime(time.Time{})
	t.Cleanup(func() { setLastTimewarpTime(prevWarp) })
	search := &recordingSearch{}
	app, _, recChat := newFindTestApp(t, search)
	app.Flags = &recordingFlags{Set: map[string]bool{findOffFlagKey: true}}

	app.findCmd(context.Background(), newTestUser("viewer1"), []string{"tunnel"})

	if len(search.Queries) != 0 {
		t.Errorf("searches = %v, want none with find switched off", search.Queries)
	}
	if got := recChat.Output(); !strings.Contains(got, "switched off") {
		t.Errorf("got %q, want the switched-off reply", got)
	}
}

// blockingSearch holds every search until release is closed.
type blockingSearch struct{ release chan struct{} }

func (b blockingSearch) Find(_ context.Context, _ string) ([]SearchHit, error) {
	<-b.release
	return nil, nil
}

func (b blockingSearch) Similar(_ context.Context, _ string, _ float64) ([]SearchHit, error) {
	<-b.release
	return nil, nil
}

// The chat loop handles one message at a time, so the command has to hand
// the search off and return: a held search must not hold the loop.
func TestFindCmd_ReturnsWhileTheSearchRuns(t *testing.T) {
	enablePlayback(t)
	search := blockingSearch{release: make(chan struct{})}
	app, _, recChat := newFindTestApp(t, search)

	returned := make(chan struct{})
	go func() {
		runAsAdmin(t, func() {
			app.findCmd(context.Background(), newAdminUser(), []string{"a", "tunnel"})
		})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("findCmd waited on the search")
	}

	close(search.release)
	app.finds.Wait()
	if got := recChat.Output(); !strings.Contains(got, "Couldn't find") {
		t.Errorf("expected the search's verdict once it finished, got %q", got)
	}
}

func newSimilarTestApp(t *testing.T, search Search, onScreen video.Video, elapsed time.Duration) (*App, *recordingPlayout, *recordingChat) {
	t.Helper()
	app, recPlayout, recChat := newFindTestApp(t, search)
	app.Video = &recordingVideo{Vid: onScreen, Elapsed: elapsed}
	return app, recPlayout, recChat
}

func TestSimilarCmd_JumpsToALookAlikeFromAnotherDay(t *testing.T) {
	enablePlayback(t)
	pinFindRandIntn(t, 0)
	search := &recordingSearch{Hits: []SearchHit{
		{Slug: "2018_0601_000000_001", TsSec: 40, State: "Utah", Distance: 0.05},
		{Slug: "2018_0702_000000_009", TsSec: 8, State: "Idaho", Distance: 0.09},
	}}
	app, recPlayout, recChat := newSimilarTestApp(t, search,
		video.Video{Slug: "2018_0514_224801_013"}, 90*time.Second)

	runAsAdmin(t, func() {
		app.similarCmd(context.Background(), newAdminUser(), nil)
	})

	// The anchor is the frame on screen.
	if want := []string{"2018_0514_224801_013@90"}; !reflect.DeepEqual(search.Anchors, want) {
		t.Fatalf("anchors = %v, want %v", search.Anchors, want)
	}
	// Lands findJumpLeadInSec ahead of the look-alike frame (40 - 12 = 28).
	want := `PlayFileAtTimestamp("2018_0601_000000_001.MP4", 28.0)`
	if len(recPlayout.Calls) != 1 || recPlayout.Calls[0] != want {
		t.Errorf("expected Playout call %q, got %v", want, recPlayout.Calls)
	}
	if got := recChat.Output(); !strings.Contains(got, "Jumping") || strings.Contains(got, "Utah") {
		t.Errorf("expected a jump message that omits the state, got %q", got)
	}
}

func TestSimilarCmd_NothingAlikeIsNotAJump(t *testing.T) {
	enablePlayback(t)
	for name, hits := range map[string][]SearchHit{
		"no hits":      nil,
		"too far away": {{Slug: "2018_0601_000000_001", TsSec: 40, Distance: similarMaxDistance + 0.01}},
	} {
		search := &recordingSearch{Hits: hits}
		app, recPlayout, recChat := newSimilarTestApp(t, search, video.Video{Slug: "2018_0514_224801_013"}, time.Minute)
		runAsAdmin(t, func() {
			app.similarCmd(context.Background(), newAdminUser(), nil)
		})
		if len(recPlayout.Calls) != 0 {
			t.Errorf("%s: expected no jump, got %v", name, recPlayout.Calls)
		}
		if got := recChat.Output(); !strings.Contains(got, "first time here") {
			t.Errorf("%s: expected the no-match reply, got %q", name, got)
		}
	}
}

func TestSimilarCmd_SearchError(t *testing.T) {
	enablePlayback(t)
	search := &recordingSearch{Err: errors.New("db down")}
	app, recPlayout, recChat := newSimilarTestApp(t, search, video.Video{Slug: "2018_0514_224801_013"}, time.Minute)
	runAsAdmin(t, func() {
		app.similarCmd(context.Background(), newAdminUser(), nil)
	})
	if len(recPlayout.Calls) != 0 {
		t.Errorf("expected no jump, got %v", recPlayout.Calls)
	}
	if got := recChat.Output(); !strings.Contains(got, "isn't available") {
		t.Errorf("expected the unavailable reply, got %q", got)
	}
}

func TestSimilarCmd_NothingOnScreen(t *testing.T) {
	enablePlayback(t)
	search := &recordingSearch{}
	app, _, recChat := newSimilarTestApp(t, search, video.Video{}, 0)
	runAsAdmin(t, func() {
		app.similarCmd(context.Background(), newAdminUser(), nil)
	})
	if len(search.Anchors) != 0 {
		t.Errorf("expected no search with nothing on screen, got %v", search.Anchors)
	}
	if got := recChat.Output(); !strings.Contains(got, "Nothing's on screen") {
		t.Errorf("expected the nothing-on-screen reply, got %q", got)
	}
}

func TestSimilarFrameEmbeddings_AnchorsOnTheFrameOnScreen(t *testing.T) {
	mock := installMockDB(t)
	day := "2018-05-14"
	mock.ExpectQuery("ORDER BY abs").
		WithArgs("2018_0514_224801_013", 90.0).
		WillReturnRows(mock.NewRows([]string{"embedding", "model", "day"}).
			AddRow("[0.1,0.2,0.3]", "model-x", day))
	mock.ExpectQuery("date_filmed::date <>").
		WithArgs("[0.1,0.2,0.3]", "model-x", video.CorpusS1, "2018_0514_224801_013", day, "[0.1,0.2,0.3]", 5).
		WillReturnRows(mock.NewRows([]string{"slug", "ts_sec", "state", "distance"}).
			AddRow("2018_0601_000000_001", 40.0, "Utah", 0.05))

	hits, err := similarFrameEmbeddings(context.Background(), database.GormDB(),
		"2018_0514_224801_013", 90, []string{video.CorpusS1}, 5)
	if err != nil {
		t.Fatalf("similarFrameEmbeddings: %v", err)
	}
	if len(hits) != 1 || hits[0].Slug != "2018_0601_000000_001" || hits[0].Distance != 0.05 {
		t.Errorf("unexpected hits: %+v", hits)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestSimilarFrameEmbeddings_NoEmbeddedFrameIsNoHits(t *testing.T) {
	mock := installMockDB(t)
	mock.ExpectQuery("ORDER BY abs").
		WillReturnRows(mock.NewRows([]string{"embedding", "model", "day"}))

	hits, err := similarFrameEmbeddings(context.Background(), database.GormDB(), "unembedded", 1, []string{video.CorpusS1}, 5)
	if err != nil {
		t.Fatalf("similarFrameEmbeddings: %v", err)
	}
	if len(hits) != 0 {
		t.Errorf("expected no hits for an unembedded clip, got %+v", hits)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}
