package chatbot

import (
	"context"
	"sync"
	"time"

	"github.com/adanalife/tripbot/pkg/instrumentation"
)

// How many chat sends one platform instance makes per sendWindow, and how many
// it holds waiting before it sheds.
// shortcut: fixed thresholds, make them settings when one proves wrong
const (
	// twitchSendLimit sits under the 100 messages per 30 s Twitch allows a
	// channel's moderator, which the bot account is.
	twitchSendLimit = 80
	// defaultSendLimit is Twitch's limit for an ordinary account, used where
	// the platform publishes none.
	defaultSendLimit  = 20
	sendWindow        = 30 * time.Second
	sendQueueCapacity = 40
)

// sendQueue is the outbound ChatClient for a platform that can post. Say and
// Reply return at once and a single goroutine (run) does the sending, so a slow
// platform delays the bot's own lines instead of stalling the loop that reads
// chat, and sends never outrun the platform's rate limit.
//
// Sends come in two classes. Everything is a reply unless it went through
// App.sayBackground; replies always go out first, and a full queue sheds
// background lines before it sheds a reply.
type sendQueue struct {
	inner    ChatClient
	platform string
	// limit sends go out per window; capacity is how many may wait.
	limit    int
	window   time.Duration
	capacity int

	mu         sync.Mutex
	replies    []func()
	background []func()
	// wake holds one token whenever a send was queued since run last looked.
	wake chan struct{}

	// sent is when each send inside the current window went out, oldest first.
	// Only run touches it.
	sent []time.Time
}

func newSendQueue(inner ChatClient, platform string, limit int) *sendQueue {
	return &sendQueue{
		inner:    inner,
		platform: platform,
		limit:    limit,
		window:   sendWindow,
		capacity: sendQueueCapacity,
		wake:     make(chan struct{}, 1),
	}
}

func (q *sendQueue) Say(msg string) {
	q.push(func() { q.inner.Say(msg) }, false)
}

func (q *sendQueue) Reply(parentID, msg string) {
	q.push(func() { q.inner.Reply(parentID, msg) }, false)
}

// sayBackground queues a line nobody is waiting on.
func (q *sendQueue) sayBackground(msg string) {
	q.push(func() { q.inner.Say(msg) }, true)
}

// push queues send. When the queue is full something is shed and counted: the
// incoming line if it is background, otherwise the oldest background line, and
// with none of those waiting the oldest reply, which is the stalest answer.
func (q *sendQueue) push(send func(), background bool) {
	q.mu.Lock()
	shed := ""
	switch {
	case len(q.replies)+len(q.background) < q.capacity:
	case background:
		q.mu.Unlock()
		instrumentation.ChatSendsShed.Inc(q.platform, "background")
		return
	case len(q.background) > 0:
		q.background = q.background[1:]
		shed = "background"
	default:
		q.replies = q.replies[1:]
		shed = "reply"
	}
	if background {
		q.background = append(q.background, send)
	} else {
		q.replies = append(q.replies, send)
	}
	q.mu.Unlock()
	if shed != "" {
		instrumentation.ChatSendsShed.Inc(q.platform, shed)
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// pop takes the next send, replies first; nil when nothing waits.
func (q *sendQueue) pop() func() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, class := range []*[]func(){&q.replies, &q.background} {
		if len(*class) > 0 {
			send := (*class)[0]
			*class = (*class)[1:]
			return send
		}
	}
	return nil
}

func (q *sendQueue) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.replies) + len(q.background)
}

// run sends what is queued until ctx ends. It waits for the rate limit before
// choosing a line, so a reply that arrives during the wait still goes first.
func (q *sendQueue) run(ctx context.Context) {
	for {
		for q.pending() == 0 {
			select {
			case <-ctx.Done():
				return
			case <-q.wake:
			}
		}
		if !q.pace(ctx) {
			return
		}
		if send := q.pop(); send != nil {
			send()
		}
	}
}

// pace blocks until one more send fits in the window and stamps it; false
// means ctx ended first.
func (q *sendQueue) pace(ctx context.Context) bool {
	now := time.Now()
	i := 0
	for i < len(q.sent) && now.Sub(q.sent[i]) >= q.window {
		i++
	}
	q.sent = q.sent[i:]
	if len(q.sent) >= q.limit {
		if !sleepCtx(ctx, q.window-now.Sub(q.sent[0])) {
			return false
		}
		q.sent = q.sent[1:]
	}
	q.sent = append(q.sent, time.Now())
	return true
}

// sayBackground posts a line nobody asked for (the rotating chatter, a follow
// thank-you): the first thing a busy send queue drops.
func (a *App) sayBackground(msg string) {
	if q, ok := a.Chat.(*sendQueue); ok {
		q.sayBackground(msg)
		return
	}
	a.Chat.Say(msg)
}
