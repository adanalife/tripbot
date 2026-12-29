package chatbot

import (
	"context"
	"fmt"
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
		app.runCommand(context.Background(), newTestUser("viewer"), "!lurk")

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

// The channel budget admits channelBudget viewer commands a window and drops
// the rest silently; mods are exempt and spend none of it. Off, all run.
func TestRunCommand_CommandBudgetSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		chat := &recordingChat{}
		rec := &recordingEvents{}
		app.Chat, app.Events = chat, rec
		app.Flags = &recordingFlags{Set: map[string]bool{commandBudgetFlagKey: on}}

		mod := &users.User{Username: "amod", Moderator: true}
		app.runCommand(context.Background(), mod, "!help")
		for i := range channelBudget + 1 {
			app.runCommand(context.Background(), newTestUser(fmt.Sprintf("viewer%d", i)), "!help")
		}
		app.runCommand(context.Background(), newTestUser("late"), "!nope")
		app.runCommand(context.Background(), mod, "!help")

		want := map[bool]int{true: channelBudget + 2, false: channelBudget + 3}[on]
		if len(chat.Says) != want {
			t.Errorf("budget %v: says = %d, want %d", on, len(chat.Says), want)
		}
		if wantRefusals := map[bool]int{true: 0, false: 1}[on]; len(rec.Refusals) != wantRefusals {
			t.Errorf("budget %v: refusals = %+v, want %d", on, rec.Refusals, wantRefusals)
		}
	}

	// The window rolls: a full budget frees up once its oldest stamp ages out.
	var f floodGuard
	now := time.Now()
	for range channelBudget {
		f.withinBudget(now, channelBudget)
	}
	if f.withinBudget(now.Add(channelBudgetWindow-time.Second), channelBudget) {
		t.Error("budget admitted a command inside a full window")
	}
	if !f.withinBudget(now.Add(channelBudgetWindow), channelBudget) {
		t.Error("budget still full after the window rolled")
	}
}

// With no switch on, the standing budget admits standingBudget viewer commands
// a window, drops the rest with no event row, and tells chat once; mods still
// run.
func TestRunCommand_StandingBudget(t *testing.T) {
	app := newTestApp(video.Video{})
	chat := &recordingChat{}
	rec := &recordingEvents{}
	app.Chat, app.Events = chat, rec
	app.Flags = &recordingFlags{}

	for i := range standingBudget + 5 {
		app.runCommand(context.Background(), newTestUser(fmt.Sprintf("viewer%d", i)), "!help")
	}
	app.runCommand(context.Background(), newTestUser("late"), "!nope")
	app.runCommand(context.Background(), &users.User{Username: "amod", Moderator: true}, "!help")

	// standingBudget replies, one notice, the mod's reply.
	if len(chat.Says) != standingBudget+2 {
		t.Errorf("says = %d, want %d", len(chat.Says), standingBudget+2)
	}
	if got := chat.Says[standingBudget]; got != slowDownMsg {
		t.Errorf("first line past the budget = %q, want the slow-down notice", got)
	}
	if len(rec.Refusals) != 0 {
		t.Errorf("refusals = %+v, want none", rec.Refusals)
	}
}

// No-replies runs a viewer's command (its event row lands) without answering,
// on chat or the reply overlay; a mod is still answered. Off, the viewer is.
func TestRunCommand_NoRepliesSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		app.repliesOnScreen = true
		chat := &recordingChat{}
		rec := &recordingEvents{}
		overlay := &recordingOnscreens{}
		app.Chat, app.Events, app.Onscreens = chat, rec, overlay
		app.Flags = &recordingFlags{Set: map[string]bool{noRepliesFlagKey: on}}

		ctx := withAsker(context.Background(), "viewer")
		app.runCommand(ctx, newTestUser("viewer"), "!help")

		want := map[bool]int{true: 0, false: 1}[on]
		if len(chat.Says) != want || len(overlay.Calls) != want {
			t.Errorf("no-replies %v: says=%v overlay=%v, want %d each", on, chat.Says, overlay.Calls, want)
		}
		if len(rec.Runs) != 1 {
			t.Errorf("no-replies %v: runs = %d, want the command to still run", on, len(rec.Runs))
		}
		app.runCommand(context.Background(), &users.User{Username: "amod", Moderator: true}, "!help")
		if len(chat.Says) != want+1 {
			t.Errorf("no-replies %v: a mod got %d replies, want 1", on, len(chat.Says)-want)
		}
	}
}

