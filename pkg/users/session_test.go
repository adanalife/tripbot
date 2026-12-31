package users

import (
	"context"
	"errors"
	"github.com/adanalife/tripbot/pkg/viewstats"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/adanalife/tripbot/pkg/scoreboards"
	"github.com/google/uuid"
)

// TestSessions_ConcurrentAccess hammers the session map and the leaderboard
// cache from multiple goroutines, mirroring production: the UpdateLeaderboard
// cron rebuilds the board while command dispatch reads it and the inbound
// chat handlers poke the login map. Under -race this fails if Sessions loses its
// locking.
func TestSessions_ConcurrentAccess(t *testing.T) {
	const iterations = 50

	db := testdb.New(t)
	seedUsers(t, db, User{Username: "alice", Miles: 100})

	s := New(testConf, noopChatterSource{})
	s.loggedIn["alice"] = &User{Username: "alice", Miles: 100, LoggedIn: time.Now()}

	ctx := context.Background()
	var wg sync.WaitGroup
	for _, fn := range []func(){
		func() { s.UpdateLeaderboard(ctx) },
		func() { _ = s.LifetimeLeaderboard() },
		func() { s.GiveEveryoneMiles(0.1) },
		func() { _ = s.isLoggedIn("alice") },
		func() { _ = s.LoggedInCount() },
		func() { s.LogoutIfNecessary(ctx, "ghost") },
		func() { s.CheckpointMiles(ctx) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				fn()
			}
		}()
	}
	wg.Wait()
}

// A login creates the DB row, counts the visit, and records a login event
// carrying the session ID that the eventual logout pairs with.
func TestLoginIfNecessary_PersistsVisitAndEvent(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	user := s.LoginIfNecessary(ctx, "arrival")
	if user.ID == 0 {
		t.Fatal("expected a persisted user")
	}

	stored, err := Find(ctx, testConf.Platform, "arrival")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	// create() opens with one visit; login() counts this one on top.
	if stored.NumVisits != 2 {
		t.Errorf("expected NumVisits=2 after login, got %d", stored.NumVisits)
	}

	var loginEvents []events.Event
	if err := db.Where("username = ? AND event = ?", "arrival", "login").Find(&loginEvents).Error; err != nil {
		t.Fatalf("reading events: %v", err)
	}
	if len(loginEvents) != 1 {
		t.Fatalf("expected 1 login event, got %d", len(loginEvents))
	}
	if loginEvents[0].SessionID != user.sessionID {
		t.Errorf("login event session_id %v does not match the session's %v",
			loginEvents[0].SessionID, user.sessionID)
	}

	// An already-logged-in user is not logged in twice.
	if again := s.LoginIfNecessary(ctx, "arrival"); again.sessionID != user.sessionID {
		t.Error("expected the existing session to be reused")
	}
	if s.LoggedInCount() != 1 {
		t.Errorf("expected 1 logged-in user, got %d", s.LoggedInCount())
	}
}

// A FindOrCreate failure degrades to "not logged in this tick" rather than
// breaking the interaction: login still hands back a User, leaves the session
// map untouched so nothing un-saveable gets cached, and lets the next tick
// succeed once the DB is reachable again.
func TestLogin_SelfHealsAfterFindOrCreateFailure(t *testing.T) {
	db := testdb.New(t)
	seedUsers(t, db, User{Username: "flaky", Miles: 3})

	s := New(testConf, noopChatterSource{})

	// A canceled context stands in for a transient DB outage.
	failing, cancel := context.WithCancel(context.Background())
	cancel()

	user := s.LoginIfNecessary(failing, "flaky")
	if user.ID != 0 {
		t.Errorf("expected a zero User for an unreachable DB, got %+v", user)
	}
	if _, ok := s.get("flaky"); ok {
		t.Error("an un-saveable user must not be cached in the session")
	}
	if s.LoggedInCount() != 0 {
		t.Errorf("expected nobody logged in, got %d", s.LoggedInCount())
	}

	// The next tick retries and recovers.
	ctx := context.Background()
	recovered := s.LoginIfNecessary(ctx, "flaky")
	if recovered.ID == 0 {
		t.Fatal("expected the retry to find the existing row")
	}
	if recovered.Miles != 3 {
		t.Errorf("expected the seeded miles, got %v", recovered.Miles)
	}
	if _, ok := s.get("flaky"); !ok {
		t.Error("expected the recovered user to be logged in")
	}
}

