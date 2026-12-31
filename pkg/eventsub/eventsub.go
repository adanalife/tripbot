// Package eventsub bootstraps the Twitch EventSub WebSocket client and
// dispatches typed events to caller-provided handlers.
//
// EventSub creates Twitch-side subscriptions authorized against the
// broadcaster identity; this package consumes the broadcaster's
// user-access-token + Twitch user ID and wraps
// github.com/joeyak/go-twitch-eventsub/v3.
//
// Lifecycle: Run blocks until the context is canceled or the WebSocket
// session terminates fatally. The library handles session_reconnect
// frames transparently, but an outright socket close returns an error —
// so Run is one connection attempt, and the caller owns redialing it
// (cmd/tripbot runs it in a goroutine that loops with a delay).
//
// ErrUnauthorized is the exception the caller must honor: it means Twitch
// refused every subscription, so the session is worthless and the caller should
// pause for a fresh token before redialing.
//
// Subscriptions are created in the OnWelcome callback (per Twitch's
// protocol — you can't subscribe until you have a session ID). If a
// subscribe call fails the error is logged and Run continues; partial
// subscription state is more useful than none.
package eventsub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adanalife/tripbot/pkg/instrumentation"
	twitch "github.com/joeyak/go-twitch-eventsub/v3"
)

// ErrUnauthorized reports that Twitch rejected the broadcaster token when
// creating subscriptions — a rotated credential and a revoked one look
// identical from here. Callers must redial more slowly than usual on it rather
// than at the socket-drop cadence: Twitch hangs up on a subscription-less
// session after ~10s, so redialing at that period buys nothing but request
// volume until a newer token is available to read.
var ErrUnauthorized = errors.New("eventsub: broadcaster token unauthorized")

// The status line Twitch returns for a rejected token, as the library renders it
// into the error message ("401 Unauthorized").
var unauthorizedStatus = strconv.Itoa(http.StatusUnauthorized) + " " + http.StatusText(http.StatusUnauthorized)

// The status line Twitch returns for a token whose grant lacks the event type's
// scope ("403 Forbidden").
var forbiddenStatus = strconv.Itoa(http.StatusForbidden) + " " + http.StatusText(http.StatusForbidden)

// Handlers carries the per-event callbacks the caller wants registered.
// All fields optional — leave a callback nil to skip subscribing to
// that event entirely (no Twitch-side subscription is created either).
type Handlers struct {
	OnFollow      func(username string)
	OnSubscribe   func(username string, isGift bool, tier string)
	OnUnsubscribe func(username string, isGift bool, tier string)
	// OnGift fires on channel.subscription.gift — the gifter's event, carrying
	// how many subs they gave (count) and whether the gift was anonymous (in
	// which case gifter is empty). Distinct from the per-recipient
	// channel.subscribe events (is_gift=true) that also fire.
	OnGift func(gifter string, count int, tier string, isAnonymous bool)
	// OnResub fires on channel.subscription.message — a resubscription the
	// viewer chose to share, carrying their cumulative + streak month counts
	// and the message they typed. channel.subscribe does not fire for resubs,
	// so this is the only signal for a continued subscription.
	OnResub func(username string, cumulativeMonths, streakMonths int, tier, message string)
	// OnRaid fires on channel.raid — another channel raiding this one,
	// carrying the raiding broadcaster's name and the party size.
	OnRaid func(from string, viewers int)
	// OnCheer fires on channel.cheer — a viewer cheering bits, carrying how
	// many and whether the cheer was anonymous (in which case username is
	// empty).
	OnCheer func(username string, bits int, isAnonymous bool)
	// OnWatchStreak fires on a channel.chat.notification whose notice_type is
	// watch_streak — a viewer sharing that they have watched streak
	// consecutive broadcasts, with whatever the notice carried as message
	// text. Every other notice type on that subscription is dropped: the
	// subscriptions above already deliver the subs, gifts and raids.
	OnWatchStreak func(username string, streak int, message string)
	// OnMissingScopes receives the scopes the broadcaster grant lacks after
	// every subscribe round: the scopes of the event types Twitch refused with
	// 403, sorted, or empty when nothing was refused, so a later clean round
	// clears an earlier report.
	OnMissingScopes func(scopes []string)
}

// requiredScope names the authorization scope each event type needs on the
// broadcaster's token. channel.raid needs none beyond a valid token.
var requiredScope = map[twitch.EventSubscription]string{
	twitch.SubChannelFollow:              "moderator:read:followers",
	twitch.SubChannelSubscribe:           "channel:read:subscriptions",
	twitch.SubChannelSubscriptionEnd:     "channel:read:subscriptions",
	twitch.SubChannelSubscriptionGift:    "channel:read:subscriptions",
	twitch.SubChannelSubscriptionMessage: "channel:read:subscriptions",
	twitch.SubChannelCheer:               "bits:read",
	twitch.SubChannelChatNotification:    "user:read:chat",
}

