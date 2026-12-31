package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/adanalife/tripbot/pkg/followers"
	"github.com/adanalife/tripbot/pkg/gateway"
	"github.com/adanalife/tripbot/pkg/instrumentation"
	mytwitch "github.com/adanalife/tripbot/pkg/twitch"
	"github.com/adanalife/tripbot/pkg/viewstats"
)

// gatewayChatterSource is the cmd-wired users.ChatterSource. Chatter refresh and
// the live follower check route through the platform-gateway (the single Helix
// caller); the cached reads (Chatters / ChatterCount / IsSubscriber) read
// tripbot's in-process audience cache — which the refresh populates from the
// gateway — so they need no dispatch.
//
// t.gateway is nil only on an instance with no TWITCH_API_URL wired — a
// non-Twitch instance, or a local/CI Twitch instance with no gateway. There is
// no in-process Helix fallback, so the audience/follower features simply have
// no backend there: the refreshes no-op (keeping the empty cache) and the
// follower check fails closed. Real deploys always wire TWITCH_API_URL.
type gatewayChatterSource struct{ t *Tripbot }

func (s gatewayChatterSource) Chatters() map[string]struct{} { return mytwitch.Chatters() }
func (s gatewayChatterSource) ChatterCount() int             { return mytwitch.ChatterCount() }

func (s gatewayChatterSource) IsSubscriber(username string) bool {
	return mytwitch.UserIsSubscriber(username)
}

func (s gatewayChatterSource) SubscriberTier(username string) int {
	return mytwitch.UserSubscriberTier(username)
}

// UpdateChatters refreshes the cached chatter set from the gateway. A gateway
// error keeps the prior cached set, matching the don't-zero-on-error posture.
func (s gatewayChatterSource) UpdateChatters() {
	if s.t.gateway == nil {
		return
	}
	ctx := context.Background()
	count, logins, err := s.t.gateway.Chatters(ctx)
	if err != nil {
		slog.WarnContext(ctx, "gateway chatters refresh failed; keeping cached set", "err", err)
		return
	}
	mytwitch.SetChatters(logins, count)
}

// UpdateAudience refreshes the cached concurrent-viewer reading from the
// gateway. Unlike the chatter refresh this discards the prior value on error
// rather than keeping it: each reading is stamped onto its own timestamped
// sample row, so a stale count would be recorded as a fresh observation of a
// minute it never saw. An unreported audience writes NULL, which is true.
func (s gatewayChatterSource) UpdateAudience() {
	gw := s.t.audienceGateway()
	if gw == nil {
		s.t.setAudience(viewstats.Audience{})
		return
	}
	ctx := context.Background()
	a, err := gw.Viewers(ctx)
	if err != nil {
		slog.WarnContext(ctx, "gateway viewers refresh failed; recording no audience", "err", err)
		s.t.setAudience(viewstats.Audience{})
		return
	}
	s.t.setAudience(viewstats.Audience{Count: a.Count, Live: a.Live, Reported: a.Reported})
}

// Audience returns the reading cached by the last UpdateAudience.
func (s gatewayChatterSource) Audience() viewstats.Audience { return s.t.audience() }

// IsFollower reports whether username follows the channel, via the gateway. The
// broadcaster can't follow themselves, so admins short-circuit to true; no
// gateway (or a gateway error) fails closed (treated as non-follower).
func (s gatewayChatterSource) IsFollower(username string) bool {
	if s.t.cfg.UserIsAdmin(username) {
		return true
	}
	if s.t.gateway == nil {
		return false
	}
	ctx := context.Background()
	_, ok, err := s.t.gateway.FollowedAt(ctx, username)
	if err != nil {
		slog.WarnContext(ctx, "gateway follower check failed; treating as non-follower",
			"username", username, "err", err)
		return false
	}
	return ok
}

// refreshSubscribers refreshes the cached subscriber tier map from the
// gateway. Driven at startup and by the 5-minute cron. A gateway error keeps
// the prior cached map.
func (t *Tripbot) refreshSubscribers(ctx context.Context) {
	if t.gateway == nil {
		return
	}
	subs, err := t.gateway.Subscribers(ctx)
	if err != nil {
		slog.WarnContext(ctx, "gateway subscribers refresh failed; keeping cached list", "err", err)
		return
	}
	mytwitch.SetSubscribers(subs)
}

// refreshFollowerCount refreshes the follower-count gauge from the gateway.
func (t *Tripbot) refreshFollowerCount(ctx context.Context) {
	if t.gateway == nil {
		return
	}
	total, err := t.gateway.Followers(ctx)
	if err != nil {
		slog.WarnContext(ctx, "gateway follower-count refresh failed", "err", err)
		return
	}
	instrumentation.TwitchAudience.SetFollowers(int64(total))
}

// followerDiffInterval is how often the follower diff reads the full list. An
// unfollow's time is only known to within one interval; six hours keeps that
// useful at a few dozen upstream calls a day. The job also starts immediately,
// since a deploy restarts the scheduler more often than the interval elapses.
const followerDiffInterval = 6 * time.Hour

// diffFollowers records who unfollowed since the last reading. Facebook,
// Instagram and TikTok publish no follower list, so only Twitch and YouTube
// schedule it.
func (t *Tripbot) diffFollowers(ctx context.Context, l followers.Lister) {
	if err := followers.Diff(ctx, t.cfg, l); err != nil {
		if errors.Is(err, gateway.ErrUpstreamUnavailable) {
			slog.WarnContext(ctx, "follower diff skipped: upstream unavailable", "err", err)
			return
		}
		slog.ErrorContext(ctx, "follower diff failed", "err", err)
	}
}

// audienceGateway is the client the viewer count is read through: the gateway
// of this instance's own platform, which off Twitch is not t.gateway (that one
// is the Helix caller, wired by TWITCH_API_URL alone). Nil when the platform's
// gateway URL is unset.
func (t *Tripbot) audienceGateway() *gateway.Client {
	t.audienceGatewayOnce.Do(func() {
		if t.audienceGW = t.gateway; t.audienceGW == nil {
			if url := t.gatewayPlatform().apiURL; url != "" {
				t.audienceGW = gateway.New(url)
			}
		}
	})
	return t.audienceGW
}

// setAudience / audience hold the last concurrent-viewer reading. They live on
// Tripbot rather than the source because gatewayChatterSource is a value type
// with no room for mutable state.
func (t *Tripbot) setAudience(a viewstats.Audience) {
	t.audienceMu.Lock()
	t.lastAudience = a
	t.audienceMu.Unlock()
}

func (t *Tripbot) audience() viewstats.Audience {
	t.audienceMu.Lock()
	defer t.audienceMu.Unlock()
	return t.lastAudience
}
