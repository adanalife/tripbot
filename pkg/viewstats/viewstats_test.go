package viewstats

import (
	"context"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database/testdb"
	"gorm.io/gorm"
)

// testConf is the config the writers under test read: a fixed platform and
// ReadOnly false so writes aren't skipped. The read-only tests pass their own.
var testConf = &c.TripbotConfig{Environment: "testing", Platform: "twitch"}

// setup installs a transaction-scoped DB and clears the open-play tracking so
// each test starts from a known state. The transaction rolls back in cleanup,
// so rows never leak.
func setup(t *testing.T) *gorm.DB {
	t.Helper()
	db := testdb.New(t)

	resetOpenPlays()
	t.Cleanup(resetOpenPlays)
	resetNotedCauses()
	t.Cleanup(resetNotedCauses)
	resetPeaks()
	t.Cleanup(resetPeaks)
	return db
}

func resetNotedCauses() {
	causeMu.Lock()
	notedCauses = map[string]notedCause{}
	causeMu.Unlock()
}

func resetOpenPlays() {
	openPlayMu.Lock()
	openPlayIDs = map[string]int{}
	openPlayMu.Unlock()
}

func resetPeaks() {
	peakMu.Lock()
	peaks = map[string]int{}
	peakMu.Unlock()
}

// recordEvents reads the viewer_record rows the events table holds. Queried by
// raw SQL rather than through pkg/events' model so this package's tests don't
// take a dependency on that package's schema type.
func recordEvents(t *testing.T, db *gorm.DB) []struct {
	Platform string
	Meta     string
} {
	t.Helper()
	var rows []struct {
		Platform string
		Meta     string
	}
	err := db.Raw(`SELECT platform, meta::text AS meta FROM events
		WHERE event = 'viewer_record' ORDER BY id`).Scan(&rows).Error
	if err != nil {
		t.Fatalf("read viewer_record events: %v", err)
	}
	return rows
}

// sample takes one tick with a reported audience of n.
func sample(t *testing.T, n int) {
	t.Helper()
	RecordSample(context.Background(), testConf, 0, Audience{Count: n, Live: true, Reported: true}, 0, nil)
}

func allPlays(t *testing.T, db *gorm.DB) []VideoPlay {
	t.Helper()
	var plays []VideoPlay
	if err := db.Order("id").Find(&plays).Error; err != nil {
		t.Fatalf("read video_plays: %v", err)
	}
	return plays
}

func allSamples(t *testing.T, db *gorm.DB) []ViewerSample {
	t.Helper()
	var samples []ViewerSample
	if err := db.Order("id").Find(&samples).Error; err != nil {
		t.Fatalf("read viewer_samples: %v", err)
	}
	return samples
}

func TestRecordPlay_PersistsDenormalizedColumns(t *testing.T) {
	db := setup(t)

	RecordPlay(context.Background(), testConf, 42, "Utah", true, 38.5, -109.5, CauseNatural)

	plays := allPlays(t, db)
	if len(plays) != 1 {
		t.Fatalf("expected 1 video_plays row, got %d", len(plays))
	}
	got := plays[0]
	if got.Platform != "twitch" {
		t.Errorf("platform: want twitch, got %q", got.Platform)
	}
	if got.VideoID == nil || *got.VideoID != 42 {
		t.Errorf("video_id: want 42, got %v", got.VideoID)
	}
	if got.State != "Utah" || !got.Flagged {
		t.Errorf("state/flagged: want Utah/true, got %q/%v", got.State, got.Flagged)
	}
	if got.Lat != 38.5 || got.Lng != -109.5 {
		t.Errorf("lat/lng: want 38.5/-109.5, got %v/%v", got.Lat, got.Lng)
	}
	// autoCreateTime must stamp started_at rather than writing the zero value
	// over its DEFAULT CURRENT_TIMESTAMP (the pkg/events regression).
	if time.Since(got.StartedAt) > time.Minute {
		t.Errorf("started_at not stamped at insert: %v", got.StartedAt)
	}
}

// The row carries the cause the Player read off the switch.
func TestRecordPlay_PersistsStructuralCause(t *testing.T) {
	db := setup(t)

	RecordPlay(context.Background(), testConf, 42, "Utah", false, 38.5, -109.5, CauseResume)

	if got := allPlays(t, db)[0].Cause; got != CauseResume {
		t.Errorf("cause: want %q, got %q", CauseResume, got)
	}
}

