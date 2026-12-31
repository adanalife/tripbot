package chatbot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/gateway"
)

// Each Connect*ViaGateway has to install the client its platform can actually
// use: a posting client for youtube/facebook, a dropping one for
// tiktok/instagram. Getting that mapping backwards is silent — a tiktok
// instance would try to post to a nonexistent endpoint, and a youtube one
// would quietly stop answering — so it's pinned here.
func TestConnectViaGatewayInstallsThePlatformsClient(t *testing.T) {
	tests := []struct {
		platform   string
		connect    func(*App)
		wantPost   bool // gatewayChat (can post) vs noOutboundChat (drops)
		wantAPIURL string
		// Twitch is the only platform with two credentials, so it's the only one
		// that names an identity — and the only one whose gateway sends over IRC,
		// where a "/me " prefix is an action command rather than literal text.
		wantIdentity    string
		wantKeepActions bool
	}{
		{platformTwitch, (*App).ConnectTwitchViaGateway, true, "http://gw-twitch", gateway.IdentityBot, true},
		{platformYouTube, (*App).ConnectYouTubeViaGateway, true, "http://gw-youtube", "", false},
		{platformFacebook, (*App).ConnectFacebookViaGateway, true, "http://gw-facebook", "", false},
		{platformTikTok, (*App).ConnectTikTokViaGateway, false, "", "", false},
		{platformInstagram, (*App).ConnectInstagramViaGateway, false, "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.platform, func(t *testing.T) {
			a := &App{Cfg: &c.TripbotConfig{
				Environment:     "testing",
				ChannelName:     "test",
				BotUsername:     "test",
				Platform:        tt.platform,
				TwitchAPIURL:    "http://gw-twitch",
				YouTubeAPIURL:   "http://gw-youtube",
				FacebookAPIURL:  "http://gw-facebook",
				TikTokAPIURL:    "http://gw-tiktok",
				InstagramAPIURL: "http://gw-instagram",
			}}
			tt.connect(a)

			// Every platform's outbound goes through the console mirror, or the
			// admin console stops seeing what the bot says.
			// A platform that can post sends through the paced queue, which
			// wraps the mirror.
			chat := a.Chat
			q, queued := chat.(*sendQueue)
			if queued != tt.wantPost {
				t.Fatalf("Chat = %T on a platform with wantPost=%v", a.Chat, tt.wantPost)
			}
			if queued {
				chat = q.inner
			}
			mirror, ok := chat.(consoleMirror)
			if !ok {
				t.Fatalf("Chat = %T, want consoleMirror", chat)
			}
			if mirror.platform != tt.platform {
				t.Errorf("mirror platform = %q, want %q", mirror.platform, tt.platform)
			}

			// A platform that can't post is the one whose command answers need
			// the reply overlay; one that can would show every answer twice.
			if a.repliesOnScreen == tt.wantPost {
				t.Errorf("repliesOnScreen = %v on a platform with wantPost=%v", a.repliesOnScreen, tt.wantPost)
			}

			switch inner := mirror.inner.(type) {
			case gatewayChat:
				if !tt.wantPost {
					t.Fatalf("inner = gatewayChat, want noOutboundChat (%s cannot post)", tt.platform)
				}
				if inner.platform != tt.platform {
					t.Errorf("inner platform = %q, want %q", inner.platform, tt.platform)
				}
				if inner.identity != tt.wantIdentity {
					t.Errorf("inner identity = %q, want %q", inner.identity, tt.wantIdentity)
				}
				if inner.keepActions != tt.wantKeepActions {
					t.Errorf("inner keepActions = %v, want %v", inner.keepActions, tt.wantKeepActions)
				}
			case noOutboundChat:
				if tt.wantPost {
					t.Fatalf("inner = noOutboundChat, want gatewayChat (%s can post)", tt.platform)
				}
				if inner.platform != tt.platform {
					t.Errorf("inner platform = %q, want %q", inner.platform, tt.platform)
				}
			default:
				t.Fatalf("inner = %T, want gatewayChat or noOutboundChat", inner)
			}
		})
	}
}

