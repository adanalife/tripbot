package followers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/gateway"
	"gorm.io/gorm"
)

// fakeLister answers each Diff with the next list, or err.
type fakeLister struct {
	lists [][]gateway.Follower
	err   error
}

func (f *fakeLister) ListFollowers(context.Context) ([]gateway.Follower, error) {
	if f.err != nil {
		return nil, f.err
	}
	next := f.lists[0]
	f.lists = f.lists[1:]
	return next, nil
}

func followers(ids ...string) []gateway.Follower {
	out := make([]gateway.Follower, 0, len(ids))
	for _, id := range ids {
		out = append(out, gateway.Follower{ID: id, Login: "user" + id})
	}
	return out
}

type unfollowRow struct {
	Username string
	Platform string
	Meta     string
}

func unfollows(t *testing.T, db *gorm.DB) []unfollowRow {
	t.Helper()
	var rows []unfollowRow
	if err := db.Raw(`SELECT username, platform, meta::text AS meta FROM events WHERE event = 'unfollow' ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestDiffSeedsThenRecordsWhoLeft(t *testing.T) {
	db := testdb.New(t)
	cfg := &c.TripbotConfig{Platform: "twitch"}
	l := &fakeLister{lists: [][]gateway.Follower{
		followers("1", "2", "3"),
		append(followers("1", "3", "4"), gateway.Follower{ID: "1", Login: "user1"}),
	}}
	ctx := context.Background()

	if err := Diff(ctx, cfg, l); err != nil {
		t.Fatal(err)
	}
	if got := unfollows(t, db); len(got) != 0 {
		t.Fatalf("first run recorded %v; want only a seeded snapshot", got)
	}

	if err := Diff(ctx, cfg, l); err != nil {
		t.Fatal(err)
	}
	got := unfollows(t, db)
	if len(got) != 1 || got[0].Username != "user2" || got[0].Platform != "twitch" {
		t.Fatalf("unfollows = %+v; want just user2 on twitch", got)
	}
	var meta struct {
		UserID   string    `json:"user_id"`
		LastSeen time.Time `json:"last_seen"`
	}
	if err := json.Unmarshal([]byte(got[0].Meta), &meta); err != nil || meta.UserID != "2" || meta.LastSeen.IsZero() {
		t.Errorf("meta = %s (%v); want user_id 2 and a last_seen", got[0].Meta, err)
	}

	var ids []string
	db.Raw(`SELECT user_id FROM follower_snapshots WHERE platform = 'twitch' ORDER BY user_id`).Scan(&ids)
	if len(ids) != 3 || ids[0] != "1" || ids[1] != "3" || ids[2] != "4" {
		t.Errorf("snapshot = %v; want [1 3 4]", ids)
	}
}

// Snapshots are per platform: a youtube diff must not read twitch's followers
// as its own departed audience.
func TestDiffKeepsPlatformsApart(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	tw := &fakeLister{lists: [][]gateway.Follower{followers("1", "2")}}
	if err := Diff(ctx, &c.TripbotConfig{Platform: "twitch"}, tw); err != nil {
		t.Fatal(err)
	}
	yt := &fakeLister{lists: [][]gateway.Follower{followers("UC_a"), followers("UC_a")}}
	for range 2 {
		if err := Diff(ctx, &c.TripbotConfig{Platform: "youtube"}, yt); err != nil {
			t.Fatal(err)
		}
	}
	if got := unfollows(t, db); len(got) != 0 {
		t.Errorf("unfollows = %+v; want none across platforms", got)
	}
}

// YouTube has no follow notice, so the diff records its follows: one for each
// id new since the last reading, none on the seeding run, and none on Twitch,
// where EventSub records them.
func TestDiffRecordsFollowsOffTwitch(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	newcomer := gateway.Follower{ID: "UC_c", Login: "carol", FollowedAt: at}
	yt := &fakeLister{lists: [][]gateway.Follower{
		followers("UC_a", "UC_b"),
		append(followers("UC_a", "UC_b"), newcomer),
		append(followers("UC_a", "UC_b"), newcomer),
	}}
	tw := &fakeLister{lists: [][]gateway.Follower{followers("1"), followers("1", "2")}}
	pub := &recordingPublisher{}
	prev := eventbus.Default
	eventbus.SetPublisher(pub)
	t.Cleanup(func() { eventbus.SetPublisher(prev) })
	for range 3 {
		if err := Diff(ctx, &c.TripbotConfig{Platform: "youtube"}, yt); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := Diff(ctx, &c.TripbotConfig{Platform: "twitch"}, tw); err != nil {
			t.Fatal(err)
		}
	}

	var got []unfollowRow
	if err := db.Raw(`SELECT username, platform, meta::text AS meta FROM events WHERE event = 'follow' ORDER BY id`).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Username != "carol" || got[0].Platform != "youtube" {
		t.Fatalf("follows = %+v; want just carol on youtube", got)
	}
	var meta struct {
		UserID     string    `json:"user_id"`
		FollowedAt time.Time `json:"followed_at"`
	}
	if err := json.Unmarshal([]byte(got[0].Meta), &meta); err != nil || meta.UserID != "UC_c" || !meta.FollowedAt.Equal(at) {
		t.Errorf("meta = %s (%v); want user_id UC_c and followed_at %s", got[0].Meta, err, at)
	}

	// The console hears the same one follow; Twitch's comes from EventSub.
	if len(pub.payloads) != 1 {
		t.Fatalf("published %d subscriber events; want 1", len(pub.payloads))
	}
	var ev eventbus.SubscriberEvent
	if err := json.Unmarshal(pub.payloads[0], &ev); err != nil || ev.Kind != "follow" || ev.Username != "carol" || ev.Platform != "youtube" {
		t.Errorf("published %s (%v); want a youtube follow by carol", pub.payloads[0], err)
	}
}

// recordingPublisher keeps every payload published to the subscriber subject.
type recordingPublisher struct{ payloads [][]byte }

func (r *recordingPublisher) Publish(_ context.Context, subject string, payload []byte) {
	if strings.HasSuffix(subject, ".chat.subscriber") {
		r.payloads = append(r.payloads, payload)
	}
}

// A follow the events table refuses must fail the diff before the snapshot is
// saved: swallowed, the newcomer would be in the snapshot with no follow row,
// and no later run would report them.
func TestDiffSurfacesAFollowWriteError(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()
	// Postgres refuses a NUL byte in text, which fails the follow insert.
	unwritable := gateway.Follower{ID: "UC_c", Login: "car\x00ol"}
	yt := &fakeLister{lists: [][]gateway.Follower{
		followers("UC_a"),
		append(followers("UC_a"), unwritable),
	}}
	cfg := &c.TripbotConfig{Platform: "youtube"}
	if err := Diff(ctx, cfg, yt); err != nil {
		t.Fatal(err)
	}
	err := Diff(ctx, cfg, yt)
	if err == nil || !strings.Contains(err.Error(), "record follow UC_c") {
		t.Fatalf("Diff = %v; want the follow write's error", err)
	}
}

// A read that loses most of the channel, or comes back empty, is a bad read,
// not churn: it must error and leave the snapshot to compare against next time.
func TestDiffRefusesAMassDrop(t *testing.T) {
	ids := make([]string, 200)
	for i := range ids {
		ids[i] = string(rune('A'+i/26)) + string(rune('a'+i%26))
	}
	for name, next := range map[string][]gateway.Follower{
		"half gone": followers(ids[:100]...),
		"empty":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			db := testdb.New(t)
			cfg := &c.TripbotConfig{Platform: "twitch"}
			l := &fakeLister{lists: [][]gateway.Follower{followers(ids...), next}}
			if err := Diff(context.Background(), cfg, l); err != nil {
				t.Fatal(err)
			}
			if err := Diff(context.Background(), cfg, l); err == nil {
				t.Fatal("Diff = nil; want a refusal")
			}
			if got := unfollows(t, db); len(got) != 0 {
				t.Errorf("recorded %d unfollows from a bad read", len(got))
			}
			var n int64
			db.Table("follower_snapshots").Count(&n)
			if n != 200 {
				t.Errorf("snapshot has %d rows; want the 200 kept", n)
			}
		})
	}
}

// A mass drop the next read still shows is real: the second read records it.
// A read that recovers, comes back empty again, or shares nobody with the
// snapshot records nothing.
func TestDiffBelievesAMassDropOnTheSecondRead(t *testing.T) {
	ids := make([]string, 200)
	for i := range ids {
		ids[i] = string(rune('A'+i/26)) + string(rune('a'+i%26))
	}
	strangers := followers("s1", "s2", "s3")
	for name, tc := range map[string]struct {
		second, third []gateway.Follower
		thirdRefused  bool
		unfollows     int
		rows          int64
	}{
		"still gone":  {second: followers(ids[:100]...), third: followers(ids[:100]...), unfollows: 100, rows: 100},
		"recovered":   {second: followers(ids[:100]...), third: followers(ids...), rows: 200},
		"empty twice": {thirdRefused: true, rows: 200},
		"strangers":   {second: strangers, third: strangers, thirdRefused: true, rows: 200},
	} {
		t.Run(name, func(t *testing.T) {
			db := testdb.New(t)
			cfg := &c.TripbotConfig{Platform: "twitch"}
			l := &fakeLister{lists: [][]gateway.Follower{followers(ids...), tc.second, tc.third}}
			ctx := context.Background()
			if err := Diff(ctx, cfg, l); err != nil {
				t.Fatal(err)
			}
			if err := Diff(ctx, cfg, l); err == nil {
				t.Fatal("second Diff = nil; want a refusal")
			}
			if err := Diff(ctx, cfg, l); (err != nil) != tc.thirdRefused {
				t.Fatalf("third Diff = %v; want refused = %v", err, tc.thirdRefused)
			}
			if got := unfollows(t, db); len(got) != tc.unfollows {
				t.Errorf("recorded %d unfollows; want %d", len(got), tc.unfollows)
			}
			var n int64
			db.Table("follower_snapshots").Count(&n)
			if n != tc.rows {
				t.Errorf("snapshot has %d rows; want %d", n, tc.rows)
			}
		})
	}
}

func TestDiffSurfacesAListError(t *testing.T) {
	want := errors.New("gateway down")
	if err := Diff(context.Background(), &c.TripbotConfig{Platform: "twitch"}, &fakeLister{err: want}); !errors.Is(err, want) {
		t.Errorf("err = %v; want %v", err, want)
	}
}

func TestMaxGone(t *testing.T) {
	for stored, want := range map[int]int{0: 25, 50: 25, 2400: 480} {
		if got := maxGone(stored); got != want {
			t.Errorf("maxGone(%d) = %d; want %d", stored, got, want)
		}
	}
}
