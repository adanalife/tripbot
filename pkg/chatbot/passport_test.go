package chatbot

import (
	"context"
	"strings"
	"testing"

	"github.com/adanalife/tripbot/pkg/database/testdb"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/video"
	"gorm.io/gorm"
)

func stamp(t *testing.T, db *gorm.DB, username, state string, days int) {
	t.Helper()
	if err := db.Exec(`INSERT INTO user_state_days (platform, username, state, day)
	                   SELECT 'twitch', ?, ?, CURRENT_DATE - d FROM generate_series(0, ? - 1) d`,
		username, state, days).Error; err != nil {
		t.Fatalf("insert state days: %v", err)
	}
}

func runPassport(t *testing.T, username string) string {
	t.Helper()
	app := newTestApp(video.Video{})
	say, _ := captureSay(t, app)
	app.passportCmd(context.Background(), &users.User{Username: username}, nil)
	return say()
}

func TestPassportCmd_CountsStampsAndNamesTheMostVisitedState(t *testing.T) {
	db := testdb.New(t)
	stamp(t, db, "collector", "Utah", 3)
	stamp(t, db, "collector", "Idaho", 1)
	stamp(t, db, "someone_else", "Nevada", 9)
	if err := db.Exec(`INSERT INTO achievements (platform, username, name, title)
	                   VALUES ('twitch', 'collector', 'state-utah-1', 'First visit to Utah')`).Error; err != nil {
		t.Fatalf("insert achievement: %v", err)
	}

	got := runPassport(t, "collector")

	for _, want := range []string{"@collector", "stamps: 2", "achievements: 1", "most days in Utah (3)"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in %q", want, got)
		}
	}
	if strings.Contains(got, "Nevada") {
		t.Errorf("another viewer's state leaked into %q", got)
	}
}

// A lone stamp is the state on screen, so naming it would answer !guess.
func TestPassportCmd_OneStampNamesNoState(t *testing.T) {
	db := testdb.New(t)
	stamp(t, db, "newcomer", "Wyoming", 1)

	got := runPassport(t, "newcomer")

	if !strings.Contains(got, "stamps: 1") || strings.Contains(got, "Wyoming") {
		t.Errorf("want a count and no state name, got %q", got)
	}
}

func TestPassportCmd_NoStampsYet(t *testing.T) {
	testdb.New(t)

	if got := runPassport(t, "stranger"); !strings.Contains(got, "no stamps yet") {
		t.Errorf("want the empty-passport line, got %q", got)
	}
}
