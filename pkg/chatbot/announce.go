package chatbot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/instrumentation"
)

// airing is the clip on screen and the playhead into it, for stamping an
// event. Current() is the cached notion of what's playing — no I/O, because
// recording an event must not cost a round-trip to playout. An instance with
// no video source returns the zero Airing.
func (a *App) airing() events.Airing {
	if a.Video == nil {
		return events.Airing{}
	}
	secs := a.Video.CurrentProgress().Seconds()
	return events.Airing{VideoID: a.Video.Current().ID, TsSec: &secs}
}

// AnnounceNewFollower says a thank-you to a new follower in chat, logs a
// follow event stamped with the airing clip (the durable rows behind
// "followers gained"), and publishes a
// follow event to the console, carrying the follower's public profile when the
// platform gives one. Wired from pkg/eventsub on channel.follow v2 events.
// The quiet-follows switch skips only the thank-you.
func (a *App) AnnounceNewFollower(username string) {
	if !a.emergency(context.Background(), quietFollowsFlagKey) {
		a.sayBackground(fmt.Sprintf("Thank you for the follow, @%s; type !commands in chat to see what you can do", username))
		instrumentation.Announcements.Inc(a.Platform, "follow")
	}
	if err := a.Events.Follow(context.Background(), username, a.airing()); err != nil {
		slog.ErrorContext(context.Background(), "error creating follow event", "err", err)
	}
	ev := eventbus.SubscriberEvent{
		Platform: a.Platform,
		Kind:     "follow",
		Username: username,
	}
	// The profile is read last, so a slow lookup delays only the console's
	// copy. shortcut: looks up the lowercased display name, which is the login
	// for all but localized names; pass the event's login through if those
	// followers matter.
	login := strings.ToLower(username)
	if p, ok := a.Twitch.Profile(login); ok {
		ev.Followers = &p.Followers
		ev.BroadcasterType = p.BroadcasterType
		ev.AvatarURL = p.ProfileImageURL
		if !p.CreatedAt.IsZero() {
			ev.AccountCreatedAt = p.CreatedAt.UTC().Format(time.RFC3339)
		}
	}
	// What the follower has already done here: a viewer the bot has never
	// seen has no row, and sends neither field.
	if u, err := a.Sessions.Find(context.Background(), login); err == nil {
		ev.Miles = a.Sessions.CurrentMiles(context.Background(), u)
	}
	ev.Guesses, ev.GuessesCorrect = a.Events.GuessRecord(context.Background(), a.Platform, login)
	eventbus.EmitSubscriberEvent(context.Background(), a.Cfg.Environment, ev)
}

// AnnounceSubscriber says a thank-you to a new subscriber, gives every
// currently-logged-in viewer +1 mile, announces the bonus, and logs a
// subscribe event stamped with the airing clip (opening the viewer's
// subscribed interval). Wired from
// pkg/eventsub on channel.subscribe events.
//
// Gift recipients (isGift true) only get the subscribe event. Twitch fires
// channel.subscribe once per recipient, so a 50-gift bomb shouted per
// recipient would be 100 bot lines, past the 20-per-30s limit a non-mod bot
// gets, and 50 separate mile grants. The gifter's channel.subscription.gift
// carries the count, and AnnounceGiftSub celebrates the whole bomb once, both
// in chat and on the console. tier rides along for the console's badge.
func (a *App) AnnounceSubscriber(username string, isGift bool, tier string) {
	if err := a.Events.Subscribe(context.Background(), username, a.airing()); err != nil {
		slog.ErrorContext(context.Background(), "error creating subscribe event", "err", err)
	}
	if isGift {
		return
	}
	a.Chat.Say(fmt.Sprintf("Thank you for the sub, @%s; enjoy your !bonusmiles bleedPurple", username))
	a.Sessions.GiveEveryoneMiles(1.0)
	a.Chat.Say(fmt.Sprintf("The %d current viewers have been given a bonus mile, too HolidayPresent", a.Sessions.LoggedInCount()))
	instrumentation.Announcements.Inc(a.Platform, "sub")
	eventbus.EmitSubscriberEvent(context.Background(), a.Cfg.Environment, eventbus.SubscriberEvent{
		Platform: a.Platform,
		Kind:     "sub",
		Username: username,
		Tier:     tier,
	})
}