// Logging out banks the session's miles to the users row, drops the user from
// the session, and closes the pairing with a logout event.
func TestLogoutIfNecessary_BanksMilesAndClosesSession(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	user := s.LoginIfNecessary(ctx, "departure")
	// Backdate the login so the session banks a non-zero mileage:
	// 0.1mi/3min means ~20 miles for ten hours in chat.
	s.mu.Lock()
	s.loggedIn["departure"].LoggedIn = time.Now().Add(-10 * time.Hour)
	s.mu.Unlock()

	s.LogoutIfNecessary(ctx, "departure")

	if s.LoggedInCount() != 0 {
		t.Errorf("expected an empty session after logout, got %d", s.LoggedInCount())
	}
	stored, err := Find(ctx, testConf.Platform, "departure")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if stored.Miles < 15 || stored.Miles > 25 {
		t.Errorf("expected ~20 session miles banked, got %v", stored.Miles)
	}

	var logoutEvents []events.Event
	if err := db.Where("username = ? AND event = ?", "departure", "logout").Find(&logoutEvents).Error; err != nil {
		t.Fatalf("reading events: %v", err)
	}
	if len(logoutEvents) != 1 {
		t.Fatalf("expected 1 logout event, got %d", len(logoutEvents))
	}
	if logoutEvents[0].SessionID != user.sessionID {
		t.Errorf("logout event does not pair with the login session ID")
	}
	// No sub-grants and not a subscriber, so the bonus column stays NULL.
	if logoutEvents[0].ExtraMilesEarned != nil {
		t.Errorf("expected extra_miles_earned NULL, got %v", *logoutEvents[0].ExtraMilesEarned)
	}
}

// Community sub-grants are unreconstructable from the login/logout pairing, so
// logout records them on the event as extra_miles_earned.
func TestLogout_RecordsGiftedMilesAsExtra(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "gifted")
	s.GiveEveryoneMiles(5)
	s.LogoutIfNecessary(ctx, "gifted")

	var logoutEvents []events.Event
	if err := db.Where("username = ? AND event = ?", "gifted", "logout").Find(&logoutEvents).Error; err != nil {
		t.Fatalf("reading events: %v", err)
	}
	if len(logoutEvents) != 1 {
		t.Fatalf("expected 1 logout event, got %d", len(logoutEvents))
	}
	if logoutEvents[0].ExtraMilesEarned == nil || *logoutEvents[0].ExtraMilesEarned != 5 {
		t.Errorf("expected extra_miles_earned=5, got %v", logoutEvents[0].ExtraMilesEarned)
	}
}

