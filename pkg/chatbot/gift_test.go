package chatbot

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/eventbus"
)

// The ladder must resolve every value, including one below the lowest rung —
// a gift is a gift, and a gift that silently did nothing would read as broken
// to the viewer who paid for it.
func TestEffectForResolvesEveryValue(t *testing.T) {
	for _, value := range []int{-1, 0, 1, 9, 10, 99, 100, 1_000_000} {
		if effectFor(value) == "" {
			t.Errorf("value %d resolved to no effect", value)
		}
	}
}

// effectFor takes the highest rung a gift reaches. Asserted against a local
// ladder rather than the production one so the property still holds after
// giftTiers is rebalanced (every rung is a timewarp today, which would make an
// assertion against the real table vacuous).
func TestEffectForTakesHighestRungReached(t *testing.T) {
	prev := giftTiers
	t.Cleanup(func() { giftTiers = prev })
	giftTiers = []giftTier{
		{MinValue: 0, Effect: "small"},
		{MinValue: 10, Effect: "medium"},
		{MinValue: 100, Effect: "large"},
	}

	cases := map[int]giftEffect{
		0: "small", 1: "small", 9: "small",
		10: "medium", 99: "medium",
		100: "large", 5000: "large",
	}
	for value, want := range cases {
		if got := effectFor(value); got != want {
			t.Errorf("effectFor(%d) = %q, want %q", value, got, want)
		}
	}
}

// The rungs must stay sorted ascending — effectFor walks the table in order and
// stops at the first rung above the gift's value, so an out-of-order rung would
// be unreachable.
func TestGiftTiersAreSortedAscending(t *testing.T) {
	if len(giftTiers) == 0 {
		t.Fatal("giftTiers is empty; effectFor indexes rung 0 unconditionally")
	}
	if giftTiers[0].MinValue != 0 {
		t.Errorf("first rung MinValue = %d, want 0 so every gift resolves", giftTiers[0].MinValue)
	}
	for i := 1; i < len(giftTiers); i++ {
		if giftTiers[i].MinValue <= giftTiers[i-1].MinValue {
			t.Errorf("rung %d (MinValue %d) does not exceed rung %d (MinValue %d)",
				i, giftTiers[i].MinValue, i-1, giftTiers[i-1].MinValue)
		}
	}
}

// A gift is thanked in chat by name and amount even with effects switched off,
// and a gift from an ignored viewer is not: the bot never says their name.
func TestHandleGatewayGift_ThanksTheGifterUnlessIgnored(t *testing.T) {
	app, chat, _ := subAnnounceApp(t)
	app.Ignores = ignoreFunc(func(_, username string) bool { return username == "muted" })
	ctx := context.Background()

	app.HandleGatewayGift(ctx, IncomingGift{User: "viewer", Name: "$5.00 Super Chat", Count: 1, Value: 500})
	app.HandleGatewayGift(ctx, IncomingGift{User: "combo", Name: "Rocket", Count: 3, Value: 150})
	app.HandleGatewayGift(ctx, IncomingGift{User: "plain"})
	app.HandleGatewayGift(ctx, IncomingGift{User: "muted", Name: "Rose", Count: 1})

	want := []string{
		"Thank you for the $5.00 Super Chat, @viewer!",
		"Thank you for the 3× Rocket, @combo!",
		"Thank you for the gift, @plain!",
	}
	if !slices.Equal(chat.Says, want) {
		t.Fatalf("says = %q, want %q", chat.Says, want)
	}
}

// Every gift reaches the console as a "tip" event carrying what it was and the
// comment that came with it. An ignored viewer's gift is still listed, without
// their words.
func TestHandleGatewayGift_PublishesATipToTheConsole(t *testing.T) {
	app, _, _ := subAnnounceApp(t)
	app.Ignores = ignoreFunc(func(_, username string) bool { return username == "muted" })
	rec := &recordingNATS{}
	saved := eventbus.Default
	eventbus.SetPublisher(rec)
	t.Cleanup(func() { eventbus.Default = saved })
	ctx := context.Background()

	app.HandleGatewayGift(ctx, IncomingGift{User: "viewer", Name: "$5.00 Super Chat", Count: 1, Text: "!skip this is great"})
	app.HandleGatewayGift(ctx, IncomingGift{User: "muted", Name: "Rose", Count: 3, Text: "rude words"})

	var got []eventbus.SubscriberEvent
	for _, p := range rec.Publishes {
		if p.Subject != eventbus.SubscriberEventSubject(testConf.Environment) {
			continue
		}
		var ev eventbus.SubscriberEvent
		if err := json.Unmarshal(p.Payload, &ev); err != nil {
			t.Fatalf("bad payload: %v", err)
		}
		ev.EmittedAt = ""
		got = append(got, ev)
	}
	want := []eventbus.SubscriberEvent{
		{Platform: app.platform(), Kind: "tip", Username: "viewer", GiftName: "$5.00 Super Chat", GiftCount: 1, Message: "!skip this is great"},
		{Platform: app.platform(), Kind: "tip", Username: "muted", GiftName: "Rose", GiftCount: 3},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tips = %+v, want %+v", got, want)
	}
}

// The tip names the effect the gift set off, and says nothing when the gift
// moved nothing: here the second lands while the first's warp is still playing.
func TestHandleGatewayGift_TipNamesTheEffectItFired(t *testing.T) {
	app, _, _ := subAnnounceApp(t)
	app.Flags = &recordingFlags{Set: map[string]bool{giftFlagKey: true}}
	enablePlayback(t)
	prev := lastGiftEffectTime
	lastGiftEffectTime = time.Time{}
	t.Cleanup(func() { lastGiftEffectTime = prev })
	rec := &recordingNATS{}
	saved := eventbus.Default
	eventbus.SetPublisher(rec)
	t.Cleanup(func() { eventbus.Default = saved })
	ctx := context.Background()

	app.HandleGatewayGift(ctx, IncomingGift{User: "first", Name: "Rose", Count: 1, Value: 1})
	app.HandleGatewayGift(ctx, IncomingGift{User: "second", Name: "Rose", Count: 1, Value: 1})

	effects := map[string]string{}
	for _, p := range rec.Publishes {
		if p.Subject != eventbus.SubscriberEventSubject(testConf.Environment) {
			continue
		}
		var ev eventbus.SubscriberEvent
		if err := json.Unmarshal(p.Payload, &ev); err != nil {
			t.Fatalf("bad payload: %v", err)
		}
		effects[ev.Username] = ev.Effect
	}
	want := map[string]string{"first": "timewarp", "second": ""}
	if !maps.Equal(effects, want) {
		t.Fatalf("effects = %v, want %v", effects, want)
	}
}