// Config is the static input Run needs to subscribe. ClientID matches
// the Twitch app's client ID; BroadcasterToken is the broadcaster's
// user-access-token (no "oauth:" prefix); BroadcasterUserID is the
// numeric Twitch user ID — used for both broadcaster_user_id and
// moderator_user_id conditions on channel.follow v2.
type Config struct {
	ClientID          string
	BroadcasterToken  string
	BroadcasterUserID string

	// wsURL and subscribeURL override the Twitch WebSocket and Helix
	// subscription endpoints; empty means Twitch's. Tests point them at
	// httptest servers.
	wsURL        string
	subscribeURL string
	// subscribeTimeout bounds one Helix subscribe call; zero means
	// defaultSubscribeTimeout. Tests shorten it.
	subscribeTimeout time.Duration
}

// defaultSubscribeTimeout bounds each subscribe POST. The library sends it on
// http.DefaultClient, which has no timeout of its own, and Run waits for the
// subscribe round to finish before it returns, so a POST stuck on a half-open
// connection would otherwise hold Run past the socket closing and stop the
// caller from redialing.
const defaultSubscribeTimeout = 10 * time.Second

// Run dials the EventSub WebSocket, subscribes to the events for which
// Handlers has non-nil callbacks, and blocks until ctx is canceled or
// the connection terminates. Returns nil on graceful ctx-driven
// shutdown; an error on connection failure or fatal protocol error.
func Run(ctx context.Context, cfg Config, h Handlers) error {
	if cfg.ClientID == "" || cfg.BroadcasterToken == "" || cfg.BroadcasterUserID == "" {
		return errors.New("eventsub: Config requires ClientID, BroadcasterToken, and BroadcasterUserID")
	}

	client := twitch.NewClient()
	if cfg.wsURL != "" {
		client = twitch.NewClientWithUrl(cfg.wsURL)
	}

	client.OnError(func(err error) {
		slog.ErrorContext(ctx, "eventsub client error", "err", err)
	})

	client.OnRevoke(func(msg twitch.RevokeMessage) {
		slog.WarnContext(ctx, "eventsub subscription revoked by twitch — re-bootstrap broadcaster",
			"type", msg.Payload.Subscription.Type, "status", msg.Payload.Subscription.Status)
	})

	// Log every notification we receive, regardless of whether a typed
	// handler above is registered for it. Cheap observability: shows in Loki
	// what's actually firing in prod (and, by its absence, what isn't) so the
	// per-event chat-shout treatment can be designed from real data later. The
	// raw event JSON goes in the body, not a label — `type` is the only
	// (low-cardinality) key worth filtering on.
	client.OnRawEvent(func(event string, metadata twitch.MessageMetadata, subscription twitch.PayloadSubscription) {
		slog.InfoContext(ctx, "eventsub event",
			"type", string(subscription.Type),
			"message_id", metadata.MessageID,
			"payload", event,
		)
		// Dispatched from the raw payload: the library's typed chat
		// notification has no watch_streak field.
		if h.OnWatchStreak != nil && subscription.Type == twitch.SubChannelChatNotification {
			if user, streak, message, ok := watchStreak(event); ok {
				h.OnWatchStreak(user, streak, message)
			}
		}
	})

	if h.OnFollow != nil {
		client.OnEventChannelFollow(func(e twitch.EventChannelFollow) {
			h.OnFollow(e.UserName)
		})
	}
	if h.OnSubscribe != nil {
		client.OnEventChannelSubscribe(func(e twitch.EventChannelSubscribe) {
			h.OnSubscribe(e.UserName, e.IsGift, e.Tier)
		})
	}
	if h.OnUnsubscribe != nil {
		client.OnEventChannelSubscriptionEnd(func(e twitch.EventChannelSubscriptionEnd) {
			h.OnUnsubscribe(e.UserName, e.IsGift, e.Tier)
		})
	}
	if h.OnGift != nil {
		client.OnEventChannelSubscriptionGift(func(e twitch.EventChannelSubscriptionGift) {
			h.OnGift(e.UserName, e.Total, e.Tier, e.IsAnonymous)
		})
	}
	if h.OnResub != nil {
		client.OnEventChannelSubscriptionMessage(func(e twitch.EventChannelSubscriptionMessage) {
			h.OnResub(e.UserName, e.CumulativeMonths, e.StreakMonths, e.Tier, e.Message.Text)
		})
	}
	if h.OnRaid != nil {
		client.OnEventChannelRaid(func(e twitch.EventChannelRaid) {
			h.OnRaid(e.FromBroadcasterUserName, e.Viewers)
		})
	}
	if h.OnCheer != nil {
		client.OnEventChannelCheer(func(e twitch.EventChannelCheer) {
			h.OnCheer(e.UserName, e.Bits, e.IsAnonymous)
		})
	}

	// The library runs OnWelcome on a goroutine of its own, so the socket can
	// close — or ctx be canceled — while a subscribe round is still running.
	// round serializes the two: the callback holds it for the whole round, and
	// Run takes it after ConnectWithContext returns, so the counts it reads are
	// a finished round's and a round still pending skips itself (ended) rather
	// than publishing a gauge for a session that is already gone.
	var (
		round                           sync.Mutex
		ended                           bool
		attempted, denied, unauthorized int32
	)

	client.OnWelcome(func(msg twitch.WelcomeMessage) {
		round.Lock()
		defer round.Unlock()
		if ended {
			return
		}
		// OnWelcome fires once per Run: on a session_reconnect frame the library
		// takes the new session's welcome itself and the subscriptions carry
		// over. The counts still start from zero here, so a round only ever
		// reports itself.
		attempted, denied, unauthorized = 0, 0, 0
		var missing []string

		sid := msg.Payload.Session.ID
		slog.InfoContext(ctx, "eventsub welcome received; subscribing", "session_id", sid)

		sub := func(ev twitch.EventSubscription, cond map[string]string) {
			attempted++
			switch subscribe(ctx, cfg, sid, ev, cond) {
			case refusedToken:
				denied++
				unauthorized++
			case refusedScope:
				denied++
				if scope := requiredScope[ev]; scope != "" && !slices.Contains(missing, scope) {
					missing = append(missing, scope)
				}
			}
		}

		if h.OnFollow != nil {
			sub(twitch.SubChannelFollow, map[string]string{
				// channel.follow v2 requires both — moderator is the
				// identity reading the follow data; broadcaster is the
				// channel being followed. Same user in our case.
				"broadcaster_user_id": cfg.BroadcasterUserID,
				"moderator_user_id":   cfg.BroadcasterUserID,
			})
		}
		if h.OnSubscribe != nil {
			sub(twitch.SubChannelSubscribe, map[string]string{
				"broadcaster_user_id": cfg.BroadcasterUserID,
			})
		}
		if h.OnUnsubscribe != nil {
			sub(twitch.SubChannelSubscriptionEnd, map[string]string{
				"broadcaster_user_id": cfg.BroadcasterUserID,
			})
		}
		if h.OnGift != nil {
			sub(twitch.SubChannelSubscriptionGift, map[string]string{
				"broadcaster_user_id": cfg.BroadcasterUserID,
			})
		}
		if h.OnResub != nil {
			sub(twitch.SubChannelSubscriptionMessage, map[string]string{
				"broadcaster_user_id": cfg.BroadcasterUserID,
			})
		}
		if h.OnRaid != nil {
			sub(twitch.SubChannelRaid, map[string]string{
				// channel.raid conditions on the raid's direction rather than
				// a broadcaster: to_ scopes it to raids landing on this
				// channel. It's the one subscription here that needs no auth
				// scope beyond a valid token.
				"to_broadcaster_user_id": cfg.BroadcasterUserID,
			})
		}
		if h.OnCheer != nil {
			sub(twitch.SubChannelCheer, map[string]string{
				"broadcaster_user_id": cfg.BroadcasterUserID,
			})
		}
		if h.OnWatchStreak != nil {
			sub(twitch.SubChannelChatNotification, map[string]string{
				// user_id is whose eyes chat is read through, and must be
				// the token's own user: the broadcaster.
				"broadcaster_user_id": cfg.BroadcasterUserID,
				"user_id":             cfg.BroadcasterUserID,
			})
		}

		held := attempted - denied
		slog.InfoContext(ctx, "eventsub subscribe round complete", "held", held, "denied", denied)
		instrumentation.EventSubSubscriptions.Set(int(held), int(denied))
		instrumentation.EventSubSubscriptions.SetSession(held > 0)
		if h.OnMissingScopes != nil {
			slices.Sort(missing)
			h.OnMissingScopes(missing)
		}
	})

	err := client.ConnectWithContext(ctx)
	round.Lock()
	defer round.Unlock()
	ended = true
	// The session is gone whatever ended it, so nothing is arriving until the
	// caller redials. denied stays as the round recorded it — see the gauge's doc.
	instrumentation.EventSubSubscriptions.Set(0, int(denied))
	instrumentation.EventSubSubscriptions.SetSession(false)
	// A canceled ctx is shutdown, whichever of the library's goroutines noticed
	// it first — one reports nil, another "use of closed network connection".
	if ctx.Err() != nil {
		return nil
	}
	// A wholly rejected token outranks whatever closed the socket: Twitch hangs
	// up on a subscription-less session (close code 4003), so the connection
	// error here is a symptom and redialing would just repeat it.
	if tokenRejected(attempted, unauthorized) {
		return fmt.Errorf("%w (connection ended: %v)", ErrUnauthorized, err)
	}
	// The library reports a normal close (1000) outside a reconnect as no
	// error, but the session is just as gone: the caller reads nil as a clean
	// shutdown and would stop redialing.
	if err == nil {
		return errors.New("eventsub: socket closed")
	}
	return err
}