// A command the chatbot noted since the last play names the switch, whatever
// the Player made of it structurally — and it is claimed once: the play
// after it falls back to the Player's reading.
func TestRecordPlay_ClaimsNotedCauseOnce(t *testing.T) {
	db := setup(t)
	ctx := context.Background()

	NoteCause("twitch", CauseTimewarp)
	RecordPlay(ctx, testConf, 42, "Utah", false, 38.5, -109.5, CauseExternal)
	RecordPlay(ctx, testConf, 43, "Colorado", false, 39.1, -108.5, CauseNatural)

	plays := allPlays(t, db)
	if len(plays) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(plays))
	}
	if plays[0].Cause != CauseTimewarp || plays[1].Cause != CauseNatural {
		t.Errorf("causes: want [timewarp natural], got [%s %s]", plays[0].Cause, plays[1].Cause)
	}
}

// A note playout never acted on must not label a switch a minute and a half
// later: past causeWindow the Player's reading stands and the note is gone.
func TestRecordPlay_ExpiredNoteIsDropped(t *testing.T) {
	db := setup(t)

	causeMu.Lock()
	notedCauses["twitch"] = notedCause{cause: CauseFind, at: time.Now().Add(-causeWindow - time.Second)}
	causeMu.Unlock()
	RecordPlay(context.Background(), testConf, 42, "Utah", false, 38.5, -109.5, CauseNatural)

	if got := allPlays(t, db)[0].Cause; got != CauseNatural {
		t.Errorf("cause: want %q, got %q", CauseNatural, got)
	}
	causeMu.Lock()
	_, still := notedCauses["twitch"]
	causeMu.Unlock()
	if still {
		t.Error("expired note was left behind")
	}
}

// Notes are per platform: a Twitch !skip never names the YouTube instance's
// next switch.
func TestRecordPlay_NoteIsPerPlatform(t *testing.T) {
	db := setup(t)
	youtubeConf := &c.TripbotConfig{Environment: "testing", Platform: "youtube"}

	NoteCause("twitch", CauseSkip)
	RecordPlay(context.Background(), youtubeConf, 43, "Colorado", false, 39.1, -108.5, CauseNatural)

	if got := allPlays(t, db)[0].Cause; got != CauseNatural {
		t.Errorf("cause: want %q, got %q", CauseNatural, got)
	}
}

// A clip with no DB row (LoadOrCreate failed) still records the switch, with a
// NULL video_id.
func TestRecordPlay_ZeroVideoIDWritesNull(t *testing.T) {
	db := setup(t)

	RecordPlay(context.Background(), testConf, 0, "", false, 0, 0, CauseNatural)

	plays := allPlays(t, db)
	if len(plays) != 1 {
		t.Fatalf("expected 1 video_plays row, got %d", len(plays))
	}
	if plays[0].VideoID != nil {
		t.Errorf("video_id: want NULL, got %v", *plays[0].VideoID)
	}
}

// A new play closes the previous one: the old clip stopped airing the moment
// the new one started, so its row gets an ended_at while the new row stays
// open. The first play of a process closes nothing.
func TestRecordPlay_ClosesPreviousPlay(t *testing.T) {
	db := setup(t)
	ctx := context.Background()

	RecordPlay(ctx, testConf, 42, "Utah", false, 38.5, -109.5, CauseNatural)
	RecordPlay(ctx, testConf, 43, "Colorado", false, 39.1, -108.5, CauseNatural)

	plays := allPlays(t, db)
	if len(plays) != 2 {
		t.Fatalf("expected 2 video_plays rows, got %d", len(plays))
	}
	first, second := plays[0], plays[1]
	if first.EndedAt == nil {
		t.Fatal("first play not closed by the second")
	}
	if first.EndedAt.Before(first.StartedAt) {
		t.Errorf("ended_at %v precedes started_at %v", first.EndedAt, first.StartedAt)
	}
	if second.EndedAt != nil {
		t.Errorf("second (current) play should stay open, got ended_at %v", *second.EndedAt)
	}
}

