package chatbot

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/adanalife/tripbot/pkg/denylist"
	"github.com/adanalife/tripbot/pkg/video"
)

// gatewayPlatformApp is a test App on a platform that punts identity, so an
// inbound message must reach the command path without a login. Sessions is a
// recorder so the tests can assert the login step was skipped.
func gatewayPlatformApp(t *testing.T) (*App, *recordingChat, *recordingSessions) {
	t.Helper()
	app := newTestApp(video.Video{})
	app.Platform = platformYouTube
	ses := &recordingSessions{}
	app.Sessions = ses
	app.indexCommands() // re-index: the platform decides which commands dispatch
	rec := &recordingChat{}
	app.Chat = rec
	return app, rec, ses
}

func TestHandleMessage_GatewayPlatformRunsCommandWithoutLogin(t *testing.T) {
	app, rec, ses := gatewayPlatformApp(t)

	app.HandleMessage(context.Background(), IncomingMessage{User: "YouTubeViewer", Text: "!help"})

	if len(rec.Says) == 0 {
		t.Fatal("expected !help to dispatch and reply via App.Chat")
	}
	for _, call := range ses.Calls {
		if strings.HasPrefix(call, "LoginIfNecessary") {
			t.Fatalf("gateway platform logged the sender in: %v", ses.Calls)
		}
	}
}

func TestHandleMessage_GatewayPlatformNonCommandIsQuiet(t *testing.T) {
	app, rec, _ := gatewayPlatformApp(t)

	app.HandleMessage(context.Background(), IncomingMessage{User: "YouTubeViewer", Text: "nice stream"})

	if len(rec.Says) != 0 {
		t.Fatalf("plain chatter should not reply; got %v", rec.Says)
	}
}

// Twitch runs the identity commands (!miles, !leaderboard) and the
// follower/subscriber access checks, all of which read the persisted user — so
// its inbound messages must log the sender in. Routing Twitch to the transient
// path instead is silent: commands still answer, just with an empty user, so
// !miles reports 0 rather than erroring.
func TestHandleMessage_TwitchLogsTheSenderIn(t *testing.T) {
	app := newTestApp(video.Video{})
	app.Platform = platformTwitch
	app.Chat = &recordingChat{}
	ses := &recordingSessions{}
	app.Sessions = ses

	app.HandleMessage(context.Background(), IncomingMessage{User: "TwitchViewer", Text: "nice stream"})

	if !slices.Contains(ses.Calls, `LoginIfNecessary("TwitchViewer")`) {
		t.Errorf("Twitch inbound did not log the sender in; calls = %v", ses.Calls)
	}
}

// A command answer threads under the inbound line's MessageID; a line with no
// id (a platform that surfaces none) is answered plain.
func TestHandleMessage_AnswersAsReplyToTheMessage(t *testing.T) {
	app, rec, _ := gatewayPlatformApp(t)

	app.HandleMessage(context.Background(), IncomingMessage{User: "YouTubeViewer", Text: "!help", MessageID: "m1"})
	if !slices.Equal(rec.Parents, []string{"m1"}) {
		t.Fatalf("reply parents = %v, want [m1]; says=%v", rec.Parents, rec.Says)
	}

	rec.Says, rec.Parents = nil, nil
	app.HandleMessage(context.Background(), IncomingMessage{User: "YouTubeViewer", Text: "!help"})
	if len(rec.Says) == 0 || len(rec.Parents) != 0 {
		t.Fatalf("no-id message: says=%v parents=%v, want a plain Say", rec.Says, rec.Parents)
	}
}

// ignoreFunc is an IgnoreList seam over a predicate.
type ignoreFunc func(userID, username string) bool

func (f ignoreFunc) Ignored(userID, username string) bool { return f(userID, username) }

// An ignored sender's command never runs; everyone else's still does.
func TestHandleMessage_IgnoredSenderGetsNoCommand(t *testing.T) {
	app, rec, _ := gatewayPlatformApp(t)
	app.Ignores = ignoreFunc(func(id, _ string) bool { return id == "UC-spam" })

	app.HandleMessage(context.Background(), IncomingMessage{User: "Spammer", UserID: "UC-spam", Text: "!help"})
	if len(rec.Says) != 0 {
		t.Fatalf("an ignored sender's command was answered: %v", rec.Says)
	}

	app.HandleMessage(context.Background(), IncomingMessage{User: "Regular", UserID: "UC-ok", Text: "!help"})
	if len(rec.Says) == 0 {
		t.Fatal("a sender not on the list got no answer")
	}
}

// A denylisted term in the sender's name or line gets no answer.
func TestHandleMessage_DenylistedInputGetsNoCommand(t *testing.T) {
	app, rec, _ := gatewayPlatformApp(t)
	denylist.SetDefault(denylist.New([]string{"Smithson"}))
	t.Cleanup(func() { denylist.SetDefault(nil) })

	for _, msg := range []IncomingMessage{
		{User: "xX_smithson_Xx", UserID: "UC-a", Text: "!help"},
		{User: "Regular", UserID: "UC-b", Text: "!help smithson"},
	} {
		app.HandleMessage(context.Background(), msg)
		if len(rec.Says) != 0 {
			t.Fatalf("denylisted input %+v was answered: %v", msg, rec.Says)
		}
	}

	app.HandleMessage(context.Background(), IncomingMessage{User: "Regular", UserID: "UC-b", Text: "!help"})
	if len(rec.Says) == 0 {
		t.Fatal("clean input got no answer")
	}
}
