package users

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/database/testdb"
	"gorm.io/gorm"
)

// Find's contract: a missing user is gorm.ErrRecordNotFound, while a real DB
// failure propagates as itself — the two must never be conflated (a transient
// DB error looking like "new user" is how duplicate rows get created).
func TestFind_NotFoundVsDBError(t *testing.T) {
	t.Run("missing user surfaces gorm.ErrRecordNotFound", func(t *testing.T) {
		testdb.New(t)

		if _, err := Find(context.Background(), testConf.Platform, "ghost"); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("want gorm.ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("DB failure propagates as itself, not as not-found", func(t *testing.T) {
		db := testdb.New(t)
		seedUsers(t, db, User{Username: "somebody", Miles: 1})

		// A canceled context is the cheapest real query failure: the row is
		// there, so a not-found return would mean the error got swallowed.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := Find(ctx, testConf.Platform, "somebody")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want the underlying DB error, got %v", err)
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatal("DB failure must not look like not-found")
		}
	})
}

// Viewer identity is per-platform: a YouTube "ghost" is a different person from
// a Twitch "ghost", so Find must not cross the platform boundary.
func TestFind_IsPlatformScoped(t *testing.T) {
	db := testdb.New(t)
	seedUsers(t, db, User{Username: "ghost", Miles: 5, Platform: "youtube"})

	if _, err := Find(context.Background(), testConf.Platform, "ghost"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("want gorm.ErrRecordNotFound for another platform's user, got %v", err)
	}
}

// A brand-new user round-trips through the DB with a real ID, this instance's
// platform, one visit, and stamped timestamps — the autoCreateTime tags are
// what keep first_seen/date_created off the 0001-01-01 zero value (#499).
func TestFindOrCreate_CreatesRow(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	user, err := FindOrCreate(ctx, testConf.Platform, "newbie")
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	if user.ID == 0 {
		t.Fatal("expected a persisted user with a real ID")
	}
	if user.Username != "newbie" || user.Platform != testConf.Platform {
		t.Errorf("unexpected identity: %+v", user)
	}
	if user.NumVisits != 1 {
		t.Errorf("expected NumVisits=1 on create, got %d", user.NumVisits)
	}
	if user.Miles != 0 || user.IsBot || user.HasDonated {
		t.Errorf("expected zeroed defaults, got %+v", user)
	}
	for name, ts := range map[string]time.Time{
		"first_seen":   user.FirstSeen,
		"last_seen":    user.LastSeen,
		"date_created": user.DateCreated,
	} {
		if ts.Year() < 2000 {
			t.Errorf("%s not stamped on insert: %v", name, ts)
		}
	}
}

// A second FindOrCreate returns the existing row rather than inserting a
// duplicate.
func TestFindOrCreate_FindsExistingRow(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	first, err := FindOrCreate(ctx, testConf.Platform, "repeat")
	if err != nil {
		t.Fatalf("first FindOrCreate: %v", err)
	}
	second, err := FindOrCreate(ctx, testConf.Platform, "repeat")
	if err != nil {
		t.Fatalf("second FindOrCreate: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("expected the same row, got %d then %d", first.ID, second.ID)
	}

	var count int64
	if err := db.Model(&User{}).Where("username = ?", "repeat").Count(&count).Error; err != nil {
		t.Fatalf("counting users: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 row for repeat, got %d", count)
	}
}

// create's contract: a failed insert surfaces as an error instead of a
// zero-or-partial User that flows onward and only turns into an anomaly later.
func TestCreate_SurfacesFailure(t *testing.T) {
	t.Run("insert failure returns an error and no partial User", func(t *testing.T) {
		testdb.New(t)

		// users.username is VARCHAR(64), so an oversized name is a
		// deterministic insert failure against the real schema.
		user, err := create(context.Background(), testConf.Platform, strings.Repeat("x", 65))
		if err == nil {
			t.Fatal("want an error from a failed insert, got nil")
		}
		if user.ID != 0 || user.Username != "" {
			t.Errorf("want a zero User alongside the error, got %+v", user)
		}
	})

	t.Run("the underlying DB error is wrapped, not replaced", func(t *testing.T) {
		testdb.New(t)

		// A canceled context is the cheapest real query failure.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := create(ctx, testConf.Platform, "doomed"); !errors.Is(err, context.Canceled) {
			t.Fatalf("want the underlying DB error, got %v", err)
		}
	})
}

