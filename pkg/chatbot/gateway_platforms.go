package chatbot

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/gateway"
	"github.com/adanalife/tripbot/pkg/geo"
	"github.com/adanalife/tripbot/pkg/instrumentation"
)

// Every platform reaches chat through its platform-gateway, and they split two
// ways on outbound:
//
//   - twitch, youtube, facebook — the gateway can post, so Say goes out through
//     its SendChat. The gateway owns the credential and resolves the target
//     itself (Twitch's IRC connection, YouTube's active live chat, Facebook's
//     live video), so tripbot holds no platform token and binds no chat ID.
//   - tiktok, instagram — the platform has no way to post. TikTok's webcast
//     protocol is observe-only, and Instagram's Graph API can read live
//     comments but not create them. Say drops the message; viewers see
//     command effects through playout/onscreens and command answers on the
//     reply overlay, and consoleMirror keeps every send visible in the admin
//     console.
//
// Inbound is uniform across all of them — NewGatewayChatPoller against the same
// gateway — so it lives in gateway_chat.go rather than here.

// gatewayChat is the outbound ChatClient for a platform whose gateway can post.
// platform names it in log lines. Implements the provider-neutral ChatClient
// seam.
type gatewayChat struct {
	client   *gateway.Client
	platform string

	// identity selects which of the platform's credentials speaks. Empty lets
	// the gateway pick its default, which is what the single-identity platforms
	// want; Twitch has both a bot and a broadcaster identity, so it names one.
	identity string

	// keepActions leaves a leading "/me " in place for Twitch, where the
	// gateway passes it through to Helix verbatim so it can read as an action.
	// Everywhere else it would post as literal text, so it's stripped.
	keepActions bool
}

func (g gatewayChat) Say(msg string) { g.send(msg, "") }

func (g gatewayChat) Reply(parentID, msg string) { g.send(msg, parentID) }

func (g gatewayChat) send(msg, parentID string) {
	if !g.keepActions {
		msg = strings.TrimPrefix(msg, "/me ")
	}
	err := g.client.SendChatReply(context.Background(), g.identity, msg, parentID)
	var limited *gateway.RateLimitedError
	if errors.As(err, &limited) {
		// The platform's budget is spent: wait out the refill and send once
		// more. The caller is the send queue's one goroutine, so the wait
		// holds every later line too, none of which could go out sooner.
		time.Sleep(min(max(limited.RetryAfter, time.Second), sendWindow))
		err = g.client.SendChatReply(context.Background(), g.identity, msg, parentID)
	}
	result := sendResult(err)
	instrumentation.ChatSends.Inc(g.platform, result)
	switch result {
	case "ok":
	case "skipped", "throttled":
		// The platform had nowhere to post or declined to answer — a state of
		// the channel, not a defect here. The rotating chatter and the timed
		// jobs Say on a schedule regardless of whether anything is live, so on
		// a platform whose chat only exists on a live broadcast (Facebook, where
		// a comment belongs to the video) every offline hour lands here. Warn,
		// not error: error forwards each one to Sentry, and there is nothing to
		// fix in response.
		slog.Warn(g.platform+" gateway chat send skipped", "err", err, "text", msg)
	default:
		slog.Error(g.platform+" gateway chat send failed", "err", err, "text", msg)
	}
}

// sendResult names how a send ended, as tripbot_chat_sends_total's result
// label: ok for a line the gateway took, skipped where the platform had
// nowhere to post it, throttled for one still rate-limited after its retry,
// failed for everything else.
func sendResult(err error) string {
	var limited *gateway.RateLimitedError
	switch {
	case err == nil:
		return "ok"
	case errors.As(err, &limited):
		// Before skipped: a RateLimitedError unwraps to ErrUpstreamUnavailable.
		return "throttled"
	case errors.Is(err, gateway.ErrNoBroadcast), errors.Is(err, gateway.ErrUpstreamUnavailable):
		return "skipped"
	default:
		return "failed"
	}
}

