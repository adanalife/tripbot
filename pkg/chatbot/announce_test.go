package chatbot

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/gateway"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/video"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// captureSubscriberEvents swaps a recording publisher onto the event bus and
// returns an accessor for the subscriber events emitted through it — the
// console-facing half of the announce path, which leaves no other trace.
func captureSubscriberEvents(t *testing.T) func() []eventbus.SubscriberEvent {
	t.Helper()
	rec := &recordingNATS{}
	saved := eventbus.Default
	eventbus.SetPublisher(rec)
	t.Cleanup(func() { eventbus.Default = saved })
	return func() []eventbus.SubscriberEvent {
		var out []eventbus.SubscriberEvent
		want := eventbus.SubscriberEventSubject(testConf.Environment)
		for _, pub := range rec.Publishes {
			if pub.Subject != want {
				continue
			}
			var ev eventbus.SubscriberEvent
			if err := json.Unmarshal(pub.Payload, &ev); err != nil {
				t.Fatalf("unmarshal subscriber event: %v", err)
			}
			out = append(out, ev)
		}
		return out
	}
}

// subAnnounceApp returns a test App with recorders on the three surfaces a sub
// touches: chat, the events table, and the session state that hands out the
// bonus mile.
func subAnnounceApp(t *testing.T) (*App, *recordingChat, *recordingEvents) {
	t.Helper()
	app := newTestApp(video.Video{})
	app.Sessions = &recordingSessions{}
	chat := &recordingChat{}
	app.Chat = chat
	rec := &recordingEvents{}
	app.Events = rec
	return app, chat, rec
}

// A new follower lands one follow event naming them — the durable rows a
// "followers gained" recap counts, and the only place the EventSub notice
// survives past the chat shout.
func TestAnnounceNewFollower_RecordsFollowEvent(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingEvents{}
	app.Events = rec

	app.AnnounceNewFollower("viewer1")

	if len(rec.Follows) != 1 {
		t.Fatalf("follows = %d, want 1", len(rec.Follows))
	}
	if rec.Follows[0] != "viewer1" {
		t.Errorf("follow username = %q, want viewer1", rec.Follows[0])
	}
}