// FindOrCreate's contract: both failure modes come back as a zero User plus an
// error that says which half gave up, with the DB error still reachable. A
// half-populated User must never flow onward — login() keys off a zero ID to
// skip caching an un-saveable user in the session, and save() refuses to write
// one.
func TestFindOrCreate_SurfacesFailure(t *testing.T) {
	t.Run("a failed create is tagged ErrCreateFailed", func(t *testing.T) {
		testdb.New(t)

		// users.username is VARCHAR(64), so an oversized name is a
		// deterministic insert failure against the real schema.
		got, err := FindOrCreate(context.Background(), testConf.Platform, strings.Repeat("x", 65))
		if !errors.Is(err, ErrCreateFailed) {
			t.Fatalf("want ErrCreateFailed, got %v", err)
		}
		if errors.Is(err, ErrLookupFailed) {
			t.Error("a create failure must not read as a lookup failure")
		}
		if got.ID != 0 || got.Username != "" {
			t.Errorf("want a zero User when create fails, got %+v", got)
		}
	})

	t.Run("a failed lookup is tagged ErrLookupFailed and wraps the DB error", func(t *testing.T) {
		db := testdb.New(t)
		seedUsers(t, db, User{Username: "unreadable", Miles: 1})

		// A canceled context is the cheapest real query failure: the row
		// exists, so this can only be the Find half failing.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		got, err := FindOrCreate(ctx, testConf.Platform, "unreadable")
		if !errors.Is(err, ErrLookupFailed) {
			t.Fatalf("want ErrLookupFailed, got %v", err)
		}
		if errors.Is(err, ErrCreateFailed) {
			t.Error("a lookup failure must not read as a create failure")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("want the underlying DB error wrapped, got %v", err)
		}
		if got.ID != 0 || got.Username != "" {
			t.Errorf("want a zero User when the lookup fails, got %+v", got)
		}
	})

	t.Run("a missing user is not an error", func(t *testing.T) {
		testdb.New(t)

		got, err := FindOrCreate(context.Background(), testConf.Platform, "brandnew")
		if err != nil {
			t.Fatalf("a not-found user is the create path, not a failure: %v", err)
		}
		if got.ID == 0 {
			t.Error("expected a persisted user")
		}
	})
}

// save() writes the mutable columns back — the update map names them by hand,
// so a drifted column name only surfaces against a real schema.
func TestSave_PersistsMutableColumns(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	user, err := FindOrCreate(ctx, testConf.Platform, "saver")
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	lastSeen := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	user.Miles = 42.5
	user.NumVisits = 7
	user.IsBot = true
	user.LastSeen = lastSeen
	user.save(ctx)

	got, err := Find(ctx, testConf.Platform, "saver")
	if err != nil {
		t.Fatalf("Find after save: %v", err)
	}
	if got.Miles != 42.5 || got.NumVisits != 7 || !got.IsBot {
		t.Errorf("columns not persisted: %+v", got)
	}
	if !got.LastSeen.Equal(lastSeen) {
		t.Errorf("last_seen round-trip: want %v, got %v", lastSeen, got.LastSeen)
	}
}