// tokenRejected reports whether a subscribe round failed entirely on a refused
// token. Requiring *every* attempt to have been a 401 keeps the
// partial-subscription behavior this package documents: a token missing one
// event type's scope (a 403) still gets the others, and the caller keeps
// redialing so a later socket drop recovers. Only a token that buys nothing is
// worth giving up on.
func tokenRejected(attempted, unauthorized int32) bool {
	return attempted > 0 && unauthorized == attempted
}

// subscribeResult is how Twitch answered one subscribe call.
type subscribeResult int

const (
	subscribed subscribeResult = iota
	// failed is any error that says nothing about the grant: a transport
	// failure, a malformed request.
	failed
	// refusedToken is a 401: Twitch rejected the token itself.
	refusedToken
	// refusedScope is a 403: the token is valid but its grant lacks the event
	// type's scope. A refresh keeps the original grant's scopes, so only a
	// re-consent clears it.
	refusedScope
)

// subscribe creates a single Twitch-side subscription. A failure is logged but
// doesn't abort Run — losing one event type is better than losing all of them.
func subscribe(ctx context.Context, cfg Config, sessionID string, ev twitch.EventSubscription, cond map[string]string) subscribeResult {
	req := twitch.SubscribeRequest{
		SessionID:   sessionID,
		ClientID:    cfg.ClientID,
		AccessToken: cfg.BroadcasterToken,
		Event:       ev,
		Condition:   cond,
	}
	timeout := cfg.subscribeTimeout
	if timeout <= 0 {
		timeout = defaultSubscribeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var err error
	if cfg.subscribeURL != "" {
		_, err = twitch.SubscribeEventUrlWithContext(ctx, req, cfg.subscribeURL)
	} else {
		_, err = twitch.SubscribeEventWithContext(ctx, req)
	}
	if err != nil {
		slog.ErrorContext(ctx, "eventsub subscribe failed", "err", fmt.Errorf("event %s: %w", ev, err))
		switch {
		case isUnauthorized(err):
			return refusedToken
		case isForbidden(err):
			return refusedScope
		}
		return failed
	}
	slog.InfoContext(ctx, "eventsub subscribed", "event", string(ev))
	return subscribed
}

// isUnauthorized reports whether Twitch rejected the token on a subscribe call.
// Matched on the message text because the library formats the HTTP status line
// into it (`could not subscribe to event: 401 Unauthorized: {...}`) rather than
// exposing a typed error or the status code.
func isUnauthorized(err error) bool {
	return err != nil && strings.Contains(err.Error(), unauthorizedStatus)
}

// isForbidden reports whether Twitch refused a subscribe call for a missing
// scope, matched on the status line for the same reason isUnauthorized is.
func isForbidden(err error) bool {
	return err != nil && strings.Contains(err.Error(), forbiddenStatus)
}

// watchStreak reads a channel.chat.notification event and reports the chatter,
// their streak and the notice's message text when it is a watch_streak notice
// that names both a chatter and a streak.
func watchStreak(event string) (username string, streak int, message string, ok bool) {
	var e struct {
		NoticeType  string `json:"notice_type"`
		ChatterName string `json:"chatter_user_name"`
		Message     struct {
			Text string `json:"text"`
		} `json:"message"`
		WatchStreak *struct {
			StreakCount int `json:"streak_count"`
		} `json:"watch_streak"`
	}
	if err := json.Unmarshal([]byte(event), &e); err != nil {
		return "", 0, "", false
	}
	if e.NoticeType != "watch_streak" || e.WatchStreak == nil || e.ChatterName == "" || e.WatchStreak.StreakCount <= 0 {
		return "", 0, "", false
	}
	return e.ChatterName, e.WatchStreak.StreakCount, e.Message.Text, true
}