// The follow event carries who the follower is when the platform says: a zero
// follower count is sent as zero, and no profile sends none of the fields.
func TestAnnounceNewFollower_EventCarriesProfile(t *testing.T) {
	app, _, _ := subAnnounceApp(t)
	created := time.Date(2019, 3, 2, 10, 0, 0, 0, time.UTC)
	app.Twitch = &recordingTwitch{
		ProfileOK:     true,
		ProfileResult: gateway.UserProfile{Followers: 0, CreatedAt: created, BroadcasterType: "affiliate", ProfileImageURL: "https://static-cdn.jtvnw.net/a.png"},
	}
	emitted := captureSubscriberEvents(t)

	app.AnnounceNewFollower("Viewer1")

	evs := emitted()
	if len(evs) != 1 {
		t.Fatalf("emitted %d subscriber events, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Followers == nil || *ev.Followers != 0 {
		t.Errorf("Followers = %v, want a present 0", ev.Followers)
	}
	if ev.AccountCreatedAt != "2019-03-02T10:00:00Z" || ev.BroadcasterType != "affiliate" || ev.AvatarURL != "https://static-cdn.jtvnw.net/a.png" {
		t.Errorf("profile fields = %q / %q / %q", ev.AccountCreatedAt, ev.BroadcasterType, ev.AvatarURL)
	}
}

// A follower the bot already knows arrives with their miles and guess record.
func TestAnnounceNewFollower_EventCarriesMilesAndGuesses(t *testing.T) {
	app, _, rec := subAnnounceApp(t)
	app.Sessions = &recordingSessions{FindResult: users.User{ID: 1, Username: "viewer1"}, Miles: 12.5}
	rec.GuessTotal, rec.GuessCorrect = 9, 4
	emitted := captureSubscriberEvents(t)

	app.AnnounceNewFollower("Viewer1")

	evs := emitted()
	if len(evs) != 1 {
		t.Fatalf("emitted %d subscriber events, want 1", len(evs))
	}
	if ev := evs[0]; ev.Miles != 12.5 || ev.Guesses != 9 || ev.GuessesCorrect != 4 {
		t.Errorf("miles/guesses = %v / %d / %d, want 12.5 / 9 / 4", ev.Miles, ev.Guesses, ev.GuessesCorrect)
	}
}

func TestAnnounceNewFollower_NoProfileSendsTheBareEvent(t *testing.T) {
	app, _, _ := subAnnounceApp(t)
	app.Twitch = &recordingTwitch{}
	emitted := captureSubscriberEvents(t)

	app.AnnounceNewFollower("viewer1")

	evs := emitted()
	if len(evs) != 1 || evs[0].Username != "viewer1" {
		t.Fatalf("events = %+v, want one follow naming viewer1", evs)
	}
	if evs[0].Followers != nil || evs[0].AccountCreatedAt != "" || evs[0].BroadcasterType != "" ||
		evs[0].Miles != 0 || evs[0].Guesses != 0 {
		t.Errorf("event carries profile fields with no profile: %+v", evs[0])
	}
}

// TestAnnounceNewFollower_NudgesCommands asserts the follow thank-you points
// new followers at the discovery command — a follow is the first moment a
// viewer learns the bot is interactive. The eventbus emit rides along
// unpublished (no NATS conn in tests), so this stays focused on the chat copy.
func TestAnnounceNewFollower_NudgesCommands(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingChat{}
	app.Chat = rec

	app.AnnounceNewFollower("viewer1")

	if len(rec.Says) != 1 {
		t.Fatalf("expected exactly one Say() call, got %d: %v", len(rec.Says), rec.Says)
	}
	if !strings.Contains(rec.Says[0], "@viewer1") {
		t.Errorf("expected @username in follow thank-you, got %q", rec.Says[0])
	}
	if !strings.Contains(rec.Says[0], "!commands") {
		t.Errorf("expected a !commands nudge in follow thank-you, got %q", rec.Says[0])
	}
}

// --- AnnounceCheer ---

// A cheer is thanked by name with the amount, and the viewer's cheer text is
// never echoed back into chat.
func TestAnnounceCheer_ThanksByNameWithoutEchoingTheMessage(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)

	app.AnnounceCheer("bitsviewer", 100, false)
	app.AnnounceCheer("", 1, true)

	if len(chat.Says) != 2 {
		t.Fatalf("says = %v, want one line per cheer", chat.Says)
	}
	if !strings.Contains(chat.Says[0], "@bitsviewer") || !strings.Contains(chat.Says[0], "100 bits") {
		t.Errorf("thank-you = %q, want the cheerer and the amount", chat.Says[0])
	}
	if strings.Contains(chat.Says[1], "@") || !strings.Contains(chat.Says[1], "1 bit,") {
		t.Errorf("anonymous thank-you = %q, want no @ and a singular bit", chat.Says[1])
	}
}

// announcementCount reads tripbot_announcements_total for one kind.
func announcementCount(t *testing.T, kind string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := metricReader().Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var n int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "tripbot_announcements_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if k, _ := dp.Attributes.Value("kind"); k.AsString() == kind {
					n += dp.Value
				}
			}
		}
	}
	return n
}

// A cheer counts as its own kind of shout, so a dashboard can tell a cheer
// thank-you from a sub's.
func TestAnnounceCheer_CountsACheerShout(t *testing.T) {
	app, _, _ := subAnnounceApp(t)
	before := announcementCount(t, "cheer")

	app.AnnounceCheer("bitsviewer", 100, false)

	if got := announcementCount(t, "cheer") - before; got != 1 {
		t.Errorf("cheer shouts counted = %d, want 1", got)
	}
}

// A follow, a sub and a gifted sub are each recorded with the clip on screen
// and the playhead into it — the pairing that says which footage earns them.
func TestFollowAndSubscribeEventsCarryAiring(t *testing.T) {
	app := newTestApp(video.Video{ID: 77})
	rec := &recordingEvents{}
	app.Events = rec

	app.AnnounceNewFollower("viewer1")
	app.AnnounceSubscriber("viewer2", false, "1000")
	app.AnnounceSubscriber("viewer3", true, "1000")

	if len(rec.Airings) != 3 {
		t.Fatalf("airings = %d, want 3", len(rec.Airings))
	}
	for i, got := range rec.Airings {
		if got.VideoID != 77 || got.TsSec == nil {
			t.Errorf("airing %d = %+v, want clip 77 with the playhead stamped", i, got)
		}
	}
}

// --- RecordRaid ---