// A row left open by a previous process stays open: its clip's end was never
// observed, so the first play after a restart must not back-date an ended_at
// onto it.
func TestRecordPlay_LeavesPriorProcessRowOpen(t *testing.T) {
	db := setup(t)
	ctx := context.Background()

	// A row from a previous process: present in the table, absent from this
	// process's open-play tracking.
	orphanID := 42
	orphan := VideoPlay{Platform: "twitch", VideoID: &orphanID, State: "Utah"}
	if err := db.Create(&orphan).Error; err != nil {
		t.Fatalf("seed orphan play: %v", err)
	}
	resetOpenPlays()

	RecordPlay(ctx, testConf, 43, "Colorado", false, 39.1, -108.5, CauseNatural)

	plays := allPlays(t, db)
	if len(plays) != 2 {
		t.Fatalf("expected 2 video_plays rows, got %d", len(plays))
	}
	if plays[0].EndedAt != nil {
		t.Errorf("prior process's row must stay open, got ended_at %v", *plays[0].EndedAt)
	}
}

// Closing is per-platform: platform A's clip switch says nothing about what B
// is airing, so B's open row must survive A's new play.
func TestRecordPlay_ClosesOnlyOwnPlatform(t *testing.T) {
	db := setup(t)
	ctx := context.Background()
	youtubeConf := &c.TripbotConfig{Environment: "testing", Platform: "youtube"}

	RecordPlay(ctx, testConf, 42, "Utah", false, 38.5, -109.5, CauseNatural)
	RecordPlay(ctx, youtubeConf, 43, "Colorado", false, 39.1, -108.5, CauseNatural)

	plays := allPlays(t, db)
	if len(plays) != 2 {
		t.Fatalf("expected 2 video_plays rows, got %d", len(plays))
	}
	for i, p := range plays {
		if p.EndedAt != nil {
			t.Errorf("play %d (%s) should stay open, got ended_at %v", i, p.Platform, *p.EndedAt)
		}
	}
}

// A sample is tagged with the clip the caller says is on screen. It comes from
// the player, not from a remembered prior RecordPlay — so the very first sample
// after a restart, with no clip switch yet observed, still names its footage.
func TestRecordSample_TagsTheGivenVideo(t *testing.T) {
	db := setup(t)
	ctx := context.Background()

	RecordSample(ctx, testConf, 5, Audience{}, 42, nil)
	// 0 means nothing playing, or a clip with no DB row: a NULL, not clip 0.
	RecordSample(ctx, testConf, 7, Audience{}, 0, nil)

	samples := allSamples(t, db)
	if len(samples) != 2 {
		t.Fatalf("expected 2 viewer_samples rows, got %d", len(samples))
	}
	if samples[0].VideoID == nil || *samples[0].VideoID != 42 {
		t.Errorf("first sample video_id = %v, want 42", samples[0].VideoID)
	}
	if samples[1].VideoID != nil {
		t.Errorf("second sample video_id = %d, want NULL", *samples[1].VideoID)
	}
	for i, got := range samples {
		if got.Platform != "twitch" {
			t.Errorf("sample %d platform: want twitch, got %q", i, got.Platform)
		}
		if time.Since(got.SampledAt) > time.Minute {
			t.Errorf("sample %d sampled_at not stamped at insert: %v", i, got.SampledAt)
		}
	}
}

func intPtr(i int) *int { return &i }

// A sample's chat_messages column keeps "no counter wired" (NULL) apart from
// "wired and silent" (0) — the difference between a tick that couldn't count
// and a tick that counted nothing.
func TestRecordSample_ChatMessages(t *testing.T) {
	db := setup(t)
	ctx := context.Background()

	RecordSample(ctx, testConf, 3, Audience{}, 0, nil)
	RecordSample(ctx, testConf, 3, Audience{}, 0, intPtr(17))
	RecordSample(ctx, testConf, 3, Audience{}, 0, intPtr(0))

	samples := allSamples(t, db)
	if len(samples) != 3 {
		t.Fatalf("expected 3 viewer_samples rows, got %d", len(samples))
	}
	if samples[0].ChatMessages != nil {
		t.Errorf("unwired sample chat_messages: want NULL, got %d", *samples[0].ChatMessages)
	}
	if samples[1].ChatMessages == nil || *samples[1].ChatMessages != 17 {
		t.Errorf("wired sample chat_messages: want 17, got %v", samples[1].ChatMessages)
	}
	if samples[2].ChatMessages == nil || *samples[2].ChatMessages != 0 {
		t.Errorf("silent sample chat_messages: want 0, got %v", samples[2].ChatMessages)
	}
}