// noOutboundChat is the ChatClient for a platform tripbot can read but not
// write. Say drops with a debug line; App.Reply puts command answers on the
// reply overlay instead (repliesOnScreen).
type noOutboundChat struct {
	platform string
}

func (c noOutboundChat) Say(msg string) {
	slog.Debug(c.platform+" has no chat send; dropped", "text", msg)
}

func (c noOutboundChat) Reply(_, msg string) { c.Say(msg) }

// connectViaGateway installs inner as the App's outbound chat client behind the
// console mirror and warms the process-wide geocoder. There is no connection to
// fail: the gateway holds the credential, and inbound runs as a separate poller.
//
// A sendLimit above zero puts a sendQueue in front, pacing sends to that many
// per sendWindow. The queue sits outside the mirror, so the console and the chat
// log show a line when it is sent and never show one that was shed.
func (a *App) connectViaGateway(inner ChatClient, sendLimit int) {
	Uptime = time.Now()

	geo.SetDefault(geo.New(a.Cfg.GoogleMapsAPIKey))

	mirror := consoleMirror{
		inner:       inner,
		env:         a.Cfg.Environment,
		channel:     a.Cfg.ChannelName,
		platform:    a.Cfg.Platform,
		botUsername: a.Cfg.BotUsername,
		stamp:       a.stampAiring,
		record:      func(line eventbus.ChatMessage) { a.recordChat(context.Background(), line) },
	}
	a.Chat = mirror
	if sendLimit > 0 {
		q := newSendQueue(mirror, a.Cfg.Platform, sendLimit)
		go q.run(context.Background())
		a.Chat = q
	}
}

// ConnectTwitchViaGateway wires a twitch instance (TWITCH_API_URL set). Both
// directions flow through gateway-twitch, which terminates the channel's IRC
// connection: outbound sends as the bot identity over that same connection, and
// inbound arrives on the shared cursored poll.
//
// The bot identity is named explicitly because Twitch is the one platform with
// two credentials — the gateway's default is the broadcaster, which is who the
// console's send-as-broadcaster path wants, not who the bot speaks as.
func (a *App) ConnectTwitchViaGateway() {
	a.connectViaGateway(gatewayChat{
		client:      gateway.New(a.Cfg.TwitchAPIURL),
		platform:    platformTwitch,
		identity:    gateway.IdentityBot,
		keepActions: true,
	}, twitchSendLimit)
}

// ConnectYouTubeViaGateway wires a youtube instance (YOUTUBE_API_URL set).
// Both directions flow through gateway-youtube.
func (a *App) ConnectYouTubeViaGateway() {
	a.connectViaGateway(gatewayChat{
		client:   gateway.New(a.Cfg.YouTubeAPIURL),
		platform: platformYouTube,
	}, defaultSendLimit)
}

// ConnectFacebookViaGateway wires a facebook instance (FACEBOOK_API_URL set).
// Both directions flow through gateway-facebook; outbound lands as a Page
// comment on the live video.
func (a *App) ConnectFacebookViaGateway() {
	a.connectViaGateway(gatewayChat{
		client:   gateway.New(a.Cfg.FacebookAPIURL),
		platform: platformFacebook,
	}, defaultSendLimit)
}

// ConnectTikTokViaGateway wires a tiktok instance (TIKTOK_API_URL set).
// Inbound only — TikTok has no chat-post API.
func (a *App) ConnectTikTokViaGateway() {
	a.repliesOnScreen = true
	a.connectViaGateway(noOutboundChat{platform: platformTikTok}, 0)
}

// ConnectInstagramViaGateway wires an instagram instance (INSTAGRAM_API_URL
// set). Inbound only — the Graph API cannot create live comments.
func (a *App) ConnectInstagramViaGateway() {
	a.repliesOnScreen = true
	a.connectViaGateway(noOutboundChat{platform: platformInstagram}, 0)
}
