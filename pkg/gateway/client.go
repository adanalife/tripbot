// Package gateway is tripbot's HTTP client for the platform-gateway
// (gateway-twitch / gateway-youtube) — the per-platform API service that owns
// the Helix / YouTube-Data-API call surface. tripbot reaches it instead of
// calling the platform API in-process, so the gateway can become the single
// token holder (the Secrets-Manager token-move prerequisite).
//
// The client is a thin, stateless request/response wrapper over the gateway's
// v1 JSON endpoints. It holds no platform-specific knowledge and triggers no
// init-time side effects, so any binary or package may import it without
// inheriting config/DB startup. Callers decide their own
// fail-open/fail-closed posture from the returned error.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/instrumentation"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// defaultTimeout bounds every gateway call. The gateway is an in-cluster
// neighbor, but it proxies the platform call synchronously and some platform
// writes are genuinely slow — facebook comment creation regularly takes
// 3.5–5s+, which a 5s bound turned into spurious context-canceled 502s for
// sends Graph had already accepted (a double-post hazard should sends ever
// retry). 15s covers the slow-write tail while still unwedging callers (a
// chat command, the watchdog tick, the chat-send path) from a hung gateway.
const defaultTimeout = 15 * time.Second

// Chat identities accepted by SendChat, matching the gateway's
// provider.Identity values. The empty string lets the gateway pick its default.
const (
	IdentityBot         = "bot"
	IdentityBroadcaster = "broadcaster"
)

// ErrNoBroadcast and ErrUpstreamUnavailable are the two gateway replies that
// report a platform state rather than a fault, so a caller can decline to treat
// them as defects. Both are ordinary conditions on a channel that isn't live or
// a platform that is throttling; the gateway itself keeps them off Sentry, and a
// caller that logs them at error level puts them straight back on.
//
//   - ErrNoBroadcast (409) — the call needed a live broadcast and there is
//     none. A definite negative answer: there is nowhere to post right now.
//   - ErrUpstreamUnavailable (503, or 429 when the platform's rate limit is
//     spent) — the platform refused the call rather than
//     answering it. The answer is unknown, not negative, so it must not be read
//     as "no"; retrying is the recovery.
//
// Any other non-2xx stays an unclassified error, which is what a genuine
// gateway or platform failure (502) should look like.
var (
	ErrNoBroadcast         = errors.New("no active broadcast")
	ErrUpstreamUnavailable = errors.New("upstream platform unavailable")
)

// RateLimitedError is the 429 form of ErrUpstreamUnavailable from a chat send:
// the platform's budget is spent and refills after RetryAfter, the gateway's
// Retry-After (zero when it named none).
type RateLimitedError struct {
	RetryAfter time.Duration
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("gateway send-chat: rate limited, retry after %s", e.RetryAfter)
}

func (e *RateLimitedError) Unwrap() error { return ErrUpstreamUnavailable }

// statusErr classifies a non-2xx gateway response for op, wrapping the sentinel
// for the states callers are expected to tolerate.
func statusErr(op string, status int) error {
	switch status {
	case http.StatusConflict:
		return fmt.Errorf("gateway %s: %w", op, ErrNoBroadcast)
	case http.StatusServiceUnavailable, http.StatusTooManyRequests:
		return fmt.Errorf("gateway %s: %w", op, ErrUpstreamUnavailable)
	}
	return fmt.Errorf("gateway %s: unexpected status %d", op, status)
}

// Client talks to one platform-gateway instance over its v1 JSON API.
type Client struct {
	baseURL string
	http    *http.Client
}

// New builds a Client for the gateway reachable at baseURL (e.g.
// http://gateway-twitch:8080). A trailing slash is tolerated.
//
// The transport is otelhttp-wrapped so every call starts a client span and
// injects the W3C traceparent header (via the global propagator that
// telemetry.Init installs). The gateway's otelhttp handler extracts it, making
// its server span a child of this one — so a chat command and the Helix call it
// triggers form a single cross-service trace. With tracing disabled the
// propagator is a no-op, so this is inert.
func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http: &http.Client{
			Timeout:   defaultTimeout,
			Transport: otelhttp.NewTransport(http.DefaultTransport),
		},
	}
}

// BaseURL returns the normalized gateway base URL (trailing slash trimmed).
func (c *Client) BaseURL() string { return c.baseURL }

