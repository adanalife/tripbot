package chatbot

import (
	"context"
	"testing"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/viewstats"
)

// emptyChatters is a ChatterSource with nobody in chat.
type emptyChatters struct{}

func (emptyChatters) UpdateChatters()               {}
func (emptyChatters) Chatters() map[string]struct{} { return nil }
func (emptyChatters) ChatterCount() int             { return 0 }
func (emptyChatters) IsSubscriber(string) bool      { return false }
func (emptyChatters) SubscriberTier(string) int     { return 0 }
func (emptyChatters) IsFollower(string) bool        { return false }
func (emptyChatters) UpdateAudience()               {}
func (emptyChatters) Audience() viewstats.Audience  { return viewstats.Audience{} }

// The command path holds a copy of the viewer's session entry, so the
// production adapter has to carry a reveal's cooldown to the live entry: the
// viewer's next message reads that one.
func TestRealSessions_SetLastLocationTimeReachesTheLiveSession(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()
	s := users.New(&c.TripbotConfig{Environment: "testing", Platform: "twitch", ChannelName: "test"}, emptyChatters{})
	adapter := NewSessionsAdapter("twitch", s)

	u := adapter.LoginIfNecessary(ctx, "peeker")
	if u.ID == 0 || !u.HasGuessCommandAvailable(ctx, time.Time{}) {
		t.Fatalf("fresh login = %+v; want a persisted user free to guess", u)
	}
	adapter.SetLastLocationTime(&u)

	live := adapter.LoginIfNecessary(ctx, "peeker")
	if live.HasGuessCommandAvailable(ctx, time.Time{}) {
		t.Fatal("!guess allowed on the live session straight after a reveal")
	}
}
