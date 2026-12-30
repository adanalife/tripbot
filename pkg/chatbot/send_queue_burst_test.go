package chatbot

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/gateway"
)

// slowChat is a platform whose every send takes delay to return.
type slowChat struct {
	delay time.Duration
	sends atomic.Int64
}

func (s *slowChat) Say(string) {
	time.Sleep(s.delay)
	s.sends.Add(1)
}

func (s *slowChat) Reply(_, _ string) { s.Say("") }

// A burst of commands arrives at once while the platform is slow to accept
// sends. Every message is read and handled without waiting on a send, so
// tripbot_chat_wait_seconds stays flat: sent inline, the last of the burst
// would wait for every reply ahead of it (burst × delay, 10 s here).
func TestSendQueue_BurstBehindASlowPlatformKeepsChatWaitFlat(t *testing.T) {
	const burst = 100
	slow := &slowChat{delay: 100 * time.Millisecond}
	app, _, _ := gatewayPlatformApp(t)
	q := newSendQueue(slow, app.Platform, defaultSendLimit)
	app.Chat = q
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	p := &gatewayChatPoller{handle: app.HandleMessage}
	beforeCount, beforeSum := chatWaitObserved(t, app.Platform)

	arrived := time.Now()
	for i := range burst {
		p.route(ctx, gateway.InboundChatMessage{
			Kind: gateway.KindChat, Author: fmt.Sprintf("viewer%d", i), Text: "!help",
			ReceivedAt: arrived,
		})
	}

	count, sum := chatWaitObserved(t, app.Platform)
	if got := count - beforeCount; got != burst {
		t.Fatalf("recorded %d chat waits, want %d", got, burst)
	}
	if mean := (sum - beforeSum) / burst; mean > 0.25 {
		t.Errorf("mean chat wait %.2fs across the burst; the read loop is waiting on sends", mean)
	}
	if q.pending() == 0 && slow.sends.Load() == 0 {
		t.Error("the burst queued no replies, so it never exercised the send path")
	}
	if got := q.pending(); got > q.capacity {
		t.Errorf("%d sends waiting, over the queue's capacity of %d", got, q.capacity)
	}
}