// FollowedAt asks when login followed the channel (GET /v1/followed-at/{login}).
// A returned ok=false with a nil error is the gateway's 404 "not a follower"
// answer — an expected result, not a failure. A non-nil error means the call
// itself failed (transport, decode, or upstream non-2xx); callers choose how to
// degrade.
func (c *Client) FollowedAt(ctx context.Context, login string) (time.Time, bool, error) {
	resp, err := c.get(ctx, "/v1/followed-at/"+url.PathEscape(login))
	if err != nil {
		return time.Time{}, false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var body struct {
			FollowedAt time.Time `json:"followed_at"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return time.Time{}, false, fmt.Errorf("gateway followed-at decode: %w", err)
		}
		return body.FollowedAt, true, nil
	case http.StatusNotFound:
		return time.Time{}, false, nil // not a follower — expected
	default:
		return time.Time{}, false, fmt.Errorf("gateway followed-at: unexpected status %d", resp.StatusCode)
	}
}

// IsLive reports whether login is currently streaming (GET /v1/live/{login}).
func (c *Client) IsLive(ctx context.Context, login string) (bool, error) {
	resp, err := c.get(ctx, "/v1/live/"+url.PathEscape(login))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("gateway live: unexpected status %d", resp.StatusCode)
	}
	var body struct {
		Live bool `json:"live"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, fmt.Errorf("gateway live decode: %w", err)
	}
	return body.Live, nil
}

// UserID resolves login to the platform's internal user/channel ID
// (GET /v1/users/{login}). It's the gateway-routed replacement for the
// in-process getChannelID side effect that EventSub's BroadcasterUserID needs —
// once Helix calls route through the gateway, nothing else populates the ID.
func (c *Client) UserID(ctx context.Context, login string) (string, error) {
	var body struct {
		ID string `json:"id"`
	}
	if err := c.getJSON(ctx, "/v1/users/"+url.PathEscape(login), &body); err != nil {
		return "", err
	}
	if body.ID == "" {
		return "", fmt.Errorf("gateway users/%s: empty id", login)
	}
	return body.ID, nil
}

// SendChat posts text to the channel's chat as identity ("bot" / "broadcaster";
// "" lets the gateway pick its default) via POST /v1/chat.
func (c *Client) SendChat(ctx context.Context, identity, text string) error {
	return c.sendChat(ctx, identity, text, "")
}

// SendChatReply is SendChat threaded under parentID, the MessageID of an
// inbound line. The gateway threads it where the platform can (Twitch) and
// sends it plain where it can't (YouTube), so the reply always goes out.
func (c *Client) SendChatReply(ctx context.Context, identity, text, parentID string) error {
	return c.sendChat(ctx, identity, text, parentID)
}

func (c *Client) sendChat(ctx context.Context, identity, text, parentID string) error {
	body := map[string]string{"identity": identity, "text": text}
	if parentID != "" {
		body["reply_to"] = parentID
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("gateway send-chat encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gateway send-chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		instrumentation.GatewayConnection.Set(false)
		return fmt.Errorf("gateway send-chat: %w", err)
	}
	instrumentation.GatewayConnection.Set(true)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return &RateLimitedError{RetryAfter: time.Duration(max(secs, 0)) * time.Second}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusErr("send-chat", resp.StatusCode)
	}
	return nil
}

// Chatters returns the channel's current chatter logins and the authoritative
// total (GET /v1/chatters). The gateway walks the platform's pagination, so
// logins is the whole set and callers can treat an absent login as absent —
// which is what pkg/users does when it logs a session out.
func (c *Client) Chatters(ctx context.Context) (count int, logins []string, err error) {
	var body struct {
		Count    int      `json:"count"`
		Chatters []string `json:"chatters"`
	}
	if err := c.getJSON(ctx, "/v1/chatters", &body); err != nil {
		return 0, nil, err
	}
	return body.Count, body.Chatters, nil
}

// Audience is the channel's live-audience snapshot: how many people are
// watching, and whether anything is broadcasting at all. Reported is false
// when no number was available — a platform that publishes none, a gateway
// too old to serve /v1/viewers, or a failed call — which callers must not
// flatten to a count of zero.
//
// StartedAt is when the running broadcast began, on platforms that report it
// (Twitch). Zero when nothing is live, when the platform has no such field,
// or when the gateway predates it.
type Audience struct {
	Count     int
	Live      bool
	Reported  bool
	StartedAt time.Time
}

// Viewers returns the channel's concurrent-viewer count (GET /v1/viewers).
// A 404 is the gateway saying this platform publishes no viewer number — an
// expected answer, not a failure — and returns a zero Audience with a nil
// error. This is deliberately not Chatters: chatters are who has spoken,
// viewers are who is watching.
func (c *Client) Viewers(ctx context.Context) (Audience, error) {
	resp, err := c.get(ctx, "/v1/viewers")
	if err != nil {
		return Audience{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var body struct {
			Count     int       `json:"count"`
			Live      bool      `json:"live"`
			StartedAt time.Time `json:"started_at"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return Audience{}, fmt.Errorf("gateway viewers decode: %w", err)
		}
		return Audience{Count: body.Count, Live: body.Live, Reported: true, StartedAt: body.StartedAt}, nil
	case http.StatusNotFound:
		return Audience{}, nil // platform reports no viewer count — expected
	default:
		return Audience{}, fmt.Errorf("gateway viewers: unexpected status %d", resp.StatusCode)
	}
}

// Subscribers returns the channel's current subscribers as a login → tier map
// (GET /v1/subscribers). A login the gateway reports without a tier (an older
// gateway without the tiers field) defaults to tier 1.
func (c *Client) Subscribers(ctx context.Context) (map[string]int, error) {
	var body struct {
		Subscribers []string       `json:"subscribers"`
		Tiers       map[string]int `json:"tiers"`
	}
	if err := c.getJSON(ctx, "/v1/subscribers", &body); err != nil {
		return nil, err
	}
	subs := make(map[string]int, len(body.Subscribers))
	for _, login := range body.Subscribers {
		tier := body.Tiers[login]
		if tier < 1 {
			tier = 1
		}
		subs[login] = tier
	}
	return subs, nil
}

// Followers returns the channel's total follower count (GET /v1/followers).
func (c *Client) Followers(ctx context.Context) (int, error) {
	var body struct {
		Total int `json:"total"`
	}
	if err := c.getJSON(ctx, "/v1/followers", &body); err != nil {
		return 0, err
	}
	return body.Total, nil
}

// Follower is one account following the channel. ID is the platform's stable
// user id; Login is the Twitch login, or the channel title on YouTube.
type Follower struct {
	ID         string    `json:"id"`
	Login      string    `json:"login"`
	FollowedAt time.Time `json:"followed_at"`
}

// ListFollowers names every follower of the channel (GET /v1/followers/list).
// The gateway mounts the route only for a platform that publishes the list, so
// elsewhere this is an unexpected-status 404.
func (c *Client) ListFollowers(ctx context.Context) ([]Follower, error) {
	var body struct {
		Followers []Follower `json:"followers"`
	}
	if err := c.getJSON(ctx, "/v1/followers/list", &body); err != nil {
		return nil, err
	}
	return body.Followers, nil
}

// UserProfile is what the platform says in public about one user: the size of
// their own audience, the account's age, its creator tier ("affiliate" /
// "partner", empty for an ordinary account), and its avatar.
type UserProfile struct {
	Followers       int       `json:"followers"`
	CreatedAt       time.Time `json:"created_at"`
	BroadcasterType string    `json:"broadcaster_type"`
	ProfileImageURL string    `json:"profile_image_url"`
}

// UserProfile reads login's public profile (GET /v1/users/{login}/profile). A
// gateway whose platform has no such read answers 404, which comes back as an
// error like any other non-200.
func (c *Client) UserProfile(ctx context.Context, login string) (UserProfile, error) {
	var p UserProfile
	err := c.getJSON(ctx, "/v1/users/"+url.PathEscape(login)+"/profile", &p)
	return p, err
}

// InboundKind says what a viewer did. It mirrors the gateway's provider.InboundKind
// — duplicated by hand across the two repos, same convention as the eventbus
// envelopes; keep in sync.
type InboundKind string

const (
	// KindChat is a viewer comment. The zero value, so a page from a gateway
	// that predates the field decodes as comments.
	KindChat InboundKind = ""
	// KindGift is a viewer gift/donation: Gift is set, and Text is the comment
	// the viewer attached, empty except on a YouTube Super Chat.
	KindGift InboundKind = "gift"
	// KindSubscribe is a viewer's paid subscription to the channel (a YouTube
	// membership): Subscription is set, and Text is the note the viewer
	// attached, usually empty.
	KindSubscribe InboundKind = "subscribe"
)

// Subscription is a viewer's own paid subscription in platform-neutral shape.
// Level is the channel's name for the tier, at times empty. Months is the
// viewer's total months subscribed, set only when they are returning, so 0 is
// a first subscription. Gift is true when someone else paid for it; that
// purchase arrives separately as a KindGift carrying the count.
type Subscription struct {
	Level  string `json:"level,omitempty"`
	Months int    `json:"months,omitempty"`
	Gift   bool   `json:"gift,omitempty"`
}

// Gift is a viewer gift in platform-neutral shape.
//
// Diamonds is the per-gift value in the platform's own unit (TikTok diamonds,
// roughly half the coin price the viewer paid; on YouTube, Jewels for a Jewels
// gift and hundredths of the purchase currency for a Super Chat or Super
// Sticker) and Count is how many were sent in one action, so the gift's worth
// is Value(). The units don't convert, so a value ladder is per platform. Name
// is display text ("Rose", "$5.00 Super Chat"), not an identifier — platforms
// rename and retire gifts, so route on Value.
type Gift struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Count    int    `json:"count"`
	Diamonds int    `json:"diamonds"`
}

// Value is the gift's total worth in the platform's creator-side unit.
func (g Gift) Value() int { return g.Diamonds * g.Count }

// InboundChatMessage is one inbound live event — viewer activity only (the
// gateway filters the channel's own echoed sends). Kind says whether it's a
// comment, a gift or a subscription; a consumer must switch on it rather than
// assume, because a gift's Text is empty and would parse as a blank command.
//
// Author is the human-facing name (a mutable display name on some platforms);
// AuthorID is the platform-native stable user ID — the key viewer persistence
// and identity linking must use. MessageID is the platform's own id for the
// message, the handle a moderation action needs.
//
// Moderator/Subscriber/Broadcaster are the sender's role as the platform
// reported it on this message — a snapshot, not a lookup. They are all false on
// a platform that reports no roles, which is indistinguishable from a viewer
// holding none, so a gate that must fail closed can't read them alone.
//
// Badges and Emotes are the sender's decorations — what a renderer needs to
// draw the line the way the platform's own client draws it, where the role
// booleans exist to be acted on. Both are empty on every platform but Twitch,
// and empty means "this platform reports none", not "this viewer has none".
type InboundChatMessage struct {
	Author   string      `json:"author"`
	AuthorID string      `json:"author_id"`
	Text     string      `json:"text"`
	Kind     InboundKind `json:"kind,omitempty"`
	Gift     *Gift       `json:"gift,omitempty"`
	// Subscription is set on a KindSubscribe event and nil otherwise.
	Subscription *Subscription  `json:"subscription,omitempty"`
	MessageID    string         `json:"message_id,omitempty"`
	Moderator    bool           `json:"moderator,omitempty"`
	Subscriber   bool           `json:"subscriber,omitempty"`
	Broadcaster  bool           `json:"broadcaster,omitempty"`
	Badges       map[string]int `json:"badges,omitempty"`
	Emotes       []Emote        `json:"emotes,omitempty"`
	// Reply names the earlier message this one answers, on a platform whose
	// chat threads (Twitch); nil otherwise.
	Reply *InboundReply `json:"reply,omitempty"`
	// MessageType is Twitch's word for a line it singles out — "user_intro"
	// for a chatter's first message in the channel,
	// "channel_points_highlighted" — and empty for an ordinary line.
	MessageType string `json:"message_type,omitempty"`
	// Color is the sender's chosen name color as "#RRGGBB"; empty when they
	// never picked one, and on every platform but Twitch.
	Color string `json:"color,omitempty"`
	// ReceivedAt is when the gateway took the message off the platform's
	// stream; zero from a gateway that polls its platform.
	ReceivedAt time.Time `json:"received_at,omitzero"`
}

// InboundReply is the parent of a threaded reply: the id a reply send takes,
// plus the parent's author and text for a renderer to show.
type InboundReply struct {
	ParentMessageID string `json:"parent_message_id"`
	ParentAuthor    string `json:"parent_author,omitempty"`
	ParentAuthorID  string `json:"parent_author_id,omitempty"`
	ParentText      string `json:"parent_text,omitempty"`
}

// Emote is one occurrence of a platform emote inside a message's Text — the
// same emote used twice arrives as two entries.
//
// Start and End index Text in code points, not bytes, and End is inclusive, so
// the emote's literal text is the substring Start through End. That is Twitch's
// own convention, which the gateway passes through untranslated because the
// renderers downstream (Python, JavaScript) index strings by code point; Go
// code must convert to []rune first.
//
// ID builds the image URL —
// static-cdn.jtvnw.net/emoticons/v2/<id>/default/<theme>/<scale> for Twitch.
// Third-party emotes (BTTV, FFZ) never appear here: nothing in the platform
// payload marks them, so resolving them needs a per-channel emote fetch.
type Emote struct {
	ID    string `json:"id"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// InboundChatPage is one page from GET /v1/chat/inbound. Cursor is opaque: pass
// it back verbatim on the next call ("" to start, or after the gateway reports
// offline). Live is false when no broadcast is active. PollAfterMS is the
// gateway's suggested wait before the next poll (live cadence, rediscover wait,
// or quota backoff) — the caller's only pacing input.
type InboundChatPage struct {
	Messages    []InboundChatMessage `json:"messages"`
	Cursor      string               `json:"cursor"`
	Live        bool                 `json:"live"`
	PollAfterMS int                  `json:"poll_after_ms"`
}

// InboundChat fetches a page of inbound live chat, advancing the opaque cursor
// (GET /v1/chat/inbound). The gateway owns discovery, paging, backlog-skip,
// own-echo filtering, and pacing, so the caller just forwards the cursor. Only
// platforms whose inbound chat is polled (YouTube) answer; a streaming-chat
// platform returns the gateway's 501 as an error.
func (c *Client) InboundChat(ctx context.Context, cursor string) (InboundChatPage, error) {
	path := "/v1/chat/inbound"
	if cursor != "" {
		path += "?cursor=" + url.QueryEscape(cursor)
	}
	var page InboundChatPage
	if err := c.getJSON(ctx, path, &page); err != nil {
		return InboundChatPage{}, err
	}
	return page, nil
}

// Broadcast is the channel's current live broadcast (GET /v1/broadcast). VideoID
// is the watchable id (youtube.com/watch?v=<id>); Privacy is the visibility
// ("public"/"unlisted"/"private"). Live is false when no broadcast is active.
// BroadcastID and PermalinkURL are set by platforms whose broadcast object is
// distinct from the watchable video (facebook: the live-video id + the
// site-relative watch path, the only link that resolves an unpublished
// broadcast); empty elsewhere.
type Broadcast struct {
	VideoID      string `json:"video_id"`
	Live         bool   `json:"live"`
	Privacy      string `json:"privacy"`
	BroadcastID  string `json:"broadcast_id"`
	PermalinkURL string `json:"permalink_url"`
}

// ActiveBroadcast returns the channel's current live broadcast (GET
// /v1/broadcast). Only platforms with a discoverable broadcast object (YouTube)
// answer; a platform without one returns the gateway's 501 as an error.
func (c *Client) ActiveBroadcast(ctx context.Context) (Broadcast, error) {
	var b Broadcast
	if err := c.getJSON(ctx, "/v1/broadcast", &b); err != nil {
		return Broadcast{}, err
	}
	return b, nil
}

// StopEgress ends the platform's outbound broadcast (POST /v1/egress/stop).
// Only a gateway whose adapter manages the broadcast lifecycle (TikTok via
// Streamlabs) mounts the egress routes; anywhere else this 404s.
func (c *Client) StopEgress(ctx context.Context) error {
	return c.postEmpty(ctx, "/v1/egress/stop")
}

// StartEgress mints a fresh outbound broadcast (POST /v1/egress/start). No body
// is sent, which tells the gateway to resolve the title from its own metadata
// store rather than take one from the caller.
func (c *Client) StartEgress(ctx context.Context) error {
	return c.postEmpty(ctx, "/v1/egress/start")
}

// postEmpty POSTs to path with no body and discards a 2xx response.
func (c *Client) postEmpty(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("gateway %s request: %w", path, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		instrumentation.GatewayConnection.Set(false)
		return fmt.Errorf("gateway %s: %w", path, err)
	}
	instrumentation.GatewayConnection.Set(true)
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusErr(path, resp.StatusCode)
	}
	return nil
}

// getJSON issues a GET and decodes a 200 JSON body into dest; any non-200 or
// decode failure is returned as an error.
func (c *Client) getJSON(ctx context.Context, path string, dest any) error {
	resp, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return statusErr(path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(dest); err != nil {
		return fmt.Errorf("gateway %s decode: %w", path, err)
	}
	return nil
}

// get issues a GET against the gateway, joining path onto the base URL.
func (c *Client) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		instrumentation.GatewayConnection.Set(false)
		return nil, fmt.Errorf("gateway request: %w", err)
	}
	instrumentation.GatewayConnection.Set(true)
	return resp, nil
}