// A platform that can't post must swallow Say rather than panic on a nil
// client — the commands call it unconditionally.
func TestNoOutboundChatDrops(t *testing.T) {
	cl := noOutboundChat{platform: platformTikTok}
	cl.Say("hello")
}

// The Chatter cron prefixes its help lines with "/me ", and on Twitch that has
// to reach chat intact — gateway-twitch sends over IRC, which interprets it as
// an action. Everywhere else it would post as literal text, so it's stripped.
// The identity has to ride along too, or the bot's lines would post as the
// broadcaster.
func TestGatewayChatSayActionsAndIdentity(t *testing.T) {
	tests := []struct {
		name        string
		identity    string
		keepActions bool
		say         string
		wantText    string
	}{
		{"twitch keeps the action", gateway.IdentityBot, true, "/me waves", "/me waves"},
		{"others strip it", "", false, "/me waves", "waves"},
		{"plain text is untouched", gateway.IdentityBot, true, "hello", "hello"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got map[string]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode send-chat body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			gatewayChat{
				client:      gateway.New(srv.URL),
				platform:    platformTwitch,
				identity:    tt.identity,
				keepActions: tt.keepActions,
			}.Say(tt.say)

			if got["text"] != tt.wantText {
				t.Errorf("text = %q, want %q", got["text"], tt.wantText)
			}
			if got["identity"] != tt.identity {
				t.Errorf("identity = %q, want %q", got["identity"], tt.identity)
			}
		})
	}
}

// Say's log level is the whole point of the classification: error reaches Sentry
// and warn doesn't. A Facebook Page that isn't live answers 409 on every
// scheduled rotator tick, which is an ordinary offline hour rather than a defect
// — while a 502 is a real failure and has to keep its error level.
func TestSayLogsPlatformStatesBelowError(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantError bool
	}{
		{"nothing live", http.StatusConflict, false},
		{"platform refused", http.StatusServiceUnavailable, false},
		{"upstream failed", http.StatusBadGateway, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			var buf bytes.Buffer
			restore := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			defer slog.SetDefault(restore)

			gatewayChat{client: gateway.New(srv.URL), platform: platformFacebook}.Say("hello")

			if gotError := strings.Contains(buf.String(), "level=ERROR"); gotError != tt.wantError {
				t.Errorf("logged at error = %v, want %v; log = %q", gotError, tt.wantError, buf.String())
			}
		})
	}
}

// A send the platform throttles is not dropped: it goes out again once the
// gateway's Retry-After has passed, with the same text and reply target.
func TestGatewayChatRetriesAThrottledSendOnce(t *testing.T) {
	type sent struct{ Text, ReplyTo string }
	var got []sent
	var at []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text    string `json:"text"`
			ReplyTo string `json:"reply_to"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, sent{body.Text, body.ReplyTo})
		at = append(at, time.Now())
		if len(got) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()

	gatewayChat{client: gateway.New(srv.URL), platform: platformTwitch}.Reply("parent", "answer")

	if want := []sent{{"answer", "parent"}, {"answer", "parent"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sends = %v, want %v", got, want)
	}
	if gap := at[1].Sub(at[0]); gap < time.Second {
		t.Errorf("retried after %s, want the gateway's 1s", gap)
	}
}

// A second throttle ends it: one retry, then the line is dropped.
func TestGatewayChatGivesUpAfterOneRetry(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	gatewayChat{client: gateway.New(srv.URL), platform: platformTwitch}.Say("hello")

	if calls != 2 {
		t.Errorf("sends = %d, want 2", calls)
	}
}

// The result label separates a line the platform refused from one it had
// nowhere to put, and both from a line that posted, so an alert can read
// "failing and nothing landing" without matching log text.
func TestSendResultNamesHowASendEnded(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, "ok"},
		{gateway.ErrNoBroadcast, "skipped"},
		{fmt.Errorf("send: %w", gateway.ErrUpstreamUnavailable), "skipped"},
		{fmt.Errorf("send: %w", &gateway.RateLimitedError{RetryAfter: time.Second}), "throttled"},
		{errors.New("401 from the gateway"), "failed"},
	} {
		if got := sendResult(tc.err); got != tc.want {
			t.Errorf("sendResult(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