// An incoming raid records one raid event carrying the raiding channel and
// party size, stamped with the airing clip and playhead — the row a per-clip
// audience rollup uses to discount the spike — and thanks the raider in chat
// by name with the party size.
func TestRecordRaid_RecordsRaidEventWithAiring(t *testing.T) {
	app := newTestApp(video.Video{ID: 77})
	rec := &recordingEvents{}
	app.Events = rec
	chat := &recordingChat{}
	app.Chat = chat
	emitted := captureSubscriberEvents(t)

	app.RecordRaid("somechannel", 25)

	if len(rec.Raids) != 1 {
		t.Fatalf("raids = %d, want 1", len(rec.Raids))
	}
	got := rec.Raids[0]
	if got.From != "somechannel" || got.Viewers != 25 {
		t.Errorf("raid = %+v, want somechannel raiding with 25 viewers", got)
	}
	if got.VideoID != 77 {
		t.Errorf("video id = %d, want 77", got.VideoID)
	}
	if got.TsSec == nil {
		t.Error("ts_sec = nil, want the playhead stamped")
	}
	if len(chat.Says) != 1 {
		t.Fatalf("chat says = %v, want exactly one raid shout", chat.Says)
	}
	if !strings.Contains(chat.Says[0], "@somechannel") || !strings.Contains(chat.Says[0], "25") {
		t.Errorf("raid shout = %q, want the raider's @name and the viewer count", chat.Says[0])
	}
	evs := emitted()
	if len(evs) != 1 || evs[0].Kind != "raid" || evs[0].Username != "somechannel" || evs[0].Platform != app.Platform {
		t.Errorf("subscriber events = %+v, want one raid event naming somechannel on %q", evs, app.Platform)
	}
}

// A raider who sends the raid twice in quick succession (the first looked like
// a failure from their side) is thanked and celebrated once; both raids are
// still logged, since each really did deliver viewers.
func TestRecordRaid_RepeatWithinWindowIsFoldedIntoOne(t *testing.T) {
	app := newTestApp(video.Video{ID: 77})
	rec := &recordingEvents{}
	app.Events = rec
	chat := &recordingChat{}
	app.Chat = chat
	emitted := captureSubscriberEvents(t)

	app.RecordRaid("somechannel", 9)
	app.RecordRaid("somechannel", 2)
	app.RecordRaid("otherchannel", 4)

	if len(rec.Raids) != 3 {
		t.Fatalf("raids = %d, want all 3 logged", len(rec.Raids))
	}
	if len(chat.Says) != 2 {
		t.Errorf("chat says = %v, want one shout per distinct raider", chat.Says)
	}
	if evs := emitted(); len(evs) != 2 {
		t.Errorf("subscriber events = %+v, want one per distinct raider", evs)
	}
}

// countingChat and discardEvents are goroutine-safe stand-ins for the
// recording fakes, for tests that call the app from several goroutines.
type countingChat struct {
	recordingChat
	says atomic.Int32
}

func (c *countingChat) Say(string) { c.says.Add(1) }

type discardEvents struct{ recordingEvents }

func (*discardEvents) Raided(context.Context, events.Raid) error { return nil }

// EventSub hands each event to its own goroutine, so a redelivered raid can
// arrive alongside the original: the fold still thanks the raider once.
func TestRecordRaid_ConcurrentRepeatsAreThankedOnce(t *testing.T) {
	app := newTestApp(video.Video{ID: 77})
	app.Events = &discardEvents{}
	app.Video = nil // the recording fake logs its calls unguarded
	chat := &countingChat{}
	app.Chat = chat

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { app.RecordRaid("somechannel", 5) })
	}
	wg.Wait()

	if got := chat.says.Load(); got != 1 {
		t.Errorf("chat says = %d, want 1", got)
	}
}

// A raid arriving before the player has a current clip still records, with
// empty airing context — the raid happened whether or not the playhead is
// known.
func TestRecordRaid_NoPlayerStillRecords(t *testing.T) {
	app := newTestApp(video.Video{})
	rec := &recordingEvents{}
	app.Events = rec
	app.Video = nil

	app.RecordRaid("somechannel", 25)

	if len(rec.Raids) != 1 {
		t.Fatalf("raids = %d, want 1", len(rec.Raids))
	}
	got := rec.Raids[0]
	if got.VideoID != 0 {
		t.Errorf("video id = %d, want 0 (writes NULL)", got.VideoID)
	}
	if got.TsSec != nil {
		t.Errorf("ts_sec = %v, want nil (writes NULL)", *got.TsSec)
	}
}

// --- AnnounceSubscriber ---