// CorrectMiles applies a manual delta and persists it, whether or not the user
// is currently in chat. A correction that can't be persisted comes back as an
// error rather than a total — the caller keys off that to skip both the chat
// reply and the correction event.
func TestCorrectMiles(t *testing.T) {
	t.Run("logged-out user is corrected in the DB", func(t *testing.T) {
		db := testdb.New(t)
		ctx := context.Background()
		seedUsers(t, db, User{Username: "offline", Miles: 10})

		s := New(testConf, noopChatterSource{})
		got, _, err := s.CorrectMiles(ctx, "offline", -4)
		if err != nil {
			t.Fatalf("CorrectMiles: %v", err)
		}
		if got != 6 {
			t.Errorf("expected 6 miles returned, got %v", got)
		}

		stored, err := Find(ctx, testConf.Platform, "offline")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if stored.Miles != 6 {
			t.Errorf("expected 6 miles persisted, got %v", stored.Miles)
		}
	})

	t.Run("an unpersistable correction returns the error, not a total", func(t *testing.T) {
		db := testdb.New(t)
		seedUsers(t, db, User{Username: "unreadable", Miles: 10})

		// A canceled context is the cheapest real query failure: the row
		// exists, so FindOrCreate can only be failing on the lookup.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		s := New(testConf, noopChatterSource{})
		got, _, err := s.CorrectMiles(ctx, "unreadable", -4)
		if !errors.Is(err, ErrLookupFailed) {
			t.Fatalf("want ErrLookupFailed, got %v", err)
		}
		if got != 0 {
			t.Errorf("a dropped correction must not report a total, got %v", got)
		}

		stored, err := Find(context.Background(), testConf.Platform, "unreadable")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if stored.Miles != 10 {
			t.Errorf("expected the stored miles untouched, got %v", stored.Miles)
		}
	})

	t.Run("logged-in user's live copy is corrected too", func(t *testing.T) {
		testdb.New(t)
		ctx := context.Background()

		s := New(testConf, noopChatterSource{})
		s.LoginIfNecessary(ctx, "online")
		if _, _, err := s.CorrectMiles(ctx, "online", 12); err != nil {
			t.Fatalf("CorrectMiles: %v", err)
		}

		live, ok := s.get("online")
		if !ok {
			t.Fatal("expected the user to still be logged in")
		}
		if live.Miles != 12 {
			t.Errorf("expected the live copy corrected, got %v", live.Miles)
		}
		stored, err := Find(ctx, testConf.Platform, "online")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if stored.Miles != 12 {
			t.Errorf("expected 12 miles persisted, got %v", stored.Miles)
		}
	})

	t.Run("the monthly scoreboard moves with the lifetime total", func(t *testing.T) {
		db := testdb.New(t)
		ctx := context.Background()
		seedUsers(t, db, User{Username: "restored", Miles: 100})

		s := New(testConf, noopChatterSource{})
		s.CorrectMiles(ctx, "restored", 20)

		stored, err := Find(ctx, testConf.Platform, "restored")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if stored.Miles != 120 {
			t.Errorf("expected 120 lifetime miles, got %v", stored.Miles)
		}
		if got := stored.GetScore(ctx, scoreboards.CurrentMilesScoreboard()); got != 20 {
			t.Errorf("expected 20 miles on the monthly board, got %v", got)
		}
	})

	t.Run("a clawback larger than the month is clamped at zero", func(t *testing.T) {
		db := testdb.New(t)
		ctx := context.Background()
		seedUsers(t, db, User{Username: "clawback", Miles: 500})

		s := New(testConf, noopChatterSource{})
		// 5 of this month's miles against a 500-mile lifetime: the rest was
		// earned in earlier months, so the month can only give back what it has.
		s.CorrectMiles(ctx, "clawback", 5)
		s.CorrectMiles(ctx, "clawback", -50)

		stored, err := Find(ctx, testConf.Platform, "clawback")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if stored.Miles != 455 {
			t.Errorf("expected the full -50 off the lifetime total, got %v", stored.Miles)
		}
		if got := stored.GetScore(ctx, scoreboards.CurrentMilesScoreboard()); got != 0 {
			t.Errorf("expected the monthly board floored at 0, got %v", got)
		}
	})

	t.Run("a clawback larger than the lifetime total is clamped at zero", func(t *testing.T) {
		db := testdb.New(t)
		ctx := context.Background()
		seedUsers(t, db, User{Username: "overdrawn", Miles: 30})

		s := New(testConf, noopChatterSource{})
		total, applied, err := s.CorrectMiles(ctx, "overdrawn", -50)
		if err != nil {
			t.Fatalf("CorrectMiles: %v", err)
		}
		if total != 0 || applied != -30 {
			t.Errorf("got total %v applied %v, want 0 and -30", total, applied)
		}
		stored, err := Find(ctx, testConf.Platform, "overdrawn")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if stored.Miles != 0 {
			t.Errorf("expected 0 miles persisted, got %v", stored.Miles)
		}
	})

	t.Run("a balance already below zero is not credited by a clawback", func(t *testing.T) {
		db := testdb.New(t)
		ctx := context.Background()
		seedUsers(t, db, User{Username: "negative", Miles: -5})

		s := New(testConf, noopChatterSource{})
		total, applied, err := s.CorrectMiles(ctx, "negative", -10)
		if err != nil {
			t.Fatalf("CorrectMiles: %v", err)
		}
		if total != -5 || applied != 0 {
			t.Errorf("got total %v applied %v, want -5 and 0", total, applied)
		}
	})
}

