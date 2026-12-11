package chatbot

import (
	"context"
	"testing"
	"time"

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

// The user cooldown lets a viewer's first command through and drops a quick
// second one silently, leaving other viewers and mods alone. Off, both run.
func TestRunCommand_UserCooldownSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		chat := &recordingChat{}
		rec := &recordingEvents{}
		app.Chat, app.Events = chat, rec
		app.Flags = &recordingFlags{Set: map[string]bool{userCooldownFlagKey: on}}

		app.runCommand(context.Background(), newTestUser("spammer"), "!help")
		app.runCommand(context.Background(), newTestUser("spammer"), "!help")
		app.runCommand(context.Background(), newTestUser("spammer"), "!nope")
		app.runCommand(context.Background(), newTestUser("spammer"), "nice stream")

		want := map[bool]int{true: 1, false: 2}[on]
		if len(chat.Says) != want || len(rec.Runs) != want {
			t.Errorf("cooldown %v: says=%d runs=%d, want %d each", on, len(chat.Says), len(rec.Runs), want)
		}
		if wantRefusals := map[bool]int{true: 0, false: 1}[on]; len(rec.Refusals) != wantRefusals {
			t.Errorf("cooldown %v: refusals = %+v, want %d", on, rec.Refusals, wantRefusals)
		}
		app.runCommand(context.Background(), newTestUser("someoneelse"), "!help")
		app.runCommand(context.Background(), &users.User{Username: "amod", Moderator: true}, "!help")
		app.runCommand(context.Background(), &users.User{Username: "amod", Moderator: true}, "!help")
		if len(chat.Says) != want+3 {
			t.Errorf("cooldown %v: another viewer and a mod got %d replies, want 3", on, len(chat.Says)-want)
		}
	}

	// Stamps older than the window are swept, so unique chatters can't grow
	// the map without bound.
	var f floodGuard
	now := time.Now()
	for _, u := range []string{"a", "b", "c"} {
		f.cooledDown(u, now)
	}
	if !f.cooledDown("a", now.Add(userCooldown)) || len(f.lastCmd) != 1 {
		t.Errorf("after a window: map = %v, want only the fresh stamp", f.lastCmd)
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