// A new sub gets thanked, opens a subscribed interval in the event log, and
// reaches the console tagged with its tier. The second chat line is the
// everyone-gets-a-mile announcement, which reports the live viewer count.
func TestAnnounceSubscriber_ThanksLogsAndReachesConsole(t *testing.T) {
	app, chat, rec := subAnnounceApp(t)
	events := captureSubscriberEvents(t)

	app.AnnounceSubscriber("viewer1", false, "1000")

	if len(chat.Says) != 2 {
		t.Fatalf("says = %d, want 2 (thank-you + bonus-mile announcement): %v", len(chat.Says), chat.Says)
	}
	if !strings.Contains(chat.Says[0], "@viewer1") {
		t.Errorf("thank-you = %q, want it to name @viewer1", chat.Says[0])
	}
	if !strings.Contains(chat.Says[1], "bonus mile") {
		t.Errorf("second line = %q, want the bonus-mile announcement", chat.Says[1])
	}
	if len(rec.Subs) != 1 || rec.Subs[0] != "viewer1" {
		t.Errorf("subscribe events = %v, want [viewer1]", rec.Subs)
	}
	got := events()
	if len(got) != 1 {
		t.Fatalf("subscriber events = %d, want 1", len(got))
	}
	if got[0].Kind != "sub" || got[0].Username != "viewer1" || got[0].Tier != "1000" {
		t.Errorf("event = %+v, want kind=sub username=viewer1 tier=1000", got[0])
	}
}

// A gift recipient's channel.subscribe opens their subscribed interval and
// nothing else: no chat lines, no mile grant, no console event. The gifter's
// own gift event celebrates the batch once, so a 50-gift bomb is one moment in
// chat rather than 100 bot lines.
func TestAnnounceSubscriber_GiftRecipientIsRecordedQuietly(t *testing.T) {
	app, chat, rec := subAnnounceApp(t)
	events := captureSubscriberEvents(t)

	app.AnnounceSubscriber("viewer1", true, "1000")

	if len(chat.Says) != 0 {
		t.Errorf("says = %v, want none for a gift recipient", chat.Says)
	}
	if gifts := app.Sessions.(*recordingSessions).Gifts; len(gifts) != 0 {
		t.Errorf("mile grants = %v, want none for a gift recipient", gifts)
	}
	if len(rec.Subs) != 1 {
		t.Errorf("subscribe events = %v, want the interval opened for a gift recipient too", rec.Subs)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("subscriber events = %+v, want none for a gift recipient", got)
	}
}

// The bonus-mile line reports how many viewers actually received the mile, so
// it reads honestly on a quiet stream rather than claiming a fixed audience.
func TestAnnounceSubscriber_BonusLineReportsLiveViewerCount(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)

	app.AnnounceSubscriber("viewer1", false, "1000")

	if !strings.Contains(chat.Says[1], "0 current viewers") {
		t.Errorf("bonus line = %q, want the live logged-in count (0 here)", chat.Says[1])
	}
}

// --- AnnounceGiftSub ---

// A named gifter is thanked by name with an emote per sub gifted, everyone
// logged in gets one mile per sub in a single grant, and the console gets the
// number of subs gifted so the panel can size the celebration.
func TestAnnounceGiftSub_NamesGifterAndCount(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)
	events := captureSubscriberEvents(t)

	app.AnnounceGiftSub("generousviewer", 5, "1000", false)

	if len(chat.Says) != 2 {
		t.Fatalf("says = %d, want 2 (thank-you + bonus-mile line): %v", len(chat.Says), chat.Says)
	}
	if !strings.Contains(chat.Says[0], "@generousviewer") || !strings.Contains(chat.Says[0], "5 subs") {
		t.Errorf("thank-you = %q, want the gifter and the count", chat.Says[0])
	}
	if n := strings.Count(chat.Says[0], "HolidayPresent"); n != 5 {
		t.Errorf("thank-you = %q, want an emote wall of 5, got %d", chat.Says[0], n)
	}
	if gifts := app.Sessions.(*recordingSessions).Gifts; len(gifts) != 1 || gifts[0] != 5 {
		t.Errorf("mile grants = %v, want one grant of 5", gifts)
	}
	if !strings.Contains(chat.Says[1], "5 bonus miles") {
		t.Errorf("bonus line = %q, want 5 bonus miles", chat.Says[1])
	}
	got := events()
	if len(got) != 1 {
		t.Fatalf("subscriber events = %d, want 1", len(got))
	}
	if got[0].Kind != "gift" || got[0].Username != "generousviewer" || got[0].GiftCount != 5 || got[0].IsAnonymous {
		t.Errorf("event = %+v, want kind=gift username=generousviewer gift_count=5 not anonymous", got[0])
	}
}