// MessageCounter accumulates between drains and starts over after each one,
// so every message lands in exactly one sampling window.
func TestMessageCounter_DrainResets(t *testing.T) {
	var m MessageCounter

	if got := m.Drain(); got != 0 {
		t.Errorf("fresh counter drained %d, want 0", got)
	}
	m.Add()
	m.Add()
	m.Add()
	if got := m.Drain(); got != 3 {
		t.Errorf("drained %d, want 3", got)
	}
	if got := m.Drain(); got != 0 {
		t.Errorf("second drain got %d, want 0", got)
	}
	m.Add()
	if got := m.Drain(); got != 1 {
		t.Errorf("post-reset drain got %d, want 1", got)
	}
}

// A read-only instance writes neither table. It still shares the DB with the
// writing instance, so a stray insert here would be indistinguishable from
// real playback in the footage-performance data.
func TestReadOnly_SkipsWrites(t *testing.T) {
	db := setup(t)
	readOnlyConf := &c.TripbotConfig{Environment: "testing", Platform: "twitch", ReadOnly: true}
	ctx := context.Background()

	RecordPlay(ctx, readOnlyConf, 42, "Utah", false, 38.5, -109.5, CauseNatural)
	RecordSample(ctx, readOnlyConf, 5, Audience{}, 42, nil)

	if plays := allPlays(t, db); len(plays) != 0 {
		t.Errorf("expected no video_plays rows in read-only mode, got %d", len(plays))
	}
	if samples := allSamples(t, db); len(samples) != 0 {
		t.Errorf("expected no viewer_samples rows in read-only mode, got %d", len(samples))
	}
}

// A reported audience lands in its own columns, beside the chatter count
// rather than on top of it — the two answer different questions, and the
// chatter series collected before viewers existed has to stay readable.
func TestRecordSample_RecordsAudience(t *testing.T) {
	db := setup(t)

	RecordSample(context.Background(), testConf, 5, Audience{Count: 137, Live: true, Reported: true}, 0, nil)

	samples := allSamples(t, db)
	if len(samples) != 1 {
		t.Fatalf("expected 1 viewer_samples row, got %d", len(samples))
	}
	got := samples[0]
	if got.Count == nil || *got.Count != 5 {
		t.Errorf("count = %v, want the chatter total 5", got.Count)
	}
	if got.Viewers == nil || *got.Viewers != 137 {
		t.Errorf("viewers = %v, want 137", got.Viewers)
	}
	if got.Live == nil || !*got.Live {
		t.Errorf("live = %v, want true", got.Live)
	}
}

// An unreported audience writes NULL, not 0. A platform that publishes no
// viewer count and one broadcasting to an empty room are different facts, and
// a rollup averaging them together reads the former as the latter.
func TestRecordSample_UnreportedAudienceWritesNull(t *testing.T) {
	db := setup(t)

	RecordSample(context.Background(), testConf, 5, Audience{}, 0, nil)

	samples := allSamples(t, db)
	if len(samples) != 1 {
		t.Fatalf("expected 1 viewer_samples row, got %d", len(samples))
	}
	if samples[0].Viewers != nil || samples[0].Live != nil {
		t.Errorf("viewers = %v live = %v, want both NULL", samples[0].Viewers, samples[0].Live)
	}
}

func TestRecordSample_FirstReadingSetsTheBarWithoutAnnouncingIt(t *testing.T) {
	db := setup(t)

	// An empty series has no high to beat, so the first number reported is not
	// a record — announcing it would make every fresh database claim one.
	sample(t, 11)

	if got := recordEvents(t, db); len(got) != 0 {
		t.Fatalf("expected no viewer_record event on the first reading, got %d", len(got))
	}
}

func TestRecordSample_RecordsANewHigh(t *testing.T) {
	db := setup(t)

	sample(t, 11) // sets the bar
	sample(t, 9)  // under it
	sample(t, 14) // clears it

	events := recordEvents(t, db)
	if len(events) != 1 {
		t.Fatalf("expected 1 viewer_record event, got %d", len(events))
	}
	if events[0].Platform != "twitch" {
		t.Errorf("platform = %q, want twitch", events[0].Platform)
	}
	// Previous names the high it beat — 11, not the 9 immediately before it.
	if want := `{"viewers": 14, "previous": 11}`; events[0].Meta != want {
		t.Errorf("meta = %s, want %s", events[0].Meta, want)
	}
}

