package onscreensClient

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/adanalife/tripbot/pkg/denylist"
	"github.com/adanalife/tripbot/pkg/natsclient"
	oe "github.com/adanalife/tripbot/pkg/onscreens-events"
	rot "github.com/adanalife/tripbot/pkg/rotator"
	"github.com/nats-io/nats.go/jetstream"
)

// Client publishes onscreens overlay commands onto NATS. Construct via
// New(nats, env, platform).
//
// NATS is the sole command transport: onscreens-server subscribes to these
// subjects and drives the overlays. The HTTP command path (the mirror that
// preceded the peel) is gone. nats may still be nil in tests that don't
// exercise pubsub — publishes no-op then.
//
// Every piece of text a command draws on the stream passes the output denylist
// first.
//
// platform is the streaming platform this tripbot instance serves ("twitch" /
// "youtube"); it's the trailing leaf on every subject so only the matching
// onscreens-<platform> server receives these overlays — a Twitch-triggered
// leaderboard never renders on the YouTube stream.
type Client struct {
	nats     natsclient.Publisher
	env      string
	platform string
}

// New returns a Client that publishes commands for the given environment and
// streaming platform. Pass natsclient.DefaultPublisher() in production, or a
// nil publisher to disable publishing (tests).
func New(nats natsclient.Publisher, env, platform string) *Client {
	return &Client{nats: nats, env: env, platform: platform}
}

// publish marshals ev and fires it on subject. Fire-and-forget: marshal
// errors are logged, and a nil publisher (or a nil underlying conn) no-ops.
func (c *Client) publish(ctx context.Context, subject string, ev any) {
	if c.nats == nil {
		return
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		slog.ErrorContext(ctx, "marshal onscreens event", "err", err, "subject", subject)
		return
	}
	c.nats.Publish(ctx, subject, payload)
}

func (c *Client) HideMiddleText(ctx context.Context) error {
	c.publish(ctx, oe.MiddleHideSubject(c.env, c.platform), oe.Command{Envelope: oe.NewEnvelope()})
	return nil
}

func (c *Client) ShowMiddleText(ctx context.Context, msg string) error {
	c.publish(ctx, oe.MiddleShowSubject(c.env, c.platform), oe.MiddleShow{
		Envelope: oe.NewEnvelope(),
		Msg:      denylist.Redact(msg),
	})
	return nil
}

func (c *Client) ShowLeaderboard(ctx context.Context, title string, leaderboard [][]string) error {
	// onscreens-server renders the HTML from the structured {title, rows}
	// payload it receives on this subject.
	rows := make([][]string, len(leaderboard))
	for i, row := range leaderboard {
		rows[i] = make([]string, len(row))
		for j, cell := range row {
			rows[i][j] = denylist.Redact(cell)
		}
	}
	c.publish(ctx, oe.LeaderboardShowSubject(c.env, c.platform), oe.LeaderboardShow{
		Envelope: oe.NewEnvelope(),
		Title:    denylist.Redact(title),
		Rows:     rows,
	})
	return nil
}

func (c *Client) ShowTimewarp(ctx context.Context, username string, noBackground bool) error {
	c.publish(ctx, oe.TimewarpShowSubject(c.env, c.platform), oe.TimewarpShow{
		Envelope:     oe.NewEnvelope(),
		Username:     denylist.Redact(username),
		NoBackground: noBackground,
	})
	return nil
}

// ShowReply puts a command's answer to username on the reply overlay.
func (c *Client) ShowReply(ctx context.Context, username, msg string) error {
	c.publish(ctx, oe.ReplyShowSubject(c.env, c.platform), oe.ReplyShow{
		Envelope: oe.NewEnvelope(),
		Username: username,
		Msg:      msg,
	})
	return nil
}

