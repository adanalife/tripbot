package chatbot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/gateway"
)

func TestGatewayYouTubeChat_SayPostsToGateway(t *testing.T) {
	var gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	gatewayChat{client: gateway.New(srv.URL), platform: platformYouTube}.Say("/me hello")
	if gotPath != "/v1/chat" {
		t.Errorf("path = %q, want /v1/chat", gotPath)
	}
	// the Twitch-only "/me " prefix is stripped before sending to YouTube.
	if !strings.Contains(gotBody, `"text":"hello"`) {
		t.Errorf("body = %q, want text=hello (/me stripped)", gotBody)
	}
}

// inboundChatFunc adapts a func to the inboundChatClient seam.
type inboundChatFunc func(ctx context.Context, cursor string) (gateway.InboundChatPage, error)

func (f inboundChatFunc) InboundChat(ctx context.Context, cursor string) (gateway.InboundChatPage, error) {
	return f(ctx, cursor)
}

func TestGatewayChatPoller_FeedsMessagesAndAdvancesCursor(t *testing.T) {
	pages := []gateway.InboundChatPage{
		{Messages: []gateway.InboundChatMessage{{Author: "A", Text: "!miles"}, {Author: "B", Text: "hi"}}, Cursor: "c1", Live: true, PollAfterMS: 1},
		{Cursor: "c2", Live: true, PollAfterMS: 1},
	}
	var gotCursors []string
	call := 0
	ctx, cancel := context.WithCancel(context.Background())
	fake := inboundChatFunc(func(_ context.Context, cursor string) (gateway.InboundChatPage, error) {
		gotCursors = append(gotCursors, cursor)
		if call >= len(pages) {
			cancel() // stop the loop after the scripted pages are drained
			return gateway.InboundChatPage{}, context.Canceled
		}
		p := pages[call]
		call++
		return p, nil
	})

	var handled []IncomingMessage
	p := &gatewayChatPoller{
		client:    fake,
		handle:    func(_ context.Context, m IncomingMessage) { handled = append(handled, m) },
		pollFloor: time.Millisecond,
		errWait:   time.Millisecond,
	}
	p.Run(ctx)

	// Cursor starts empty, then forwards each page's cursor.
	if strings.Join(gotCursors, ",") != ",c1,c2" {
		t.Errorf("cursors = %v, want [\"\" c1 c2]", gotCursors)
	}
	if len(handled) != 2 || handled[0].User != "A" || handled[0].Text != "!miles" || handled[1].User != "B" {
		t.Errorf("handled = %+v, want A/!miles then B/hi", handled)
	}
}

// The poller routes by kind: comments to the command path, gifts to the effect
// path, and an unrecognized kind to neither — a newer gateway can emit a kind
// this build has never seen, and its empty Text would otherwise reach the
// command parser as a blank line.
func TestGatewayChatPollerRoutesByKind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	page := gateway.InboundChatPage{
		Messages: []gateway.InboundChatMessage{
			{Author: "A", AuthorID: "1", Text: "!timewarp", MessageID: "m1", Moderator: true, Subscriber: true,
				Badges:      map[string]int{"subscriber": 12},
				Emotes:      []gateway.Emote{{ID: "25", Start: 0, End: 4}},
				Reply:       &gateway.InboundReply{ParentMessageID: "m0", ParentAuthor: "Z", ParentAuthorID: "9", ParentText: "hi"},
				MessageType: "user_intro", Color: "#1E90FF"},
			{Author: "B", AuthorID: "2", Kind: gateway.KindGift, Text: "love the drive",
				Gift: &gateway.Gift{ID: "5655", Name: "Rose", Count: 3, Diamonds: 1}},
			{Author: "C", AuthorID: "3", Kind: gateway.KindGift}, // malformed: no payload
			{Author: "E", AuthorID: "5", Text: "seven months", Kind: gateway.KindSubscribe,
				Subscription: &gateway.Subscription{Level: "Passenger", Months: 7}},
			{Author: "F", AuthorID: "6", Kind: gateway.KindSubscribe}, // malformed: no payload
			{Author: "D", AuthorID: "4", Kind: "like"},                // unknown kind
		},
		Cursor: "c1", Live: true, PollAfterMS: 1,
	}

	sent := false
	fake := inboundChatFunc(func(_ context.Context, _ string) (gateway.InboundChatPage, error) {
		if sent {
			cancel()
			return gateway.InboundChatPage{}, context.Canceled
		}
		sent = true
		return page, nil
	})

	var msgs []IncomingMessage
	var gifts []IncomingGift
	var subs []IncomingSubscription
	p := &gatewayChatPoller{
		client:     fake,
		handle:     func(_ context.Context, m IncomingMessage) { msgs = append(msgs, m) },
		handleGift: func(_ context.Context, g IncomingGift) { gifts = append(gifts, g) },
		handleSub:  func(_ context.Context, s IncomingSubscription) { subs = append(subs, s) },
		pollFloor:  time.Millisecond,
		errWait:    time.Millisecond,
	}
	p.Run(ctx)

	wantSub := IncomingSubscription{User: "E", UserID: "5", Level: "Passenger", Months: 7, Message: "seven months"}
	if len(subs) != 1 || subs[0] != wantSub {
		t.Errorf("subscriptions handled = %+v, want only %+v", subs, wantSub)
	}
	if len(msgs) != 1 {
		t.Fatalf("chat handled = %+v, want only A/!timewarp", msgs)
	}
	// The identity and role fields come along whole — the poller is a
	// translation, so a field the gateway reports and this drops is invisible
	// until a consumer downstream is missing it.
	wantMsg := IncomingMessage{
		User: "A", UserID: "1", Text: "!timewarp", MessageID: "m1",
		Moderator: true, Subscriber: true,
		Badges:      map[string]int{"subscriber": 12},
		Emotes:      []eventbus.Emote{{ID: "25", Start: 0, End: 4}},
		Reply:       &eventbus.ChatReply{ParentMessageID: "m0", ParentUsername: "Z", ParentUserID: "9", ParentText: "hi"},
		MessageType: "user_intro", Color: "#1E90FF",
	}
	if !reflect.DeepEqual(msgs[0], wantMsg) {
		t.Errorf("chat handled = %+v, want %+v", msgs[0], wantMsg)
	}
	if len(gifts) != 1 {
		t.Fatalf("gifts handled = %+v, want only the one with a payload", gifts)
	}
	want := IncomingGift{User: "B", UserID: "2", Name: "Rose", Count: 3, Value: 3, Text: "love the drive"}
	if gifts[0] != want {
		t.Errorf("gift = %+v, want %+v", gifts[0], want)
	}
}

