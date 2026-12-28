package onscreensServer

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/adanalife/tripbot/pkg/natsclient"
	oe "github.com/adanalife/tripbot/pkg/onscreens-events"
	rot "github.com/adanalife/tripbot/pkg/rotator"
	"github.com/nats-io/nats.go"
)

// StartNATSSubscribers attaches the server's NATS subscriptions to the
// package-singleton *nats.Conn (initialized by main via natsclient.Connect).
// No-op when the conn is nil (NATS_URL unset) — with the HTTP command path
// peeled off, the overlays simply receive no commands in that case.
//
// NATS is the sole transport for the onscreens command surface: each handler
// drives the overlay the matching command targets. (The HTTP command path was
// the mirror this burned in against, since peeled off.) Subscribers are
// registered explicitly (not via an onscreens.> wildcard) so each gets its own
// subscribe log line and the dispatch stays readable.
func (s *Server) StartNATSSubscribers(ctx context.Context) {
	conn := natsclient.Conn()
	if conn == nil {
		slog.InfoContext(ctx, "nats subscriber skipped (NATS_URL unset)")
		return
	}
	// This server serves exactly one platform; subscribe only to that
	// platform's leaf so a Twitch-triggered overlay never renders here on the
	// YouTube stream (and vice versa).
	env := s.cfg.Environment
	platform := s.cfg.Platform
	subs := []struct {
		subject string
		handler nats.MsgHandler
	}{
		{oe.MiddleShowSubject(env, platform), s.handleMiddleShow},
		{oe.MiddleHideSubject(env, platform), s.handleMiddleHide},
		{oe.LeaderboardShowSubject(env, platform), s.handleLeaderboardShow},
		{oe.LeaderboardHideSubject(env, platform), s.handleLeaderboardHide},
		{oe.TimewarpShowSubject(env, platform), s.handleTimewarpShow},
		{oe.TimewarpHideSubject(env, platform), s.handleTimewarpHide},
		{oe.GPSShowSubject(env, platform), s.handleGPSShow},
		{oe.GPSHideSubject(env, platform), s.handleGPSHide},
		{oe.ReplyShowSubject(env, platform), s.handleReplyShow},
		{oe.MinimapShowSubject(env, platform), s.handleMinimapShow},
		{oe.MinimapHideSubject(env, platform), s.handleMinimapHide},
		{oe.GaugeShowSubject(env, platform), s.handleGaugeShow},
		{oe.GaugeHideSubject(env, platform), s.handleGaugeHide},
		{oe.WeatherShowSubject(env, platform), s.handleWeatherShow},
		{oe.StateflagShowSubject(env, platform), s.handleStateflagShow},
		{oe.LocationUpdateSubject(env, platform), s.handleLocationUpdate},
		{oe.RotatorVarSubject(env, platform), s.handleRotatorVar},
		{oe.RotatorConfigSubject(env, platform), s.handleRotatorConfig},
	}
	for _, sb := range subs {
		// Best-effort: one bad subject shouldn't stop the rest from binding.
		if _, err := conn.Subscribe(sb.subject, sb.handler); err != nil {
			slog.ErrorContext(ctx, "nats subscribe failed", "err", err, "subject", sb.subject)
			continue
		}
		slog.InfoContext(ctx, "nats subscribed", "subject", sb.subject)
	}
}

// handleMiddleShow shows the middle text. Strict: a missing msg or malformed
// body is dropped — a show with no content is a publisher bug, not an intent.
func (s *Server) handleMiddleShow(m *nats.Msg) {
	var ev oe.MiddleShow
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		slog.Error("nats: decode middle.show", "err", err, "subject", m.Subject)
		return
	}
	if ev.Msg == "" {
		slog.Warn("nats: middle.show missing msg", "subject", m.Subject)
		return
	}
	// The show and its timer change together, under the lock an expiring
	// timer takes, so an earlier message's timer can't hide this one.
	s.middleExpiryMu.Lock()
	defer s.middleExpiryMu.Unlock()
	s.MiddleText.Show(ev.Msg)
	// Persist the new state so the overlay survives a server restart.
	publishMiddleState(context.Background(), s.cfg.Environment, s.cfg.Platform, ev.Msg, true)
	s.armMiddleHide(time.Duration(ev.HideAfterSeconds) * time.Second)
}

// scheduleMiddleHide arms the auto-hide a middle.show asked for, replacing any
// timer an earlier show left pending. A non-positive duration means "stay up",
// which is also how it cancels the previous message's timer.
//
// The hide goes through handleMiddleHide rather than the overlay's own expiry
// sweep, so an expired message persists as hidden the way a console hide does
// — the sweep only flips the in-memory flag, and a restart after it would
// restore the text as showing.
func (s *Server) scheduleMiddleHide(after time.Duration) {
	s.middleExpiryMu.Lock()
	defer s.middleExpiryMu.Unlock()
	s.armMiddleHide(after)
}

