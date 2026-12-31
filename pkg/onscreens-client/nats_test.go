package onscreensClient

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	oe "github.com/adanalife/tripbot/pkg/onscreens-events"
	rot "github.com/adanalife/tripbot/pkg/rotator"
)

// recordingPublisher captures every publish so tests can assert on the
// subject + payload. Goroutine-safe. Satisfies natsclient.Publisher.
type recordingPublisher struct {
	mu        sync.Mutex
	Publishes []recordedPublish
}

type recordedPublish struct {
	Subject string
	Payload []byte
}

func (r *recordingPublisher) Publish(_ context.Context, subject string, payload []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]byte, len(payload))
	copy(cp, payload)
	r.Publishes = append(r.Publishes, recordedPublish{Subject: subject, Payload: cp})
}

// TestShowMiddleText_PublishesToNATS asserts the client fires the right
// subject + envelope on every ShowMiddleText.
func TestShowMiddleText_PublishesToNATS(t *testing.T) {
	rec := &recordingPublisher{}
	c := New(rec, "stage", "twitch")

	if err := c.ShowMiddleText(context.Background(), "hello world"); err != nil {
		t.Fatalf("ShowMiddleText: %v", err)
	}

	if len(rec.Publishes) != 1 {
		t.Fatalf("expected 1 publish, got %d", len(rec.Publishes))
	}
	pub := rec.Publishes[0]
	if pub.Subject != "tripbot.stage.onscreens.middle.show.twitch" {
		t.Errorf("subject = %q, want tripbot.stage.onscreens.middle.show.twitch", pub.Subject)
	}

	var ev oe.MiddleShow
	if err := json.Unmarshal(pub.Payload, &ev); err != nil {
		t.Fatalf("payload not valid JSON: %v", err)
	}
	if ev.Msg != "hello world" {
		t.Errorf("msg = %q, want hello world", ev.Msg)
	}
	if ev.EmittedAt == "" {
		t.Error("emitted_at empty")
	}
}

// TestShowMiddleText_TopicReflectsEnvAndPlatform covers the subject scoping
// per env AND per streaming platform — the trailing platform leaf is what
// keeps a Twitch overlay off the YouTube stream.
func TestShowMiddleText_TopicReflectsEnvAndPlatform(t *testing.T) {
	cases := []struct{ env, platform string }{
		{"prod", "twitch"},
		{"development", "youtube"},
		{"test", "twitch"},
	}
	for _, tc := range cases {
		t.Run(tc.env+"/"+tc.platform, func(t *testing.T) {
			rec := &recordingPublisher{}
			c := New(rec, tc.env, tc.platform)
			if err := c.ShowMiddleText(context.Background(), "x"); err != nil {
				t.Fatalf("ShowMiddleText: %v", err)
			}
			if len(rec.Publishes) != 1 {
				t.Fatalf("expected 1 publish")
			}
			want := "tripbot." + tc.env + ".onscreens.middle.show." + tc.platform
			if rec.Publishes[0].Subject != want {
				t.Errorf("subject = %q, want %q", rec.Publishes[0].Subject, want)
			}
		})
	}
}

// TestShowLeaderboard_PublishesToNATS asserts the leaderboard publish carries
// the structured {title, rows} payload (the server renders it).
func TestShowLeaderboard_PublishesToNATS(t *testing.T) {
	rec := &recordingPublisher{}
	c := New(rec, "prod", "twitch")

	rows := [][]string{{"alice", "100"}, {"bob", "50"}}
	if err := c.ShowLeaderboard(context.Background(), "Monthly Miles", rows); err != nil {
		t.Fatalf("ShowLeaderboard: %v", err)
	}

	if len(rec.Publishes) != 1 {
		t.Fatalf("expected 1 publish, got %d", len(rec.Publishes))
	}
	pub := rec.Publishes[0]
	if pub.Subject != "tripbot.prod.onscreens.leaderboard.show.twitch" {
		t.Errorf("subject = %q, want tripbot.prod.onscreens.leaderboard.show.twitch", pub.Subject)
	}

	var ev oe.LeaderboardShow
	if err := json.Unmarshal(pub.Payload, &ev); err != nil {
		t.Fatalf("payload not valid JSON: %v", err)
	}
	if ev.Title != "Monthly Miles" {
		t.Errorf("title = %q, want Monthly Miles", ev.Title)
	}
	if len(ev.Rows) != 2 || ev.Rows[0][0] != "alice" || ev.Rows[1][1] != "50" {
		t.Errorf("rows = %v, want [[alice 100] [bob 50]]", ev.Rows)
	}
}