// Skip-chat-log keeps ordinary chat out of chat_lines while a command's line
// is still stored and the command still runs. Off, every line is stored.
func TestHandleMessage_SkipChatLogSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		app.Platform = platformYouTube // no login step, so no database
		app.indexCommands()
		chat := &recordingChat{}
		rec := &recordingEvents{}
		app.Chat, app.Events = chat, rec
		app.Flags = &recordingFlags{Set: map[string]bool{skipChatLogFlagKey: on}}

		app.HandleMessage(context.Background(), IncomingMessage{User: "viewer", Text: "nice stream"})
		app.HandleMessage(context.Background(), IncomingMessage{User: "viewer", Text: "!help"})

		if want := map[bool]int{true: 1, false: 2}[on]; len(rec.Lines) != want {
			t.Errorf("skip %v: chat lines = %+v, want %d", on, rec.Lines, want)
		}
		if len(rec.Lines) == 0 || rec.Lines[len(rec.Lines)-1].Text != "!help" {
			t.Errorf("skip %v: the command's line was not stored: %+v", on, rec.Lines)
		}
		if len(chat.Says) != 1 {
			t.Errorf("skip %v: says = %v, want the command answered", on, chat.Says)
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

// No-names keeps viewer names off the overlay: the warp plays uncredited and a
// miles board stays in chat. Off, both reach the overlay.
func TestNoNamesOnScreenSwitch(t *testing.T) {
	for _, on := range []bool{true, false} {
		app := newTestApp(video.Video{})
		overlay := &recordingOnscreens{}
		app.Onscreens = overlay
		app.Flags = &recordingFlags{Set: map[string]bool{noNamesFlagKey: on, timewarpCreditFlagKey: true}}

		app.showTimewarpOverlay(context.Background(), "viewer")
		app.monthlyMilesLeaderboardCmd(context.Background(), newTestUser("viewer"), nil)

		want := map[bool][]string{
			true:  {`ShowTimewarp("")`},
			false: {`ShowTimewarp("viewer")`, `ShowLeaderboard("Month Miles", 0 rows)`},
		}[on]
		if fmt.Sprint(overlay.Calls) != fmt.Sprint(want) {
			t.Errorf("no-names %v: overlay = %v, want %v", on, overlay.Calls, want)
		}
	}
}

// Chat the bot answers without being addressed ("hi everyone" matches !hello's
// bare alias) spends neither switch: a room greeting a raid leaves the whole
// budget for commands, and a viewer's hello does not cool down their command.
func TestRunCommand_BareWordChatSpendsNoBudgetOrCooldown(t *testing.T) {
	app := newTestApp(video.Video{})
	chat := &recordingChat{}
	app.Chat, app.Events = chat, &recordingEvents{}
	app.Flags = &recordingFlags{Set: map[string]bool{commandBudgetFlagKey: true, userCooldownFlagKey: true}}

	for i := range channelBudget {
		app.runCommand(context.Background(), newTestUser(fmt.Sprintf("greeter%d", i)), "hi everyone")
	}
	before := len(chat.Says)
	app.runCommand(context.Background(), newTestUser("greeter0"), "!help")
	if len(chat.Says) != before+1 {
		t.Errorf("!help after %d greetings got %d replies, want 1", channelBudget, len(chat.Says)-before)
	}
}

// $miles_leader names the top of the month's board, and is withdrawn (an empty
// value) when the board is empty or the no-names switch is on.
func TestPublishMilesLeader(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rows    [][]string
		noNames bool
		want    string
	}{
		{"leader", [][]string{{"viewer", "12.3"}}, false, `SetRotatorVar("miles_leader", "viewer")`},
		{"empty board", nil, false, `SetRotatorVar("miles_leader", "")`},
		{"no-names", [][]string{{"viewer", "12.3"}}, true, `SetRotatorVar("miles_leader", "")`},
	} {
		app := newTestApp(video.Video{})
		overlay := &recordingOnscreens{}
		app.Onscreens = overlay
		app.Scoreboards = &recordingScoreboards{Miles: tc.rows}
		app.Flags = &recordingFlags{Set: map[string]bool{noNamesFlagKey: tc.noNames}}

		app.PublishMilesLeader(context.Background())

		if fmt.Sprint(overlay.Calls) != fmt.Sprint([]string{tc.want}) {
			t.Errorf("%s: overlay = %v, want [%s]", tc.name, overlay.Calls, tc.want)
		}
	}
}

// The new-here switch publishes the overlay's explainer while it is on and
// withdraws it (an empty value) when it is off.
func TestPublishNewHere(t *testing.T) {
	for on, want := range map[bool]string{
		true:  fmt.Sprintf("SetRotatorVar(%q, %q)", "new_here", newHereOverlay),
		false: `SetRotatorVar("new_here", "")`,
	} {
		app := newTestApp(video.Video{})
		overlay := &recordingOnscreens{}
		app.Onscreens = overlay
		app.Flags = &recordingFlags{Set: map[string]bool{newHereFlagKey: on}}

		app.PublishNewHere(context.Background())

		if fmt.Sprint(overlay.Calls) != fmt.Sprint([]string{want}) {
			t.Errorf("on=%v: overlay = %v, want [%s]", on, overlay.Calls, want)
		}
	}
}

// The chat explainer is silent with the switch off, and names !guess only
// where that command exists.
func TestSayNewHere(t *testing.T) {
	for _, tc := range []struct {
		platform string
		on       bool
		want     []string
	}{
		{platformTwitch, false, nil},
		{platformTwitch, true, []string{newHereChat + newHereGuessHint}},
		{platformYouTube, true, []string{newHereChat}},
	} {
		app := newTestApp(video.Video{})
		chat := &recordingChat{}
		app.Chat = chat
		app.Platform = tc.platform
		app.Flags = &recordingFlags{Set: map[string]bool{newHereFlagKey: tc.on}}

		app.SayNewHere(context.Background())

		if fmt.Sprint(chat.Says) != fmt.Sprint(tc.want) {
			t.Errorf("%s on=%v: says = %v, want %v", tc.platform, tc.on, chat.Says, tc.want)
		}
	}
}