// exclude_from_leaderboard is set out-of-band against the DB, so a routine
// save() carrying a stale copy of the row must leave it alone.
func TestSave_LeavesExcludeFromLeaderboardAlone(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	user, err := FindOrCreate(ctx, testConf.Platform, "optedout")
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	if err := db.Model(&User{}).Where("id = ?", user.ID).
		Update("exclude_from_leaderboard", true).Error; err != nil {
		t.Fatalf("setting exclude_from_leaderboard: %v", err)
	}

	// the in-memory copy predates the flag, as a logged-in session's would
	user.Miles = 5
	user.save(ctx)

	got, err := Find(ctx, testConf.Platform, "optedout")
	if err != nil {
		t.Fatalf("Find after save: %v", err)
	}
	if !got.ExcludeFromLeaderboard {
		t.Error("save() reverted exclude_from_leaderboard")
	}
	if got.Miles != 5 {
		t.Errorf("miles not persisted: %v", got.Miles)
	}
}

// A zero ID means no DB row was ever found or created; saving would emit an
// UPDATE with no WHERE clause, so it must be refused outright.
func TestSave_ZeroIDWritesNothing(t *testing.T) {
	db := testdb.New(t)

	User{Username: "phantom", Miles: 99}.save(context.Background())

	var count int64
	if err := db.Model(&User{}).Where("username = ?", "phantom").Count(&count).Error; err != nil {
		t.Fatalf("counting users: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected no row written for an ID-less user, got %d", count)
	}
}

func TestSetBot(t *testing.T) {
	t.Run("flips is_bot in the DB and in the live session", func(t *testing.T) {
		testdb.New(t)
		ctx := context.Background()

		s := New(testConf, noopChatterSource{})
		user, err := FindOrCreate(ctx, testConf.Platform, "maybebot")
		if err != nil {
			t.Fatalf("FindOrCreate: %v", err)
		}
		s.loggedIn["maybebot"] = &user

		if err := s.SetBot(ctx, "maybebot", true); err != nil {
			t.Fatalf("SetBot: %v", err)
		}

		got, err := Find(ctx, testConf.Platform, "maybebot")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if !got.IsBot {
			t.Error("expected is_bot persisted as true")
		}
		if live, ok := s.get("maybebot"); !ok || !live.IsBot {
			t.Errorf("expected the live session copy flipped too, got %+v", live)
		}
	})

	t.Run("unknown user returns not-found", func(t *testing.T) {
		testdb.New(t)

		s := New(testConf, noopChatterSource{})
		err := s.SetBot(context.Background(), "ghost", true)
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("want gorm.ErrRecordNotFound, got %v", err)
		}
	})
}

func TestSetExcludeFromLeaderboard(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	user, err := FindOrCreate(ctx, testConf.Platform, "farmed")
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	s.loggedIn["farmed"] = &user

	if err := s.SetExcludeFromLeaderboard(ctx, "farmed", true); err != nil {
		t.Fatalf("SetExcludeFromLeaderboard: %v", err)
	}
	// A later save of the session copy, as a checkpoint does, must not undo it.
	live, _ := s.get("farmed")
	live.save(ctx)

	got, err := Find(ctx, testConf.Platform, "farmed")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if !got.ExcludeFromLeaderboard {
		t.Error("expected exclude_from_leaderboard persisted as true")
	}
	if !live.ExcludeFromLeaderboard {
		t.Error("expected the live session copy flipped too")
	}
	if err := s.SetExcludeFromLeaderboard(ctx, "ghost", true); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("unknown user: want gorm.ErrRecordNotFound, got %v", err)
	}
}