// Liveness reporting tracks each page's Live flag, and a poll that fails must
// leave it untouched: an unreachable gateway says nothing about whether the
// channel is live, and recording offline there would read as a silent
// disconnect and page.
func TestGatewayChatPollerReportsLiveness(t *testing.T) {
	pages := []struct {
		page gateway.InboundChatPage
		err  error
	}{
		{page: gateway.InboundChatPage{Cursor: "c1", Live: true, PollAfterMS: 1}},
		{err: errors.New("connection refused")}, // must not record
		{page: gateway.InboundChatPage{Cursor: "c2", Live: false, PollAfterMS: 1}},
	}

	call := 0
	ctx, cancel := context.WithCancel(context.Background())
	fake := inboundChatFunc(func(_ context.Context, _ string) (gateway.InboundChatPage, error) {
		if call >= len(pages) {
			cancel()
			return gateway.InboundChatPage{}, context.Canceled
		}
		p := pages[call]
		call++
		return p.page, p.err
	})

	var recorded []bool
	p := &gatewayChatPoller{
		client:    fake,
		handle:    func(context.Context, IncomingMessage) {},
		pollFloor: time.Millisecond,
		errWait:   time.Millisecond,
		setLive:   func(live bool) { recorded = append(recorded, live) },
	}
	p.Run(ctx)

	if len(recorded) != 2 || !recorded[0] || recorded[1] {
		t.Errorf("recorded = %v, want [true false] (the failed poll records nothing)", recorded)
	}
}

// Liveness is opt-in: the default poller reports none, so a platform whose
// liveness comes from a broadcast-discovery tick doesn't get a second writer
// fighting it on the same gauge.
func TestGatewayChatPollerLivenessIsOptIn(t *testing.T) {
	if (&gatewayChatPoller{}).setLive != nil {
		t.Error("setLive is set by default, want nil until ReportsLiveness")
	}
	if (&App{}).NewGatewayChatPoller("http://gateway.invalid").setLive != nil {
		t.Error("NewGatewayChatPoller reports liveness, want opt-in via ReportsLiveness")
	}
	if (&App{}).NewGatewayChatPoller("http://gateway.invalid").ReportsLiveness().setLive == nil {
		t.Error("ReportsLiveness left setLive nil")
	}
}

// The poller must carry its App's platform, because that is what stamps the
// liveness gauge. service.platform lives only on the OTel resource, so an
// unstamped datapoint gives every per-platform instance the same series
// identity and they collide onto one, last write winning — a tiktok that went
// dark would read as live because twitch wrote after it.
func TestGatewayChatPollerCarriesPlatform(t *testing.T) {
	p := (&App{Platform: platformTikTok}).NewGatewayChatPoller("http://gateway.invalid")
	if p.platform != platformTikTok {
		t.Errorf("platform = %q, want %q", p.platform, platformTikTok)
	}
}