// A big bomb's emote wall stops at giftWallMax, so the line stays a chat line.
func TestAnnounceGiftSub_EmoteWallIsCapped(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)
	captureSubscriberEvents(t)

	app.AnnounceGiftSub("whale", 100, "1000", false)

	if n := strings.Count(chat.Says[0], "HolidayPresent"); n != giftWallMax {
		t.Errorf("emote wall = %d, want capped at %d", n, giftWallMax)
	}
	if len(chat.Says[0]) > 500 {
		t.Errorf("thank-you is %d chars, past Twitch's 500 limit", len(chat.Says[0]))
	}
	if gifts := app.Sessions.(*recordingSessions).Gifts; len(gifts) != 1 || gifts[0] != 100 {
		t.Errorf("mile grants = %v, want one grant of 100", gifts)
	}
}

// An anonymous gift must not leak an empty @ into chat — the thank-you says
// "an anonymous gifter" instead, and the console event carries the flag so the
// panel can render it the same way.
func TestAnnounceGiftSub_AnonymousGifterHasNoHandle(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)
	events := captureSubscriberEvents(t)

	app.AnnounceGiftSub("", 1, "1000", true)

	if len(chat.Says) != 2 {
		t.Fatalf("says = %d, want 2: %v", len(chat.Says), chat.Says)
	}
	if !strings.Contains(chat.Says[0], "a sub!") || !strings.Contains(chat.Says[1], "a bonus mile") {
		t.Errorf("lines = %v, want singular sub and mile", chat.Says)
	}
	if strings.Contains(chat.Says[0], "@") {
		t.Errorf("thank-you = %q, want no @handle for an anonymous gifter", chat.Says[0])
	}
	if !strings.Contains(chat.Says[0], "anonymous") {
		t.Errorf("thank-you = %q, want it to say the gift was anonymous", chat.Says[0])
	}
	got := events()
	if len(got) != 1 {
		t.Fatalf("subscriber events = %d, want 1", len(got))
	}
	if !got[0].IsAnonymous || got[0].Username != "" {
		t.Errorf("event = %+v, want anonymous with no username", got[0])
	}
}

// --- AnnounceResub ---

// A resub is thanked with the viewer's cumulative months and reaches the
// console with the streak and the note they typed.
func TestAnnounceResub_ThanksWithMonthsAndCarriesStreak(t *testing.T) {
	app := newTestApp(video.Video{})
	chat := &recordingChat{}
	app.Chat = chat
	rec := &recordingEvents{}
	app.Events = rec
	events := captureSubscriberEvents(t)

	app.AnnounceResub("viewer1", 12, 6, "2000", "still here!")

	if len(chat.Says) != 1 {
		t.Fatalf("says = %d, want 1: %v", len(chat.Says), chat.Says)
	}
	if !strings.Contains(chat.Says[0], "12-month") || !strings.Contains(chat.Says[0], "@viewer1") {
		t.Errorf("thank-you = %q, want the month count and @viewer1", chat.Says[0])
	}
	got := events()
	if len(got) != 1 {
		t.Fatalf("subscriber events = %d, want 1", len(got))
	}
	if got[0].Kind != "resub" || got[0].Months != 12 || got[0].Streak != 6 || got[0].Message != "still here!" {
		t.Errorf("event = %+v, want kind=resub months=12 streak=6 with the message", got[0])
	}
	// A resub reuses an interval that is already open, so nothing new is logged.
	if len(rec.Subs) != 0 {
		t.Errorf("subscribe events = %v, want none — the viewer was already subscribed", rec.Subs)
	}
}

// A viewer who hides their month count gets a thank-you without one, rather
// than a "0-month resub".
func TestAnnounceResub_OmitsMonthsWhenHidden(t *testing.T) {
	app := newTestApp(video.Video{})
	chat := &recordingChat{}
	app.Chat = chat

	app.AnnounceResub("viewer1", 0, 0, "1000", "")

	if len(chat.Says) != 1 {
		t.Fatalf("says = %d, want 1: %v", len(chat.Says), chat.Says)
	}
	if strings.Contains(chat.Says[0], "0-month") {
		t.Errorf("thank-you = %q, want no month count when it is hidden", chat.Says[0])
	}
	if !strings.Contains(chat.Says[0], "@viewer1") {
		t.Errorf("thank-you = %q, want it to name @viewer1", chat.Says[0])
	}
}

// --- RecordUnsubscribe ---