func TestClampClawback(t *testing.T) {
	for _, tc := range []struct{ balance, delta, want float32 }{
		{100, 20, 20},   // a credit is never clamped
		{100, -20, -20}, // a clawback within the balance lands whole
		{30, -50, -30},  // a larger one removes exactly the balance
		{0, -10, 0},     // nothing to remove
		{-5, -10, 0},    // a negative balance must not turn into a credit
		{-5, 10, 10},    // a credit to a negative balance lands whole
	} {
		if got := clampClawback(tc.balance, tc.delta); got != tc.want {
			t.Errorf("clampClawback(%v, %v) = %v, want %v", tc.balance, tc.delta, got, tc.want)
		}
	}
}

// CheckpointMiles banks the session's accrual mid-session so a crash can't take
// it, and the banked miles are then neither double-counted by the live totals
// nor re-banked by the eventual logout.
func TestCheckpointMiles(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "parked")
	// ten hours in chat at 0.1mi/3min is ~20 miles accrued but unbanked
	s.mu.Lock()
	s.loggedIn["parked"].LoggedIn = time.Now().Add(-10 * time.Hour)
	s.mu.Unlock()

	live, _ := s.get("parked")
	before := s.CurrentMonthlyMiles(ctx, live)

	s.CheckpointMiles(ctx)

	stored, err := Find(ctx, testConf.Platform, "parked")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if stored.Miles < 15 || stored.Miles > 25 {
		t.Errorf("expected ~20 miles banked to the DB, got %v", stored.Miles)
	}
	if score := stored.GetScore(ctx, scoreboards.CurrentMilesScoreboard()); score < 15 || score > 25 {
		t.Errorf("expected ~20 miles banked to the monthly scoreboard, got %v", score)
	}

	// The reported totals don't move: what the checkpoint added to the DB it
	// subtracted from the in-flight half.
	live, _ = s.get("parked")
	if after := s.CurrentMonthlyMiles(ctx, live); after-before > 0.1 || before-after > 0.1 {
		t.Errorf("monthly miles moved across the checkpoint: %v -> %v", before, after)
	}
	// An other-user lookup reads a fresh DB row, which must not re-count them.
	if after := s.CurrentMonthlyMiles(ctx, stored); after-before > 0.1 || before-after > 0.1 {
		t.Errorf("monthly miles differ for a DB-loaded copy: %v -> %v", before, after)
	}

	// A second checkpoint with no time passed banks nothing more.
	s.CheckpointMiles(ctx)
	twice, err := Find(ctx, testConf.Platform, "parked")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if twice.Miles-stored.Miles > 0.1 {
		t.Errorf("second checkpoint re-banked miles: %v -> %v", stored.Miles, twice.Miles)
	}

	// Nor does logout, which only owes the remainder.
	s.LogoutIfNecessary(ctx, "parked")
	final, err := Find(ctx, testConf.Platform, "parked")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if final.Miles-stored.Miles > 0.1 {
		t.Errorf("logout re-banked checkpointed miles: %v -> %v", stored.Miles, final.Miles)
	}
	var logoutEvents []events.Event
	if err := db.Where("username = ? AND event = ?", "parked", "logout").Find(&logoutEvents).Error; err != nil {
		t.Fatalf("reading events: %v", err)
	}
	if len(logoutEvents) != 1 {
		t.Fatalf("expected 1 logout event, got %d", len(logoutEvents))
	}
}

// A session past 24h keeps accruing miles, and writes one session_over_24h
// event however many checkpoints and the logout see it. A known bot writes
// none.
func TestLongSession(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "lurker")
	s.LoginIfNecessary(ctx, "knownbot")
	s.mu.Lock()
	s.loggedIn["lurker"].LoggedIn = time.Now().Add(-30 * time.Hour)
	s.loggedIn["knownbot"].LoggedIn = time.Now().Add(-30 * time.Hour)
	s.loggedIn["knownbot"].IsBot = true
	s.mu.Unlock()

	s.CheckpointMiles(ctx)
	s.CheckpointMiles(ctx)
	s.LogoutIfNecessary(ctx, "lurker")
	s.LogoutIfNecessary(ctx, "knownbot")

	stored, err := Find(ctx, testConf.Platform, "lurker")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	// 30h at 0.1mi/3min
	if stored.Miles < 59.9 || stored.Miles > 60.1 {
		t.Errorf("expected 60 miles, got %v", stored.Miles)
	}

	count := func(username string) int64 {
		var n int64
		if err := db.Model(&events.Event{}).Where("username = ? AND event = ?", username, "session_over_24h").Count(&n).Error; err != nil {
			t.Fatalf("counting events: %v", err)
		}
		return n
	}
	if n := count("lurker"); n != 1 {
		t.Errorf("expected 1 session_over_24h event, got %d", n)
	}
	if n := count("knownbot"); n != 0 {
		t.Errorf("expected no session_over_24h event for a known bot, got %d", n)
	}
}

