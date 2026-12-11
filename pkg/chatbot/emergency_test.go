package chatbot

import (
	"context"
	"testing"

	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/video"
)

// With the mods-only switch on, a viewer's command (known or not) leaves no
// reply and no event row, while a mod's still runs. Off, the viewer is answered.
func TestRunCommand_ModsOnlySwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		chat := &recordingChat{}
		rec := &recordingEvents{}
		app.Chat, app.Events = chat, rec
		app.Flags = &recordingFlags{Set: map[string]bool{modsOnlyFlagKey: on}}

		app.runCommand(context.Background(), newTestUser("viewer"), "!help")
		app.runCommand(context.Background(), newTestUser("viewer"), "!watchtime")

		if on {
			if len(chat.Says) != 0 || len(rec.Runs) != 0 || len(rec.Refusals) != 0 {
				t.Errorf("on: says=%v runs=%v refusals=%v, want all empty", chat.Says, rec.Runs, rec.Refusals)
			}
			app.runCommand(context.Background(), &users.User{Username: "amod", Moderator: true}, "!help")
			if len(chat.Says) != 1 {
				t.Errorf("on: a mod's !help got %d replies, want 1", len(chat.Says))
			}
		} else if len(chat.Says) == 0 || len(rec.Refusals) != 1 {
			t.Errorf("off: says=%v refusals=%v, want a reply and the unknown-command refusal", chat.Says, rec.Refusals)
		}
	}
}

// The follower gate refuses a non-follower only while its switch is on.
func TestDispatch_FollowerGateSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		rec := &recordingEvents{}
		app.Events = rec
		app.Sessions = &recordingSessions{CommandUnavailable: true}
		app.Flags = &recordingFlags{Set: map[string]bool{followerGateFlagKey: on}}

		var ran bool
		cmd := &Command{
			Trigger:        "!test",
			RequiresFollow: true,
			Handler:        func(context.Context, *users.User, []string) { ran = true },
		}
		app.dispatch(context.Background(), cmd, "!test", newTestUser("nonfollower"), nil)

		if ran == on {
			t.Errorf("gate %v: handler ran = %v", on, ran)
		}
		if on && (len(rec.Refusals) != 1 || rec.Refusals[0].Reason != events.RefusedFollowGate) {
			t.Errorf("gate on: refusals = %+v, want one %q", rec.Refusals, events.RefusedFollowGate)
		}
	}
}

// Quiet follows still records the follow but sends no thank-you.
func TestAnnounceNewFollower_QuietFollowsSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		chat := &recordingChat{}
		rec := &recordingEvents{}
		app.Chat, app.Events = chat, rec
		app.Flags = &recordingFlags{Set: map[string]bool{quietFollowsFlagKey: on}}

		app.AnnounceNewFollower("viewer1")

		if len(rec.Follows) != 1 {
			t.Errorf("quiet %v: follows = %d, want 1", on, len(rec.Follows))
		}
		if want := map[bool]int{true: 0, false: 1}[on]; len(chat.Says) != want {
			t.Errorf("quiet %v: says = %v, want %d", on, chat.Says, want)
		}
	}
}