// giftWallMax caps the emote wall on a gift-bomb thank-you, keeping the line
// well inside Twitch's 500-character message limit.
const giftWallMax = 25

// giftWall is the emote run that sizes a gift thank-you to the gift: one
// HolidayPresent per sub gifted, up to giftWallMax.
func giftWall(count int) string {
	return strings.TrimSpace(strings.Repeat("HolidayPresent ", min(max(count, 1), giftWallMax)))
}

// AnnounceGiftSub celebrates a gift once for the whole batch: a thank-you
// sized to the gift with an emote wall, one mile per sub gifted to every
// logged-in viewer (what a +1 per recipient would total, in one grant and one
// line), and a gift event to the console. count is how many subs
// were gifted in this event; gifter is empty (and isAnonymous true) for an
// anonymous gift. Wired from pkg/eventsub on channel.subscription.gift events.
// The recipients' subscribe events land separately and quietly (see
// AnnounceSubscriber).
func (a *App) AnnounceGiftSub(gifter string, count int, tier string, isAnonymous bool) {
	who := "an anonymous gifter"
	if !isAnonymous {
		who = "@" + gifter
	}
	subs := "a sub"
	if count != 1 {
		subs = fmt.Sprintf("%d subs", count)
	}
	a.Chat.Say(fmt.Sprintf("Thank you to %s for gifting %s! bleedPurple %s", who, subs, giftWall(count)))
	if count > 0 {
		a.Sessions.GiveEveryoneMiles(float32(count))
		miles := "a bonus mile"
		if count != 1 {
			miles = fmt.Sprintf("%d bonus miles", count)
		}
		a.Chat.Say(fmt.Sprintf("The %d current viewers have been given %s, too HolidayPresent", a.Sessions.LoggedInCount(), miles))
	}
	// One per gift event, not per sub gifted: this counts shouts, and a
	// mass-gift gets a single one.
	instrumentation.Announcements.Inc(a.Platform, "gift")
	eventbus.EmitSubscriberEvent(context.Background(), a.Cfg.Environment, eventbus.SubscriberEvent{
		Platform:    a.Platform,
		Kind:        "gift",
		Username:    gifter,
		Tier:        tier,
		GiftCount:   count,
		IsAnonymous: isAnonymous,
	})
}

// AnnounceCheer thanks a viewer for cheering bits. The cheer's message is not
// repeated: the bot never echoes viewer text. Wired from pkg/eventsub on
// channel.cheer events; username is empty (and isAnonymous true) for an
// anonymous cheer.
func (a *App) AnnounceCheer(username string, bits int, isAnonymous bool) {
	who := "anonymous cheerer"
	if !isAnonymous && username != "" {
		who = "@" + username
	}
	amount := fmt.Sprintf("%d bits", bits)
	if bits == 1 {
		amount = "1 bit"
	}
	a.Chat.Say(fmt.Sprintf("Thank you for the %s, %s! bleedPurple", amount, who))
	instrumentation.Announcements.Inc(a.Platform, "cheer")
}

// AnnounceWatchStreak publishes a viewer's shared watch streak to the console,
// which draws it in the chat panel. Nothing is said in chat: Twitch already
// shows the notice there. Wired from pkg/eventsub on channel.chat.notification
// events of the watch_streak kind.
func (a *App) AnnounceWatchStreak(username string, streak int, message string) {
	instrumentation.Announcements.Inc(a.Platform, "watch_streak")
	eventbus.EmitSubscriberEvent(context.Background(), a.Cfg.Environment, eventbus.SubscriberEvent{
		Platform: a.Platform,
		Kind:     "watch_streak",
		Username: username,
		Streak:   streak,
		Message:  message,
	})
}

// AnnounceResub thanks a returning subscriber who shared their resub in chat
// and publishes a resub event to the console. cumulativeMonths is their total
// months subscribed, streakMonths their consecutive run (0 when the viewer
// hides it), and message the note they typed. Wired from pkg/eventsub on
// channel.subscription.message events — channel.subscribe does not fire for
// resubs, so this is the only signal. No subscribed-interval event is logged:
// the viewer was already subscribed, so no interval opens.
func (a *App) AnnounceResub(username string, cumulativeMonths, streakMonths int, tier, message string) {
	if cumulativeMonths > 0 {
		a.Chat.Say(fmt.Sprintf("Thank you for the %d-month resub, @%s bleedPurple", cumulativeMonths, username))
	} else {
		a.Chat.Say(fmt.Sprintf("Thank you for the resub, @%s bleedPurple", username))
	}
	instrumentation.Announcements.Inc(a.Platform, "resub")
	eventbus.EmitSubscriberEvent(context.Background(), a.Cfg.Environment, eventbus.SubscriberEvent{
		Platform: a.Platform,
		Kind:     "resub",
		Username: username,
		Tier:     tier,
		Months:   cumulativeMonths,
		Streak:   streakMonths,
		Message:  message,
	})
}