// An unsub closes the viewer's subscribed interval and says nothing in chat —
// without the close, the interval would run forever and any subscriber-months
// rollup would over-count.
func TestRecordUnsubscribe_ClosesIntervalSilently(t *testing.T) {
	app := newTestApp(video.Video{})
	chat := &recordingChat{}
	app.Chat = chat
	rec := &recordingEvents{}
	app.Events = rec

	app.RecordUnsubscribe("viewer1", false, "1000")

	if len(rec.Unsubs) != 1 || rec.Unsubs[0] != "viewer1" {
		t.Errorf("unsubscribe events = %v, want [viewer1]", rec.Unsubs)
	}
	if len(chat.Says) != 0 {
		t.Errorf("chat says = %v, want none — unsubs are not announced", chat.Says)
	}
}

// failingEvents is an Events whose subscription writes all fail, so the
// announce path can be exercised with the durable log unavailable.
type failingEvents struct{ noopEvents }

func (failingEvents) Follow(_ context.Context, _ string, _ events.Airing) error {
	return errors.New("db down")
}
func (failingEvents) Subscribe(_ context.Context, _ string, _ events.Airing) error {
	return errors.New("db down")
}
func (failingEvents) Unsubscribe(_ context.Context, _ string) error { return errors.New("db down") }

// A failed event write must not cost the viewer their shout-out or their bonus
// mile: the durable log is best-effort here, and the announce path logs the
// error and carries on rather than aborting mid-announcement.
func TestAnnounce_EventWriteFailureStillAnnounces(t *testing.T) {
	for _, tc := range []struct {
		name     string
		announce func(*App)
		wantSays int
	}{
		{"follower", func(a *App) { a.AnnounceNewFollower("viewer1") }, 1},
		{"subscriber", func(a *App) { a.AnnounceSubscriber("viewer1", false, "1000") }, 2},
		{"unsubscribe", func(a *App) { a.RecordUnsubscribe("viewer1", false, "1000") }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, chat, _ := subAnnounceApp(t)
			app.Events = failingEvents{}
			captureSubscriberEvents(t)

			tc.announce(app)

			if len(chat.Says) != tc.wantSays {
				t.Errorf("says = %d, want %d despite the failed event write: %v", len(chat.Says), tc.wantSays, chat.Says)
			}
		})
	}
}

// A gateway subscription is announced the way Twitch's is: a first one as a
// new subscriber, a returning member as a resub with their months and note, a
// gifted one quietly, and an ignored viewer's not at all.
func TestHandleGatewaySubscription_AnnouncesByShape(t *testing.T) {
	app, chat, rec := subAnnounceApp(t)
	app.Ignores = ignoreFunc(func(_, username string) bool { return username == "muted" })
	events := captureSubscriberEvents(t)
	ctx := context.Background()

	app.HandleGatewaySubscription(ctx, IncomingSubscription{User: "joiner", Level: "Passenger"})
	app.HandleGatewaySubscription(ctx, IncomingSubscription{User: "regular", Level: "Passenger", Months: 7, Message: "seven months of road"})
	app.HandleGatewaySubscription(ctx, IncomingSubscription{User: "lucky", Level: "Passenger", Gift: true})
	app.HandleGatewaySubscription(ctx, IncomingSubscription{User: "muted", Level: "Passenger"})

	if len(chat.Says) != 3 || !strings.Contains(chat.Says[0], "@joiner") ||
		!strings.Contains(chat.Says[1], "bonus mile") || !strings.Contains(chat.Says[2], "7-month resub, @regular") {
		t.Errorf("says = %q, want joiner's thank-you + bonus mile, then regular's 7-month resub", chat.Says)
	}
	if !slices.Equal(rec.Subs, []string{"joiner", "lucky"}) {
		t.Errorf("subscribe events = %v, want an interval opened for joiner and lucky only", rec.Subs)
	}
	got := events()
	if len(got) != 2 {
		t.Fatalf("subscriber events = %+v, want joiner's sub and regular's resub", got)
	}
	if got[0].Kind != "sub" || got[0].Username != "joiner" || got[0].Tier != "Passenger" {
		t.Errorf("event 0 = %+v, want kind=sub username=joiner tier=Passenger", got[0])
	}
	if got[1].Kind != "resub" || got[1].Username != "regular" || got[1].Months != 7 || got[1].Message != "seven months of road" {
		t.Errorf("event 1 = %+v, want kind=resub username=regular months=7 with the note", got[1])
	}
}