// armMiddleHide is scheduleMiddleHide for a caller already holding
// middleExpiryMu.
func (s *Server) armMiddleHide(after time.Duration) {
	if s.middleExpiry != nil {
		s.middleExpiry.Stop()
		s.middleExpiry = nil
	}
	if after <= 0 {
		return
	}
	// The callback reads t only under the lock held here, so it sees t assigned.
	var t *time.Timer
	t = time.AfterFunc(after, func() {
		s.middleExpiryMu.Lock()
		defer s.middleExpiryMu.Unlock()
		s.expireMiddle(t)
	})
	s.middleExpiry = t
}

// expireMiddle hides the middle text for timer t, unless a later show or hide
// already replaced t. Stop can't recall a timer that has already fired, so the
// callback checks for itself. The caller holds middleExpiryMu.
func (s *Server) expireMiddle(t *time.Timer) {
	if s.middleExpiry != t {
		return
	}
	s.hideMiddle()
}

// handleMiddleHide hides the middle text. Hide retains the overlay's Content,
// so the persisted state keeps the text (showing=false) — a restart restores
// it hidden, matching the live state rather than blanking it.
func (s *Server) handleMiddleHide(_ *nats.Msg) {
	s.middleExpiryMu.Lock()
	defer s.middleExpiryMu.Unlock()
	s.hideMiddle()
}

// hideMiddle cancels any pending auto-hide, hides the middle text and persists
// it hidden. The caller holds middleExpiryMu.
func (s *Server) hideMiddle() {
	s.armMiddleHide(0)
	s.MiddleText.Hide()
	publishMiddleState(context.Background(), s.cfg.Environment, s.cfg.Platform, s.MiddleText.Content(), false)
}

// handleLeaderboardShow renders the {title, rows} payload server-side and
// shows it for the standard duration — the same path the HTTP handler takes.
func (s *Server) handleLeaderboardShow(m *nats.Msg) {
	var ev oe.LeaderboardShow
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		slog.Error("nats: decode leaderboard.show", "err", err, "subject", m.Subject)
		return
	}
	s.Leaderboard.ShowFor(renderLeaderboard(ev.Title, ev.Rows), leaderboardDuration)
}

// The hide + empty-payload show handlers below take no data beyond the
// envelope, so the body isn't inspected: the subject is the whole intent.
// Hides are lenient by construction (nothing to reject).
func (s *Server) handleLeaderboardHide(_ *nats.Msg) { s.Leaderboard.Hide() }
func (s *Server) handleTimewarpHide(_ *nats.Msg)    { s.Timewarp.Hide() }
func (s *Server) handleGPSShow(_ *nats.Msg)         { s.GPS.Show("") }
func (s *Server) handleGPSHide(_ *nats.Msg)         { s.GPS.Hide() }
func (s *Server) handleMinimapShow(_ *nats.Msg)     { s.setMinimap(true, time.Now()) }
func (s *Server) handleMinimapHide(_ *nats.Msg)     { s.setMinimap(false, time.Now()) }
func (s *Server) handleWeatherShow(_ *nats.Msg)     { s.showWeatherUntil(time.Now().Add(weatherShowFor)) }

// handleLocationUpdate caches the currently-playing clip's data as the values the
// rotators' $variables resolve to, and plots its coordinate on the minimap.
// Lenient: a malformed body is dropped; empty fields are allowed, and a line
// referencing an empty one is simply passed over until its data arrives.
func (s *Server) handleLocationUpdate(m *nats.Msg) {
	var ev oe.LocationData
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		slog.Error("nats: decode location.update", "err", err, "subject", m.Subject)
		return
	}
	liveLocation.set(rot.Vars{
		"location": ev.Location,
		"state":    ev.State,
		"date":     ev.Date,
		"weather":  ev.Weather,
		"sunset":   ev.Sunset,
	}, time.Now())
	s.plotMinimap(ev.Lat, ev.Lng, ev.State, time.Now())
}

// handleRotatorVar caches one named $variable value for as long as its producer
// said it holds. Lenient: a malformed body or a nameless value is dropped.
func (s *Server) handleRotatorVar(m *nats.Msg) {
	var ev oe.RotatorVar
	if err := json.Unmarshal(m.Data, &ev); err != nil || ev.Name == "" {
		slog.Error("nats: decode rotator.var", "err", err, "subject", m.Subject)
		return
	}
	liveVars.set(ev.Name, ev.Value, time.Duration(ev.TTLSeconds)*time.Second, time.Now())
}

// handleTimewarpShow triggers the full-screen warp. The overlay's Content
// carries the triggering chatter's username (lenient: a malformed body or a
// missing username just yields no credit line — the warp still plays). The
// browser source reads Content to render the "@username" credit under the
// TIMEWARP wordmark.
func (s *Server) handleTimewarpShow(m *nats.Msg) {
	var ev oe.TimewarpShow
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		slog.Error("nats: decode timewarp.show", "err", err, "subject", m.Subject)
	}
	if ev.Direction != "" {
		// A direction marks the warp on screen; it never starts one.
		if s.Timewarp.IsShowing() && (ev.Direction == oe.WarpForward || ev.Direction == oe.WarpBack) {
			s.timewarpDirection.Store(ev.Direction)
		}
		return
	}
	s.timewarpDirection.Store("")
	s.timewarpNoBackground.Store(ev.NoBackground)
	s.Timewarp.ShowFor(ev.Username, timewarpDuration)
}
