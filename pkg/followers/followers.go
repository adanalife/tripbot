// Package followers records who unfollows the channel. No platform emits an
// unfollow event, so Diff compares the gateway's current follower list against
// the last one it stored (follower_snapshots) and writes an `unfollow` event
// for every account that disappeared. A new follower on Twitch only updates the
// snapshot, since EventSub's follow notice records the follow; elsewhere
// (YouTube has no follow notice) the diff writes the `follow` event itself and
// publishes it to the console, which shows it in chat and pushes it to phones.
// Chat gets no thank-you: the diff runs hours after the follow.
package followers

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database"
	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/gateway"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Lister reads the channel's full follower list; *gateway.Client is one.
type Lister interface {
	ListFollowers(ctx context.Context) ([]gateway.Follower, error)
}

// snapshot is one follower_snapshots row.
type snapshot struct {
	Platform   string     `gorm:"primaryKey;column:platform"`
	UserID     string     `gorm:"primaryKey;column:user_id"`
	Login      string     `gorm:"column:login"`
	FollowedAt *time.Time `gorm:"column:followed_at"`
	SeenAt     time.Time  `gorm:"column:seen_at"`
}

func (snapshot) TableName() string { return "follower_snapshots" }

// maxGone is the most first-time unfollows one diff will believe. Losing more
// than a fifth of the channel between two reads is far likelier a bad upstream
// read (the wrong channel's token, a list cut short) than real churn, and
// believing it would write an unfollow for most of the audience. A drop the
// next read still shows is believed then, so a real mass unfollow is recorded
// one interval late. The floor keeps a small channel's ordinary churn under
// the cap.
func maxGone(stored int) int {
	return max(25, stored/5)
}

// Diff takes one follower reading and records the unfollows since the last.
// The first run on a platform only seeds the snapshot: with nothing to compare
// against, every follower would otherwise look new and nobody gone.
func Diff(ctx context.Context, cfg *c.TripbotConfig, l Lister) error {
	if cfg.ReadOnly {
		return nil
	}
	current, err := l.ListFollowers(ctx)
	if err != nil {
		return fmt.Errorf("list followers: %w", err)
	}
	db := database.GormDB().WithContext(ctx)
	var stored []snapshot
	if err := db.Where("platform = ?", cfg.Platform).Find(&stored).Error; err != nil {
		return fmt.Errorf("load follower snapshot: %w", err)
	}

	now := time.Now().UTC()
	seen := make(map[string]bool, len(current))
	rows := make([]snapshot, 0, len(current))
	for _, f := range current {
		if f.ID == "" || seen[f.ID] {
			continue
		}
		seen[f.ID] = true
		s := snapshot{Platform: cfg.Platform, UserID: f.ID, Login: f.Login, SeenAt: now}
		if !f.FollowedAt.IsZero() {
			at := f.FollowedAt.UTC()
			s.FollowedAt = &at
		}
		rows = append(rows, s)
	}

	var newest time.Time
	for _, s := range stored {
		if s.SeenAt.After(newest) {
			newest = s.SeenAt
		}
	}
	// A stored row older than the newest was already missing from the read
	// before this one; fresh counts the accounts missing for the first time.
	var gone []snapshot
	fresh := 0
	for _, s := range stored {
		if seen[s.UserID] {
			continue
		}
		gone = append(gone, s)
		if !s.SeenAt.Before(newest) {
			fresh++
		}
	}
	if len(stored) > 0 && (len(rows) == 0 || fresh > maxGone(len(stored))) {
		// Stamping only the followers the snapshot already holds is what lets
		// the next read tell a drop that is still there from a new one, and
		// keeps strangers out of the snapshot if the read was another channel's.
		known := make(map[string]bool, len(stored))
		for _, s := range stored {
			known[s.UserID] = true
		}
		still := make([]snapshot, 0, len(rows))
		for _, r := range rows {
			if known[r.UserID] {
				still = append(still, r)
			}
		}
		if err := save(db, still); err != nil {
			return err
		}
		return fmt.Errorf("follower diff: %d of %d followers missing from one read, refusing to record them as unfollows unless the next read agrees", fresh, len(stored))
	}

	// Each unfollow is written before its snapshot row goes, so a failure
	// partway re-reports at most that one account next run rather than losing it.
	for _, s := range gone {
		if err := events.Unfollow(ctx, cfg, s.Login, s.UserID, s.FollowedAt, s.SeenAt); err != nil {
			return fmt.Errorf("record unfollow %s: %w", s.UserID, err)
		}
		if err := db.Where("platform = ? AND user_id = ?", s.Platform, s.UserID).Delete(&snapshot{}).Error; err != nil {
			return fmt.Errorf("drop follower snapshot %s: %w", s.UserID, err)
		}
	}

	// Written before the upsert for the same reason: a failure re-reports a
	// follow next run (follows are counted DISTINCT) rather than losing it.
	if len(stored) > 0 && cfg.Platform != "twitch" {
		known := make(map[string]bool, len(stored))
		for _, s := range stored {
			known[s.UserID] = true
		}
		for _, r := range rows {
			if known[r.UserID] {
				continue
			}
			if err := events.DiffFollow(ctx, cfg, r.Login, r.UserID, r.FollowedAt); err != nil {
				return fmt.Errorf("record follow %s: %w", r.UserID, err)
			}
			eventbus.EmitSubscriberEvent(ctx, cfg.Environment, eventbus.SubscriberEvent{
				Platform: cfg.Platform,
				Kind:     "follow",
				Username: r.Login,
			})
		}
	}

	if err := save(db, rows); err != nil {
		return err
	}
	slog.InfoContext(ctx, "follower diff", "platform", cfg.Platform, "followers", len(rows), "unfollows", len(gone), "seeded", len(stored) == 0)
	return nil
}

// save upserts rows into the snapshot: it adds new followers, carries renames
// and advances seen_at in one statement.
func save(db *gorm.DB, rows []snapshot) error {
	if len(rows) == 0 {
		return nil
	}
	err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "platform"}, {Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"login", "followed_at", "seen_at"}),
	}).CreateInBatches(rows, 500).Error
	if err != nil {
		return fmt.Errorf("save follower snapshot: %w", err)
	}
	return nil
}