// TestEmptyPayloadCommandsPublish covers the no-payload commands: each fires
// exactly one publish on its subject with an envelope that carries emitted_at.
func TestEmptyPayloadCommandsPublish(t *testing.T) {
	cases := []struct {
		name    string
		call    func(c *Client) error
		subject string
	}{
		{"middle.hide", func(c *Client) error { return c.HideMiddleText(context.Background()) }, "tripbot.stage.onscreens.middle.hide.twitch"},
		{"timewarp.show", func(c *Client) error { return c.ShowTimewarp(context.Background(), "viewer1", false) }, "tripbot.stage.onscreens.timewarp.show.twitch"},
		{"reply.show", func(c *Client) error { return c.ShowReply(context.Background(), "viewer1", "72°F") }, "tripbot.stage.onscreens.reply.show.twitch"},
		{"gps.show", func(c *Client) error { return c.ShowGPSImage(context.Background(), 60) }, "tripbot.stage.onscreens.gps.show.twitch"},
		{"gps.hide", func(c *Client) error { return c.HideGPSImage(context.Background()) }, "tripbot.stage.onscreens.gps.hide.twitch"},
		{"weather.show", func(c *Client) error { return c.ShowWeather(context.Background()) }, "tripbot.stage.onscreens.weather.show.twitch"},
		{"stateflag.show", func(c *Client) error { return c.ShowStateflag(context.Background(), "Utah") }, "tripbot.stage.onscreens.stateflag.show.twitch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingPublisher{}
			c := New(rec, "stage", "twitch")
			if err := tc.call(c); err != nil {
				t.Fatalf("call: %v", err)
			}
			if len(rec.Publishes) != 1 {
				t.Fatalf("expected 1 publish, got %d", len(rec.Publishes))
			}
			if rec.Publishes[0].Subject != tc.subject {
				t.Errorf("subject = %q, want %q", rec.Publishes[0].Subject, tc.subject)
			}
			var env oe.Command
			if err := json.Unmarshal(rec.Publishes[0].Payload, &env); err != nil {
				t.Fatalf("payload not valid JSON: %v", err)
			}
			if env.EmittedAt == "" {
				t.Error("emitted_at empty")
			}
		})
	}
}

// TestNilPublisher_NoPublishNoPanic asserts a nil publisher disables
// publishing without panicking.
func TestNilPublisher_NoPublishNoPanic(t *testing.T) {
	c := New(nil, "test", "twitch")
	if err := c.ShowMiddleText(context.Background(), "x"); err != nil {
		t.Fatalf("ShowMiddleText: %v", err)
	}
}

// one returns the single publish rec holds, decoded into ev.
func one(t *testing.T, rec *recordingPublisher, ev any) string {
	t.Helper()
	if len(rec.Publishes) != 1 {
		t.Fatalf("expected 1 publish, got %d", len(rec.Publishes))
	}
	if err := json.Unmarshal(rec.Publishes[0].Payload, ev); err != nil {
		t.Fatalf("payload not valid JSON: %v", err)
	}
	return rec.Publishes[0].Subject
}