// UpdateSession only logs in the chatters missing from the session, so a
// reconcile tick's work scales with arrivals rather than audience size. An
// already-logged-in chatter must not be logged in a second time: that would
// re-count the visit and emit a duplicate login event.
func TestUpdateSession_OnlyLogsInNewChatters(t *testing.T) {
	db := testdb.New(t)
	seedUsers(t, db, User{Username: "regular", NumVisits: 7})
	ctx := context.Background()

	s := New(testConf, chatterSetSource{
		recordingChatterSource: &recordingChatterSource{},
		chatters:               map[string]struct{}{"regular": {}, "newcomer": {}},
	})
	s.loggedIn["regular"] = &User{Username: "regular", Platform: testConf.Platform, NumVisits: 7, LoggedIn: time.Now()}

	s.UpdateSession(ctx)

	if !s.isLoggedIn("newcomer") {
		t.Error("expected the new chatter to be logged in")
	}
	regular, err := Find(ctx, testConf.Platform, "regular")
	if err != nil {
		t.Fatalf("finding regular: %v", err)
	}
	if regular.NumVisits != 7 {
		t.Errorf("visits = %d, want 7 (a second login would have counted another)", regular.NumVisits)
	}
}

// logout works from the live session entry, not the caller's copy: the
// UpdateSession tick and Shutdown hand it a snapshot that a checkpoint (or a
// correction) can overtake before logout runs, and saving the snapshot's miles
// would overwrite what the checkpoint banked.
func TestLogout_StaleSnapshotDoesNotUndoACheckpoint(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "overtaken")
	s.mu.Lock()
	s.loggedIn["overtaken"].LoggedIn = time.Now().Add(-10 * time.Hour)
	s.mu.Unlock()

	stale, _ := s.get("overtaken")
	s.CheckpointMiles(ctx)
	banked, err := Find(ctx, testConf.Platform, "overtaken")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}

	s.logout(ctx, stale.Username)

	final, err := Find(ctx, testConf.Platform, "overtaken")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if banked.Miles < 15 || banked.Miles-final.Miles > 0.1 {
		t.Errorf("logout undid the checkpoint: banked %v, saved %v", banked.Miles, final.Miles)
	}
}

// A logout that claims the session after a checkpoint banked it, but before the
// checkpoint wrote, saves the larger total; the checkpoint's write must not
// land on top of it and take the remainder back.
func TestCheckpointMiles_DoesNotOverwriteALaterLogout(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "leaving")
	s.mu.Lock()
	s.loggedIn["leaving"].LoggedIn = time.Now().Add(-10 * time.Hour)
	s.mu.Unlock()

	loggedOut := make(chan struct{})
	s.afterBank = func() {
		// ten more hours accrue after the checkpoint priced the session
		s.mu.Lock()
		s.loggedIn["leaving"].LoggedIn = time.Now().Add(-20 * time.Hour)
		s.mu.Unlock()
		go func() {
			s.logout(ctx, "leaving")
			close(loggedOut)
		}()
		// room for an unordered logout to finish its write first
		select {
		case <-loggedOut:
		case <-time.After(300 * time.Millisecond):
		}
	}
	s.CheckpointMiles(ctx)
	<-loggedOut

	final, err := Find(ctx, testConf.Platform, "leaving")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if want := helpers.DurationToMiles(20 * time.Hour); final.Miles < want-0.1 {
		t.Errorf("miles = %v, want %v: the checkpoint overwrote the logout's total", final.Miles, want)
	}
}

