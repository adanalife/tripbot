// Package ignorelist is the bot's per-platform ignore list: viewers whose chat
// lines are still recorded and shown in the console, but who get no command,
// no reply and no overlay. Postgres (chat_ignores) is the record of truth; each
// instance holds its own platform's rows in memory, so the per-message check is
// a map read, never a query.
package ignorelist

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Entry is one ignored viewer. ExpiresAt nil means until lifted.
type Entry struct {
	Platform  string     `gorm:"primaryKey;column:platform" json:"-"`
	UserKey   string     `gorm:"primaryKey;column:user_key" json:"user_key"`
	Username  string     `gorm:"column:username" json:"username"`
	Reason    string     `gorm:"column:reason" json:"reason"`
	ExpiresAt *time.Time `gorm:"column:expires_at" json:"expires_at"`
	CreatedAt time.Time  `gorm:"column:created_at" json:"created_at"`
}

func (Entry) TableName() string { return "chat_ignores" }

func (e Entry) live(now time.Time) bool { return e.ExpiresAt == nil || now.Before(*e.ExpiresAt) }

// Key is the user_key for a viewer: the platform user id when there is one,
// else "name:" plus the lowercased display name. A name key is weaker — it resets on a
// rename — which is why an id is preferred whenever the platform reports one.
func Key(userID, username string) string {
	if id := strings.TrimSpace(userID); id != "" {
		return id
	}
	if name := strings.ToLower(strings.TrimSpace(username)); name != "" {
		return "name:" + name
	}
	return ""
}

// List is one platform's ignore list.
type List struct {
	db       *gorm.DB
	platform string
	now      func() time.Time

	mu      sync.RWMutex
	entries map[string]Entry
}

func New(db *gorm.DB, platform string) *List {
	return &List{db: db, platform: platform, now: time.Now, entries: map[string]Entry{}}
}

// Load replaces the in-memory set with the platform's unexpired rows.
func (l *List) Load(ctx context.Context) error {
	var rows []Entry
	tx := l.db.WithContext(ctx).
		Where("platform = ? AND (expires_at IS NULL OR expires_at > ?)", l.platform, l.now()).
		Find(&rows)
	if tx.Error != nil {
		return fmt.Errorf("load chat ignores for %s: %w", l.platform, tx.Error)
	}
	entries := make(map[string]Entry, len(rows))
	for _, e := range rows {
		entries[e.UserKey] = e
	}
	l.mu.Lock()
	l.entries = entries
	l.mu.Unlock()
	return nil
}

// KeepLoading retries Load every interval until one succeeds or ctx ends. It
// is for a boot-time Load that failed: without it the bot would answer every
// ignored viewer until its next restart.
func (l *List) KeepLoading(ctx context.Context, every time.Duration) {
	retry(ctx, every, l.Load)
}

func retry(ctx context.Context, every time.Duration, load func(context.Context) error) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if load(ctx) == nil {
				return
			}
		}
	}
}

// Ignored reports whether a sender is on the list, by id or by name — so an
// id-keyed entry survives a rename, and a name-keyed one still catches a
// sender whose platform reports an id.
func (l *List) Ignored(userID, username string) bool {
	now := l.now()
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, k := range []string{Key(userID, ""), Key("", username)} {
		if e, ok := l.entries[k]; ok && k != "" && e.live(now) {
			return true
		}
	}
	return false
}

// Add ignores a viewer, for d when d > 0, else until lifted. Re-adding replaces
// the reason and expiry. The row is written before the set changes, so a failed
// write leaves the bot as it was.
func (l *List) Add(ctx context.Context, userID, username, reason string, d time.Duration) (Entry, error) {
	e := Entry{
		Platform:  l.platform,
		UserKey:   Key(userID, username),
		Username:  strings.TrimSpace(username),
		Reason:    strings.TrimSpace(reason),
		CreatedAt: l.now().UTC(),
	}
	if e.UserKey == "" {
		return Entry{}, fmt.Errorf("ignore needs a user id or a username")
	}
	if d > 0 {
		until := e.CreatedAt.Add(d)
		e.ExpiresAt = &until
	}
	tx := l.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "platform"}, {Name: "user_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"username", "reason", "expires_at", "created_at"}),
	}).Create(&e)
	if tx.Error != nil {
		return Entry{}, fmt.Errorf("save chat ignore %s/%s: %w", l.platform, e.UserKey, tx.Error)
	}
	l.mu.Lock()
	l.entries[e.UserKey] = e
	l.mu.Unlock()
	return e, nil
}

// Remove lifts an ignore by user_key. Lifting one that isn't there is not an
// error: the end state is what was asked for.
func (l *List) Remove(ctx context.Context, userKey string) error {
	tx := l.db.WithContext(ctx).
		Where("platform = ? AND user_key = ?", l.platform, userKey).
		Delete(&Entry{})
	if tx.Error != nil {
		return fmt.Errorf("delete chat ignore %s/%s: %w", l.platform, userKey, tx.Error)
	}
	l.mu.Lock()
	delete(l.entries, userKey)
	l.mu.Unlock()
	return nil
}

// Entries is the live list, newest first.
func (l *List) Entries() []Entry {
	now := l.now()
	l.mu.RLock()
	out := make([]Entry, 0, len(l.entries))
	for _, e := range l.entries {
		if e.live(now) {
			out = append(out, e)
		}
	}
	l.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}