// A star and a note persist, survive a session save (which never writes
// them), and the starred list reads them back.
func TestSetStarredAndNote(t *testing.T) {
	testdb.New(t)
	ctx := context.Background()

	s := New(testConf, noopChatterSource{})
	user, err := FindOrCreate(ctx, testConf.Platform, "kiwi")
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	if _, err := FindOrCreate(ctx, testConf.Platform, "stranger"); err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	if err := s.SetStarred(ctx, "kiwi", true); err != nil {
		t.Fatalf("SetStarred: %v", err)
	}
	if err := s.SetNote(ctx, "kiwi", "my sister"); err != nil {
		t.Fatalf("SetNote: %v", err)
	}
	user.save(ctx) // the stale copy from before the writes

	got, err := Starred(ctx)
	if err != nil {
		t.Fatalf("Starred: %v", err)
	}
	if len(got) != 1 || got[0].Username != "kiwi" || got[0].Note != "my sister" {
		t.Errorf("Starred = %+v, want kiwi with her note", got)
	}

	// Someone who has only followed has no row; a note files one, with no visit.
	if err := s.SetNote(ctx, "newfollower", "friend from school"); err != nil {
		t.Fatalf("SetNote on an unseen user: %v", err)
	}
	ghost, err := Find(ctx, testConf.Platform, "newfollower")
	if err != nil {
		t.Fatalf("Find after SetNote: %v", err)
	}
	if ghost.Note != "friend from school" || ghost.NumVisits != 0 {
		t.Errorf("unseen user = note %q, %d visits; want the note and 0 visits", ghost.Note, ghost.NumVisits)
	}
}

func TestGuessCooldownRemaining(t *testing.T) {
	t.Run("zero lastLocation returns no cooldown", func(t *testing.T) {
		u := User{}
		if got := u.GuessCooldownRemaining(); got != 0 {
			t.Fatalf("got %v, want 0", got)
		}
	})

	t.Run("recent lastLocation returns positive cooldown", func(t *testing.T) {
		u := User{lastLocation: time.Now().Add(-1 * time.Minute)}
		got := u.GuessCooldownRemaining()
		if got <= 0 {
			t.Fatalf("expected positive cooldown, got %v", got)
		}
		if got > guessCooldown {
			t.Fatalf("cooldown %v exceeds max %v", got, guessCooldown)
		}
	})

	t.Run("expired cooldown returns zero", func(t *testing.T) {
		u := User{lastLocation: time.Now().Add(-2 * guessCooldown)}
		if got := u.GuessCooldownRemaining(); got != 0 {
			t.Fatalf("got %v, want 0", got)
		}
	})
}

func TestHasGuessCommandAvailable(t *testing.T) {
	t.Run("never guessed returns true", func(t *testing.T) {
		u := User{}
		if !u.HasGuessCommandAvailable(context.Background(), time.Time{}) {
			t.Fatal("expected true for fresh user")
		}
	})

	t.Run("recent guess on cooldown returns false", func(t *testing.T) {
		u := User{lastLocation: time.Now()}
		if u.HasGuessCommandAvailable(context.Background(), time.Time{}) {
			t.Fatal("expected false during cooldown")
		}
	})

	t.Run("expired cooldown returns true", func(t *testing.T) {
		u := User{lastLocation: time.Now().Add(-2 * guessCooldown)}
		if !u.HasGuessCommandAvailable(context.Background(), time.Time{}) {
			t.Fatal("expected true after cooldown expires")
		}
	})

	t.Run("timewarp after lastLocation overrides cooldown", func(t *testing.T) {
		now := time.Now()
		u := User{lastLocation: now.Add(-30 * time.Second)}
		recentTimewarp := now.Add(-10 * time.Second)
		if !u.HasGuessCommandAvailable(context.Background(), recentTimewarp) {
			t.Fatal("expected true when timewarp is more recent than lastLocation")
		}
	})
}

func TestSetLastLocationTime(t *testing.T) {
	u := &User{}
	before := time.Now()
	u.SetLastLocationTime()
	after := time.Now()
	if u.lastLocation.Before(before) || u.lastLocation.After(after) {
		t.Fatalf("lastLocation %v not in [%v, %v]", u.lastLocation, before, after)
	}
}

// users.id is a SERIAL, so ids pass 65,535 as the table grows; a user there
// must still load.
func TestFind_IDAboveUint16(t *testing.T) {
	db := testdb.New(t)
	seedUsers(t, db, User{ID: 70000, Username: "latecomer"})

	u, err := Find(context.Background(), testConf.Platform, "latecomer")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if u.ID != 70000 {
		t.Errorf("ID = %d, want 70000", u.ID)
	}
}