// Two logouts racing for one session (Shutdown against a reconcile tick) close
// it once: one logout event, one addition to the monthly board.
func TestLogout_TwiceClosesTheSessionOnce(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "twice")
	s.mu.Lock()
	s.loggedIn["twice"].LoggedIn = time.Now().Add(-10 * time.Hour)
	s.mu.Unlock()

	stale, _ := s.get("twice")
	s.logout(ctx, stale.Username)
	s.logout(ctx, stale.Username)

	var logoutEvents []events.Event
	if err := db.Where("username = ? AND event = ?", "twice", "logout").Find(&logoutEvents).Error; err != nil {
		t.Fatalf("reading events: %v", err)
	}
	if len(logoutEvents) != 1 {
		t.Errorf("expected 1 logout event, got %d", len(logoutEvents))
	}
	stored, err := Find(ctx, testConf.Platform, "twice")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if score := stored.GetScore(ctx, scoreboards.CurrentMilesScoreboard()); score < 15 || score > 25 {
		t.Errorf("expected ~20 miles on the monthly board once, got %v", score)
	}
}

// TestHasCommandAvailable_PersistsAcrossCopies drives the gate the way chat
// does: each message works on a fresh copy from get, so a grant only counts if
// it reaches the live session entry.
func TestHasCommandAvailable_PersistsAcrossCopies(t *testing.T) {
	s := New(testConf, noopChatterSource{})
	s.loggedIn["lurker"] = &User{Username: "lurker", lastCmd: time.Now().AddDate(0, 0, -1)}
	ctx := context.Background()

	first, _ := s.get("lurker")
	if !s.HasCommandAvailable(ctx, &first) {
		t.Fatal("first command of the day was refused")
	}
	second, _ := s.get("lurker")
	if s.HasCommandAvailable(ctx, &second) {
		t.Fatal("second command within 24h was granted")
	}
}

// The command path runs on a copy of the session entry, so a !location reveal
// has to reach the live entry for the viewer's next !guess to see it.
func TestSetLastLocationTime_PersistsAcrossCopies(t *testing.T) {
	s := New(testConf, noopChatterSource{})
	s.loggedIn["peeker"] = &User{Username: "peeker", lastLocation: time.Now().AddDate(0, 0, -1)}
	ctx := context.Background()

	first, _ := s.get("peeker")
	s.SetLastLocationTime(&first)
	second, _ := s.get("peeker")
	if second.HasGuessCommandAvailable(ctx, time.Time{}) {
		t.Fatal("!guess allowed straight after a !location reveal")
	}
}