// The rotators resolve their $variables from this payload, so every field the
// caller supplied has to arrive, under an envelope the client stamps itself.
func TestUpdateLocation_CarriesTheClipDataUnderAFreshEnvelope(t *testing.T) {
	rec := &recordingPublisher{}
	c := New(rec, "stage", "youtube")
	sent := oe.LocationData{
		Envelope: oe.Envelope{EmittedAt: "stale"},
		Location: "Moab", State: "Utah", Date: "May 13, 2018",
		Weather: "72°F and clear", Sunset: "8:21 PM", Lat: 38.57, Lng: -109.55,
	}
	if err := c.UpdateLocation(context.Background(), sent); err != nil {
		t.Fatalf("UpdateLocation: %v", err)
	}

	var got oe.LocationData
	if subject := one(t, rec, &got); subject != "tripbot.stage.onscreens.location.update.youtube" {
		t.Errorf("subject = %q", subject)
	}
	if got.EmittedAt == "" || got.EmittedAt == "stale" {
		t.Errorf("emitted_at = %q, want a fresh stamp", got.EmittedAt)
	}
	got.Envelope, sent.Envelope = oe.Envelope{}, oe.Envelope{}
	if got != sent {
		t.Errorf("payload = %+v, want %+v", got, sent)
	}
}

// The server holds a value for ttl_seconds, so the duration has to cross the
// wire in whole seconds.
func TestSetRotatorVar_SendsNameValueAndTTLInSeconds(t *testing.T) {
	rec := &recordingPublisher{}
	c := New(rec, "stage", "twitch")
	if err := c.SetRotatorVar(context.Background(), "miles_leader", "dana", 15*time.Minute); err != nil {
		t.Fatalf("SetRotatorVar: %v", err)
	}

	var got oe.RotatorVar
	if subject := one(t, rec, &got); subject != "tripbot.stage.onscreens.rotator.var.twitch" {
		t.Errorf("subject = %q", subject)
	}
	if got.Name != "miles_leader" || got.Value != "dana" || got.TTLSeconds != 900 {
		t.Errorf("payload = %+v, want miles_leader=dana for 900s", got)
	}
}

// The console edits every platform's copy through one tripbot instance, so the
// subject follows the platform argument and not the client's own.
func TestPublishRotatorConfig_RoutesByTheArgumentNotTheClientPlatform(t *testing.T) {
	rec := &recordingPublisher{}
	c := New(rec, "stage", "twitch")
	cfg := rot.DefaultConfig()
	cfg.RareMessage = "found it"
	if err := c.PublishRotatorConfig(context.Background(), "youtube", cfg); err != nil {
		t.Fatalf("PublishRotatorConfig: %v", err)
	}

	var got oe.RotatorConfig
	if subject := one(t, rec, &got); subject != "tripbot.stage.onscreens.rotator.config.youtube" {
		t.Errorf("subject = %q, want the youtube leaf", subject)
	}
	if !reflect.DeepEqual(got.Left, cfg.Left) || !reflect.DeepEqual(got.Right, cfg.Right) || got.RareMessage != "found it" {
		t.Errorf("payload does not carry the edited copy: %+v", got)
	}
}

// The payload fields the overlay draws from: who warped and whether the cover
// is drawn, whose answer is on the reply card, which flag flies.
func TestShowCommands_CarryTheirFields(t *testing.T) {
	ctx := context.Background()

	rec := &recordingPublisher{}
	_ = New(rec, "stage", "twitch").ShowTimewarp(ctx, "viewer1", true)
	var warp oe.TimewarpShow
	one(t, rec, &warp)
	if warp.Username != "viewer1" || !warp.NoBackground {
		t.Errorf("timewarp = %+v, want viewer1 with no background", warp)
	}

	rec = &recordingPublisher{}
	_ = New(rec, "stage", "twitch").ShowReply(ctx, "viewer1", "72°F")
	var reply oe.ReplyShow
	one(t, rec, &reply)
	if reply.Username != "viewer1" || reply.Msg != "72°F" {
		t.Errorf("reply = %+v", reply)
	}

	rec = &recordingPublisher{}
	_ = New(rec, "stage", "twitch").ShowStateflag(ctx, "Utah")
	var flag oe.StateflagShow
	one(t, rec, &flag)
	if flag.State != "Utah" {
		t.Errorf("stateflag = %+v", flag)
	}
}

// Without JetStream there is no stream to declare, and that is not an error:
// tripbot boots the same with NATS off.
func TestEnsureRotatorConfigStream_NoJetStreamIsANoOp(t *testing.T) {
	if err := EnsureRotatorConfigStream(context.Background(), nil, "stage"); err != nil {
		t.Errorf("EnsureRotatorConfigStream(nil) = %v, want nil", err)
	}
}