// RecordUnsubscribe logs a subscription-end event so a viewer's subscribed
// interval has a close (the real lapse/cancel from Twitch, not a guessed
// expiry). No chat shout — unsubs aren't announced. Wired from pkg/eventsub
// on channel.subscription.end events.
func (a *App) RecordUnsubscribe(username string, isGift bool, tier string) {
	_ = isGift
	_ = tier
	if err := a.Events.Unsubscribe(context.Background(), username); err != nil {
		slog.ErrorContext(context.Background(), "error creating unsubscribe event", "err", err)
	}
}

// raidFoldWindow is how soon a second raid from the same channel counts as
// the same raid: a raider whose first raid looked like it failed on their end
// sends it again within a minute or two, and one thank-you covers both.
const raidFoldWindow = 5 * time.Minute

// RecordRaid thanks the raiding channel in chat, publishes a raid event to the
// console (the chat line, the TV banner, the push), and logs a raid event
// stamped with the airing clip and playhead, so audience rollups can separate
// a raid's viewer spike from footage that genuinely draws viewers. Wired from
// pkg/eventsub on channel.raid events. A repeat raid from the same channel
// inside raidFoldWindow is still logged but neither thanked nor published
// again.
func (a *App) RecordRaid(from string, viewers int) {
	ctx := context.Background()
	now := time.Now()
	a.raidMu.Lock()
	repeat := from == a.lastRaidFrom && now.Sub(a.lastRaidAt) < raidFoldWindow
	a.lastRaidFrom, a.lastRaidAt = from, now
	a.raidMu.Unlock()
	if !repeat {
		a.Chat.Say(fmt.Sprintf("Thank you for the raid, @%s; welcome to all %d raider(s) bleedPurple", from, viewers))
		instrumentation.Announcements.Inc(a.Platform, "raid")
		eventbus.EmitSubscriberEvent(ctx, a.Cfg.Environment, eventbus.SubscriberEvent{
			Platform: a.Platform,
			Kind:     "raid",
			Username: from,
		})
	}
	r := events.Raid{From: from, Viewers: viewers}
	// Current() is the cached notion of what's playing — no I/O, because
	// recording a raid must not cost a round-trip to playout.
	if a.Video != nil {
		r.VideoID = a.Video.Current().ID
		secs := a.Video.CurrentProgress().Seconds()
		r.TsSec = &secs
	}
	if err := a.Events.Raided(ctx, r); err != nil {
		slog.ErrorContext(ctx, "error creating raid event", "err", err, "from", from)
	}
}

// IncomingSubscription is one viewer's paid subscription from a gateway-wired
// platform (a YouTube channel membership). Months is their total months
// subscribed and is 0 for a first subscription; Gift is true when someone else
// paid for it; Message is the note a returning member attached.
type IncomingSubscription struct {
	User    string
	UserID  string
	Level   string
	Months  int
	Gift    bool
	Message string
}

// HandleGatewaySubscription announces a subscription the gateway reported the
// way the same event is announced from Twitch: a returning member (Months set)
// as a resub, anyone else as a new subscriber, quietly when it was gifted,
// since the gifter's purchase is thanked as a gift. The level rides as the
// tier. A viewer on the ignore list is skipped, so the bot never says their
// name.
func (a *App) HandleGatewaySubscription(ctx context.Context, sub IncomingSubscription) {
	slog.InfoContext(ctx, "received subscription", "username", sub.User, "level", sub.Level,
		"months", sub.Months, "gift", sub.Gift, "platform", a.platform())
	if a.Ignores != nil && a.Ignores.Ignored(sub.UserID, sub.User) {
		return
	}
	if sub.Months > 0 {
		a.AnnounceResub(sub.User, sub.Months, 0, sub.Level, sub.Message)
		return
	}
	a.AnnounceSubscriber(sub.User, sub.Gift, sub.Level)
}