func TestRecordSample_TyingTheHighIsNotARecord(t *testing.T) {
	db := setup(t)

	sample(t, 11)
	sample(t, 11)

	if got := recordEvents(t, db); len(got) != 0 {
		t.Fatalf("equalling the high is not beating it, got %d events", len(got))
	}
}

func TestRecordSample_UnreportedAndZeroCountsCannotSetARecord(t *testing.T) {
	db := setup(t)

	sample(t, 11)
	// NULL viewers means nobody counted, and nobody watching is not a
	// milestone — neither may move the bar or announce one.
	RecordSample(context.Background(), testConf, 5, Audience{}, 0, nil)
	RecordSample(context.Background(), testConf, 5, Audience{Count: 0, Live: true, Reported: true}, 0, nil)
	sample(t, 12)

	events := recordEvents(t, db)
	if len(events) != 1 {
		t.Fatalf("expected 1 viewer_record event, got %d", len(events))
	}
	if want := `{"viewers": 12, "previous": 11}`; events[0].Meta != want {
		t.Errorf("meta = %s, want %s", events[0].Meta, want)
	}
}

func TestRecordSample_SeedsThePeakFromTheSeries(t *testing.T) {
	db := setup(t)

	// History this process did not write — a restart, or another replica.
	sample(t, 40)
	resetPeaks()

	sample(t, 30) // under the stored high: no record
	if got := recordEvents(t, db); len(got) != 0 {
		t.Fatalf("a reading under the stored high is not a record, got %d", len(got))
	}

	sample(t, 41)
	events := recordEvents(t, db)
	if len(events) != 1 {
		t.Fatalf("expected 1 viewer_record event, got %d", len(events))
	}
	// The bar came from the table, so previous is 40 even though this process
	// never saw that reading.
	if want := `{"viewers": 41, "previous": 40}`; events[0].Meta != want {
		t.Errorf("meta = %s, want %s", events[0].Meta, want)
	}
}

func TestRecordSample_FailedPeakReadLeavesTheBarUnset(t *testing.T) {
	db := setup(t)

	sample(t, 40)
	resetPeaks()

	// A DB blip on the tick that would seed the bar: a canceled context is
	// the cheapest real query failure. The reading can't be judged, so it
	// must not become the bar either.
	failing, cancel := context.WithCancel(context.Background())
	cancel()
	RecordSample(failing, testConf, 5, Audience{Count: 5, Live: true, Reported: true}, 0, nil)

	sample(t, 6) // still under the stored 40
	if got := recordEvents(t, db); len(got) != 0 {
		t.Fatalf("a reading under the stored high is not a record, got %v", got)
	}
}

func TestRecordSample_ReadOnlyRecordsNothing(t *testing.T) {
	db := setup(t)
	ro := &c.TripbotConfig{Environment: "testing", Platform: "twitch", ReadOnly: true}

	RecordSample(context.Background(), ro, 0, Audience{Count: 99, Live: true, Reported: true}, 0, nil)

	if got := recordEvents(t, db); len(got) != 0 {
		t.Fatalf("a read-only instance must write nothing, got %d events", len(got))
	}
	if got := allSamples(t, db); len(got) != 0 {
		t.Fatalf("a read-only instance must write no samples, got %d", len(got))
	}
}

// An instance that tracks no chatters records NULL for them, not 0: a zero
// would average into the chatter figures as an empty chat.
func TestRecordAudience_LeavesTheChatterTotalNull(t *testing.T) {
	db := setup(t)

	RecordAudience(context.Background(), testConf, Audience{Count: 12, Live: true, Reported: true}, 42, intPtr(3))

	samples := allSamples(t, db)
	if len(samples) != 1 {
		t.Fatalf("expected 1 viewer_samples row, got %d", len(samples))
	}
	got := samples[0]
	if got.Count != nil {
		t.Errorf("count = %d, want NULL", *got.Count)
	}
	if got.Viewers == nil || *got.Viewers != 12 {
		t.Errorf("viewers = %v, want 12", got.Viewers)
	}
	if got.VideoID == nil || *got.VideoID != 42 {
		t.Errorf("video_id = %v, want 42", got.VideoID)
	}
	if got.ChatMessages == nil || *got.ChatMessages != 3 {
		t.Errorf("chat_messages = %v, want 3", got.ChatMessages)
	}
}
