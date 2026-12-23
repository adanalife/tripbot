package chatbot

import (
	"context"
	"log/slog"
	"time"

	"github.com/adanalife/tripbot/pkg/gateway"
)

// Twitch is the Twitch Helix surface the chatbot needs: follow lookups
// (followageCmd) and a new follower's public profile. It grows as admin-panel
// Helix features land (ban/timeout, send-as-broadcaster).
//
// The Helix API is owned by the platform-gateway (gateway-twitch); this seam is
// the HTTP client that reaches it, so command code never names a transport.
type Twitch interface {
	FollowedAt(username string) (time.Time, bool)
	Profile(username string) (gateway.UserProfile, bool)
}

// newTwitch wires the production Twitch adapter — the platform-gateway HTTP
// client, the single Helix caller. A non-Twitch instance
// (PLATFORM=youtube) has no TWITCH_API_URL and thus no Twitch Helix surface, so
// it gets a fail-closed no-op adapter.
func newTwitch(a *App) Twitch {
	if a.Cfg.TwitchAPIURL == "" {
		return noTwitch{}
	}
	return newGatewayTwitch(a.Cfg.TwitchAPIURL)
}

// noTwitch is the fail-closed adapter for instances with no gateway wired (a
// non-Twitch bot). Every lookup reports "unknown", matching the gateway
// adapter's fail-closed posture.
type noTwitch struct{}

func (noTwitch) FollowedAt(string) (time.Time, bool) { return time.Time{}, false }

func (noTwitch) Profile(string) (gateway.UserProfile, bool) { return gateway.UserProfile{}, false }

// gatewayTwitch is the HTTP adapter — it reaches the platform-gateway
// gateway-twitch instance via the shared pkg/gateway client. It satisfies the
// Twitch interface, so command code never names a transport.
type gatewayTwitch struct {
	client *gateway.Client
}

func newGatewayTwitch(baseURL string) gatewayTwitch {
	return gatewayTwitch{client: gateway.New(baseURL)}
}

// FollowedAt asks the gateway when username followed the channel. It fails
// closed (ok=false) on any transport, decode, or non-2xx error, so gateway
// trouble degrades a follow check rather than blocking the command. The
// gateway's "not a follower" answer (a clean 404) comes back as ok=false with
// no error and is not logged.
func (g gatewayTwitch) FollowedAt(username string) (time.Time, bool) {
	when, ok, err := g.client.FollowedAt(context.Background(), username)
	if err != nil {
		slog.Warn("gateway FollowedAt failed", "username", username, "err", err)
		return time.Time{}, false
	}
	return when, ok
}

// profileTimeout bounds a profile read. The profile only decorates an event
// that is worth sending without it, so a slow gateway must not hold it long.
const profileTimeout = 3 * time.Second

// Profile asks the gateway who username is. It fails closed (ok=false) on any
// error, including the 404 of a gateway with no profile route.
func (g gatewayTwitch) Profile(username string) (gateway.UserProfile, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), profileTimeout)
	defer cancel()
	p, err := g.client.UserProfile(ctx, username)
	if err != nil {
		slog.Warn("gateway UserProfile failed", "username", username, "err", err)
		return gateway.UserProfile{}, false
	}
	return p, true
}