// UpdateLocation publishes what's known about the currently-playing clip —
// location, state, date, conditions, sunset — for the rotators to resolve their
// $variables from (see oe.LocationData). The envelope is stamped here so callers
// only supply the data. Fire-and-forget; tripbot republishes on a timer.
func (c *Client) UpdateLocation(ctx context.Context, data oe.LocationData) error {
	data.Envelope = oe.NewEnvelope()
	data.Location = denylist.Redact(data.Location)
	c.publish(ctx, oe.LocationUpdateSubject(c.env, c.platform), data)
	return nil
}

// SetRotatorVar publishes one named rotator $variable value, eligible for ttl
// unless republished sooner (see oe.RotatorVar). An empty value clears the name.
// Fire-and-forget, like UpdateLocation.
func (c *Client) SetRotatorVar(ctx context.Context, name, value string, ttl time.Duration) error {
	c.publish(ctx, oe.RotatorVarSubject(c.env, c.platform), oe.RotatorVar{
		Envelope:   oe.NewEnvelope(),
		Name:       name,
		Value:      value,
		TTLSeconds: int(ttl.Seconds()),
	})
	return nil
}

// PublishRotatorConfig pushes edited corner-rotator copy to a platform's
// onscreens-server, which swaps it into its live pools.
//
// The platform is a parameter here rather than the client's own, unlike every
// command above. The admin console edits all platforms' copy through whichever
// single tripbot instance it's pointed at, and the subject's platform leaf is
// what routes each document to the right onscreens-server — so tripbot-twitch
// legitimately publishes YouTube's copy. Every instance in an env shares the
// same NATS.
//
// EnsureRotatorConfigStream must have run first, or the publish is captured by
// no stream and won't survive an onscreens-server restart.
func (c *Client) PublishRotatorConfig(ctx context.Context, platform string, cfg rot.Config) error {
	c.publish(ctx, oe.RotatorConfigSubject(c.env, platform), oe.RotatorConfig{
		Envelope:    oe.NewEnvelope(),
		Left:        cfg.Left,
		Right:       cfg.Right,
		RareMessage: cfg.RareMessage,
	})
	return nil
}

// EnsureRotatorConfigStream declares the last-value stream that retains the most
// recent rotator copy per platform. Idempotent, and a no-op without JetStream;
// onscreens-server ensures the same stream at boot, since whichever side starts
// first has to declare it (a core publish to an uncovered subject is dropped).
func EnsureRotatorConfigStream(ctx context.Context, js jetstream.JetStream, env string) error {
	return natsclient.EnsureLastValueStream(ctx, js,
		oe.RotatorConfigStreamName,
		"Last admin-console rotator copy per platform, for restore-on-restart.",
		[]string{oe.RotatorConfigWildcard(env)})
}

func (c *Client) ShowGPSImage(ctx context.Context, dur time.Duration) error {
	// dur isn't transported: the GPS overlay has no auto-expiry, so it stays up
	// until HideGPSImage. The parameter is kept for symmetry with the other
	// timed overlays.
	c.publish(ctx, oe.GPSShowSubject(c.env, c.platform), oe.Command{Envelope: oe.NewEnvelope()})
	return nil
}

// ShowWeather puts the weather overlay up for one turn, outside its schedule.
func (c *Client) ShowWeather(ctx context.Context) error {
	c.publish(ctx, oe.WeatherShowSubject(c.env, c.platform), oe.Command{Envelope: oe.NewEnvelope()})
	return nil
}

// ShowStateflag puts state's flag on screen for one turn.
func (c *Client) ShowStateflag(ctx context.Context, state string) error {
	c.publish(ctx, oe.StateflagShowSubject(c.env, c.platform), oe.StateflagShow{Envelope: oe.NewEnvelope(), State: state})
	return nil
}

func (c *Client) HideGPSImage(ctx context.Context) error {
	c.publish(ctx, oe.GPSHideSubject(c.env, c.platform), oe.Command{Envelope: oe.NewEnvelope()})
	return nil
}