// A reconcile tick logs every arrival in together and every departure out
// together, and each viewer ends up exactly where a one-at-a-time login and
// logout would have left them: the visit counted, the session's miles on the
// users row and the monthly board, and a login/logout pair sharing a session
// ID. A name the username column cannot hold is left out without costing the
// rest of the batch.
func TestUpdateSession_BatchesArrivalsAndDepartures(t *testing.T) {
	db := testdb.New(t)
	seedUsers(t, db, User{Username: "returning", NumVisits: 7, Miles: 3})
	ctx := context.Background()

	tooLong := strings.Repeat("x", 65)
	chatters := map[string]struct{}{"returning": {}, "brandnew": {}, tooLong: {}}
	source := chatterSetSource{recordingChatterSource: &recordingChatterSource{}, chatters: chatters}
	s := New(testConf, source)

	s.UpdateSession(ctx)

	if s.LoggedInCount() != 2 || s.isLoggedIn(tooLong) {
		t.Fatalf("expected the two storable chatters logged in, got %d", s.LoggedInCount())
	}
	for name, wantVisits := range map[string]uint16{"returning": 8, "brandnew": 2} {
		stored, err := Find(ctx, testConf.Platform, name)
		if err != nil {
			t.Fatalf("Find %s: %v", name, err)
		}
		if stored.NumVisits != wantVisits {
			t.Errorf("%s: visits = %d, want %d", name, stored.NumVisits, wantVisits)
		}
		if live, _ := s.get(name); live.ID != stored.ID || live.Miles != stored.Miles {
			t.Errorf("%s: session entry %+v does not match its row", name, live)
		}
	}
	if created, _ := Find(ctx, testConf.Platform, "brandnew"); created.FirstSeen.IsZero() || created.DateCreated.IsZero() {
		t.Errorf("a new arrival's first_seen/date_created were not stamped: %+v", created)
	}

	// ten hours in chat at 0.1mi/3min is ~20 miles each
	s.mu.Lock()
	sessionIDs := map[string]uuid.UUID{}
	for name, live := range s.loggedIn {
		live.LoggedIn = time.Now().Add(-10 * time.Hour)
		sessionIDs[name] = live.sessionID
	}
	s.mu.Unlock()

	clear(chatters)
	s.UpdateSession(ctx)

	if s.LoggedInCount() != 0 {
		t.Fatalf("expected everyone logged out, got %d", s.LoggedInCount())
	}
	for name, seeded := range map[string]float32{"returning": 3, "brandnew": 0} {
		stored, err := Find(ctx, testConf.Platform, name)
		if err != nil {
			t.Fatalf("Find %s: %v", name, err)
		}
		if earned := stored.Miles - seeded; earned < 15 || earned > 25 {
			t.Errorf("%s: expected ~20 session miles banked, got %v", name, earned)
		}
		if score := stored.GetScore(ctx, scoreboards.CurrentMilesScoreboard()); score < 15 || score > 25 {
			t.Errorf("%s: expected ~20 miles on the monthly board, got %v", name, score)
		}
		var paired []events.Event
		if err := db.Where("username = ? AND session_id = ?", name, sessionIDs[name]).Order("id").Find(&paired).Error; err != nil {
			t.Fatalf("reading events: %v", err)
		}
		if len(paired) != 2 || paired[0].Event != "login" || paired[1].Event != "logout" {
			t.Errorf("%s: expected one login and one logout on the session, got %+v", name, paired)
		}
	}
}

// A checkpoint banks every session in one pass, each with its own miles.
func TestCheckpointMiles_BanksEachSessionItsOwnMiles(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	s.LoginIfNecessary(ctx, "long")
	s.LoginIfNecessary(ctx, "short")
	s.mu.Lock()
	s.loggedIn["long"].LoggedIn = time.Now().Add(-10 * time.Hour)
	s.loggedIn["short"].LoggedIn = time.Now().Add(-5 * time.Hour)
	s.mu.Unlock()

	s.CheckpointMiles(ctx)

	for name, want := range map[string]float32{"long": 20, "short": 10} {
		stored, err := Find(ctx, testConf.Platform, name)
		if err != nil {
			t.Fatalf("Find %s: %v", name, err)
		}
		score := stored.GetScore(ctx, scoreboards.CurrentMilesScoreboard())
		if stored.Miles < want-1 || stored.Miles > want+1 || score < want-1 || score > want+1 {
			t.Errorf("%s: banked %v miles and %v on the board, want ~%v on both", name, stored.Miles, score, want)
		}
	}
}

// audienceSource is a ChatterSource whose only real answer is the audience.
type audienceSource struct {
	noopChatterSource
	audience viewstats.Audience
}

func (a audienceSource) Audience() viewstats.Audience { return a.audience }

// The audience tick writes a row only when a count was reported, and never a
// chatter total: this instance did not count chatters.
func TestSampleAudience_WritesOnlyAReportedReading(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	rows := func() (n int64, nullCount int64) {
		t.Helper()
		if err := db.Raw(`SELECT COUNT(*), COUNT(*) FILTER (WHERE count IS NULL AND viewers = 8)
			FROM viewer_samples`).Row().Scan(&n, &nullCount); err != nil {
			t.Fatalf("read viewer_samples: %v", err)
		}
		return n, nullCount
	}

	New(testConf, audienceSource{}).SampleAudience(ctx)
	if n, _ := rows(); n != 0 {
		t.Fatalf("an unreported audience wrote %d rows, want 0", n)
	}

	New(testConf, audienceSource{audience: viewstats.Audience{Count: 8, Live: true, Reported: true}}).SampleAudience(ctx)
	if n, nullCount := rows(); n != 1 || nullCount != 1 {
		t.Fatalf("rows = %d (%d with 8 viewers and no chatter total), want 1 and 1", n, nullCount)
	}
}
