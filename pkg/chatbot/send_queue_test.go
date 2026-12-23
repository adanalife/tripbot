package chatbot

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// drain runs q until everything queued has been sent, then stops it.
func drain(t *testing.T, q *sendQueue) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for q.pending() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("queue never drained")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
}

func TestSendQueue_RepliesGoBeforeBackground(t *testing.T) {
	rec := &recordingChat{}
	q := newSendQueue(rec, platformTwitch, 100)
	q.sayBackground("chatter")
	q.Say("answer 1")
	q.Reply("parent", "answer 2")

	drain(t, q)

	if want := []string{"answer 1", "answer 2", "chatter"}; !reflect.DeepEqual(rec.Says, want) {
		t.Errorf("sent %v, want %v", rec.Says, want)
	}
	if want := []string{"parent"}; !reflect.DeepEqual(rec.Parents, want) {
		t.Errorf("reply parents %v, want %v", rec.Parents, want)
	}
}

func TestSendQueue_FullQueueShedsBackgroundThenOldestReply(t *testing.T) {
	rec := &recordingChat{}
	q := newSendQueue(rec, platformTwitch, 100)
	q.capacity = 3

	q.sayBackground("chatter 1")
	q.sayBackground("chatter 2")
	q.Say("answer 1")
	q.sayBackground("chatter 3") // full: the incoming background line is shed
	q.Say("answer 2")            // full: evicts chatter 1
	q.Say("answer 3")            // full: evicts chatter 2
	q.Say("answer 4")            // full of replies: evicts answer 1

	drain(t, q)

	if want := []string{"answer 2", "answer 3", "answer 4"}; !reflect.DeepEqual(rec.Says, want) {
		t.Errorf("sent %v, want %v", rec.Says, want)
	}
}

func TestSendQueue_PacesToTheLimit(t *testing.T) {
	rec := &recordingChat{}
	q := newSendQueue(rec, platformTwitch, 2)
	q.window = 150 * time.Millisecond
	for _, m := range []string{"a", "b", "c"} {
		q.Say(m)
	}

	start := time.Now()
	drain(t, q)

	if got := time.Since(start); got < q.window {
		t.Errorf("3 sends at 2 per %v took %v; the third should wait out the window", q.window, got)
	}
	if len(rec.Says) != 3 {
		t.Errorf("sent %v, want all three", rec.Says)
	}
}

// blockingChat holds every send until release is closed.
type blockingChat struct{ release chan struct{} }

func (b blockingChat) Say(string)        { <-b.release }
func (b blockingChat) Reply(_, _ string) { <-b.release }

func TestSendQueue_SlowSendDoesNotBlockTheCaller(t *testing.T) {
	inner := blockingChat{release: make(chan struct{})}
	q := newSendQueue(inner, platformTwitch, 100)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { q.run(ctx); close(done) }()
	defer func() { close(inner.release); cancel(); <-done }()

	returned := make(chan struct{})
	go func() {
		for range 5 {
			q.Say("answer")
		}
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("Say blocked behind a send that had not finished")
	}
}

func TestSayBackground_FallsBackToSayWithoutAQueue(t *testing.T) {
	app, rec, _ := gatewayPlatformApp(t)
	app.sayBackground("chatter")
	if want := []string{"chatter"}; !reflect.DeepEqual(rec.Says, want) {
		t.Errorf("sent %v, want %v", rec.Says, want)
	}
}
