// Package users tracks who is in chat and the miles they earn by being there.
//
// Miles are connected time: DurationToMiles converts a session's length at
// 0.1 mi per 3 minutes, banked by the checkpoint cron and at logout. Presence
// is the platform's chatters list, so a silent lurker earns exactly what a
// talkative viewer does — on slow TV the lurker is the audience, and gating
// miles on activity would punish the viewers the stream is for.
//
// The same property means an idle account, or many, can farm the leaderboard,
// and nothing in the chatters list tells a farm from a room of lurkers. That
// residual is accepted. The defense is to bound it and make it visible, not
// to block it: a session stops accruing after 24h (maxSessionDuration) and
// records a session_over_24h event when it crosses, and an admin reviewing
// presence hours flips a suspect account's is_bot or exclude_from_leaderboard
// flag to take it off the board.
package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/adanalife/tripbot/pkg/scoreboards"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/adanalife/tripbot/pkg/database"
)

type User struct {
	ID       int `gorm:"primaryKey"`
	Username string
	Platform string
	// PlatformUserID is the chatter's platform-native user id — the stable half
	// of their identity, where Username is a display login they can change.
	// Empty for any row not seen since the column shipped: it fills in from the
	// inbound chat envelope on a chatter's next message, so an empty value means
	// "not stamped yet", never "this user has no id".
	PlatformUserID string
	Miles          float32
	NumVisits      uint16
	HasDonated     bool
	IsBot          bool
	// ExcludeFromLeaderboard hides the account from every leaderboard read
	// while leaving it a normal chatter everywhere else. Independent of
	// IsBot, which carries behavioral meaning beyond ranking.
	ExcludeFromLeaderboard bool
	// Starred and Note are the operator's own marks, set from the console:
	// a friend to pick out of its lists, and who someone is. save() leaves
	// both alone, like ExcludeFromLeaderboard.
	Starred bool
	Note    string
	// Moderator is the platform's word, on the message being handled, that
	// this chatter moderates the channel. Per message, never persisted: a
	// mod gate should track the platform's roster, not a snapshot of it.
	Moderator bool `gorm:"-"`
	// Broadcaster is the platform's word, on the message being handled, that
	// this chatter is the channel owner — matched on the platform-native user
	// id, never on a display name a viewer could pick for themselves. It is the
	// admin gate. Per message, never persisted, for the same reason Moderator is.
	Broadcaster bool `gorm:"-"`
	// autoCreateTime stamps these with the current time on insert. create()
	// builds a User without setting them, so without the tag GORM writes the
	// zero value (0001-01-01) into columns whose DEFAULT is CURRENT_TIMESTAMP —
	// which is why first_seen/date_created read back as "unknown" for every
	// account created after the GORM migration (#499). LastSeen self-heals on
	// the first save(), but is tagged for the same correctness on insert.
	FirstSeen   time.Time `gorm:"autoCreateTime"`
	LastSeen    time.Time `gorm:"autoCreateTime"`
	DateCreated time.Time `gorm:"autoCreateTime"`
	// in-memory session fields, not stored in DB
	LoggedIn     time.Time `gorm:"-"`
	sessionID    uuid.UUID `gorm:"-"`
	lastCmd      time.Time `gorm:"-"`
	lastLocation time.Time `gorm:"-"`
	// platformUserIDTaken records that another row on this platform already
	// holds the id this chatter reports, so the stamp is not retried for the
	// rest of the session. Not stored: the duplicate pair is the DB's to
	// resolve, and a fresh login re-checks rather than inheriting the verdict.
	platformUserIDTaken bool `gorm:"-"`
	// sessionExtraMiles accumulates community sub-grants received during this
	// session (GiveEveryoneMiles), so logout can record the full unreconstructable
	// bonus. Resets each login (fresh User from FindOrCreate).
	sessionExtraMiles float32 `gorm:"-"`
	// milesCheckpointed is how much of this session's accrual CheckpointMiles
	// has already banked in the DB. sessionMiles subtracts it so the banked
	// portion isn't also counted as still-in-flight.
	milesCheckpointed float32 `gorm:"-"`
	// overCapReported records that this session's session_over_24h event is
	// already written, so the checkpoint cron and logout emit it once.
	overCapReported bool `gorm:"-"`
}

// maxSessionDuration caps how long one session accrues miles, matching the
// 24h bound cmd/backfill-miles applies to the events-table recompute. Past it
// the session keeps its miles but earns no more until the viewer's next login.
const maxSessionDuration = 24 * time.Hour

// this is how long they have before they can guess again
var guessCooldown = 3 * time.Minute

// The miles + follower/subscriber computations below are *Sessions methods
// (not User methods) because they read the session's live login map + chatter
// source. They take the User as a parameter so the session state and the
// per-user data stay explicitly separate.

func (s *Sessions) sessionMiles(ctx context.Context, u User) float32 {
	// Read the live session copy, not u: an other-user lookup passes a fresh
	// DB row, whose zero milesCheckpointed would re-count the banked miles.
	live, ok := s.get(u.Username)
	if !ok {
		return 0.0
	}
	return s.inFlightMiles(live)
}

// inFlightMiles is the accrual of a session entry not yet banked in the DB,
// with the session's duration capped at maxSessionDuration.
// It reads nothing from the session map, so logout can apply it to the entry
// it has already claimed.
func (s *Sessions) inFlightMiles(live User) float32 {
	sessionMiles := helpers.DurationToMiles(min(time.Since(live.LoggedIn), maxSessionDuration))
	// give subscribers a miles bonus
	if s.IsSubscriber(live) {
		sessionMiles += s.sessionBonus(live)
	}
	// Whatever CheckpointMiles already banked is counted in the DB figures
	// callers add this to, so only the remainder is still in flight.
	inFlight := sessionMiles - live.milesCheckpointed
	// A subscription lapsing mid-session drops the bonus out of sessionMiles
	// while the banked figure keeps it, which would otherwise show up as a
	// total that ticks backwards.
	if inFlight < 0 {
		return 0.0
	}
	return inFlight
}

func (s *Sessions) CurrentMiles(ctx context.Context, u User) float32 {
	return u.Miles + s.sessionMiles(ctx, u)
}

// BonusMiles is the subscriber miles bonus accrued this session: 5% of session
// miles per subscription tier (tier 1 = 5%, tier 2 = 10%, tier 3 = 15%).
// Non-subscribers get the tier-1 rate — !bonusmiles reports the would-be bonus
// for anyone, and only sessionMiles' IsSubscriber gate decides who is awarded.
func (s *Sessions) BonusMiles(u User) float32 {
	live, ok := s.get(u.Username)
	if !ok {
		return 0.0
	}
	return s.sessionBonus(live)
}

// sessionBonus is BonusMiles for a session entry the caller already holds.
func (s *Sessions) sessionBonus(live User) float32 {
	sessionMiles := helpers.DurationToMiles(min(time.Since(live.LoggedIn), maxSessionDuration))
	tier := s.source.SubscriberTier(live.Username)
	if tier < 1 {
		tier = 1
	}
	return sessionMiles * 0.05 * float32(tier)
}

func (s *Sessions) CurrentMonthlyMiles(ctx context.Context, u User) float32 {
	return u.GetScore(ctx, scoreboards.CurrentMilesScoreboard()) + s.sessionMiles(ctx, u)
}

// User.save() will take the given user and store it in the DB
func (u User) save(ctx context.Context) {
	// A zero ID means we never found or created a DB row for this user (e.g. a
	// transient DB error in Find). Model(&u).Updates() would build an UPDATE
	// with no WHERE clause, which GORM refuses ("WHERE conditions required").
	// Skip rather than emit that misleading error every tick.
	if u.ID == 0 {
		slog.WarnContext(ctx, "refusing to save user with no ID", "username", u.Username)
		return
	}
	// exclude_from_leaderboard is deliberately absent: nothing in the app sets
	// it, so writing the session's copy back would let a stale in-memory false
	// revert a flag set directly against the DB while the user was logged in.
	err := database.GormDB().WithContext(ctx).Model(&u).Updates(map[string]any{
		"last_seen":  u.LastSeen,
		"num_visits": u.NumVisits,
		"miles":      u.Miles,
		"is_bot":     u.IsBot,
	}).Error
	if err != nil {
		slog.ErrorContext(ctx, "error saving user", "err", err)
	}
}

// SetBot flips users.is_bot for a username. Returns gorm.ErrRecordNotFound
// if the user doesn't exist in the DB.
func (s *Sessions) SetBot(ctx context.Context, username string, isBot bool) error {
	user, err := Find(ctx, s.cfg.Platform, username)
	if err != nil {
		return err
	}
	user.IsBot = isBot
	user.save(ctx)
	s.mu.Lock()
	if loggedIn, ok := s.loggedIn[username]; ok {
		loggedIn.IsBot = isBot
	}
	s.mu.Unlock()
	return nil
}

// SetExcludeFromLeaderboard flips users.exclude_from_leaderboard for a
// username. It writes the column directly because save() deliberately leaves
// it alone. Returns gorm.ErrRecordNotFound if the user doesn't exist in the DB.
func (s *Sessions) SetExcludeFromLeaderboard(ctx context.Context, username string, exclude bool) error {
	user, err := Find(ctx, s.cfg.Platform, username)
	if err != nil {
		return err
	}
	if err := database.GormDB().WithContext(ctx).Model(&user).
		Update("exclude_from_leaderboard", exclude).Error; err != nil {
		return err
	}
	s.mu.Lock()
	if loggedIn, ok := s.loggedIn[username]; ok {
		loggedIn.ExcludeFromLeaderboard = exclude
	}
	s.mu.Unlock()
	return nil
}

// SetStarred flips users.starred for a username, and SetNote replaces
// users.note. Both write the column directly: save() never writes them, and
// nothing reads them off a session, so there is no live copy to keep in step.
// A username with no row yet (a follower who has never chatted) gets one, with
// no visits counted, so the owner can mark someone before they first speak.
func (s *Sessions) SetStarred(ctx context.Context, username string, starred bool) error {
	return s.setColumn(ctx, username, "starred", starred)
}

func (s *Sessions) SetNote(ctx context.Context, username, note string) error {
	return s.setColumn(ctx, username, "note", note)
}

func (s *Sessions) setColumn(ctx context.Context, username, column string, value any) error {
	user, err := Find(ctx, s.cfg.Platform, username)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// Not create(): that counts a visit, and marking someone isn't one.
		user = User{Username: username, Platform: s.cfg.Platform}
		err = database.GormDB().WithContext(ctx).Create(&user).Error
	}
	if err != nil {
		return err
	}
	return database.GormDB().WithContext(ctx).Model(&user).Update(column, value).Error
}

// Starred lists every starred account on every platform, with its note.
func Starred(ctx context.Context) ([]User, error) {
	var out []User
	err := database.GormDB().WithContext(ctx).
		Select("platform", "username", "note").
		Where("starred").Order("platform, username").Find(&out).Error
	return out, err
}

// IsFollower returns true if the user is a follower
func (s *Sessions) IsFollower(u User) bool {
	return s.source.IsFollower(u.Username)
}

// IsSubscriber returns true if the user is a subscriber
func (s *Sessions) IsSubscriber(u User) bool {
	return s.source.IsSubscriber(u.Username)
}

// SubscriberTier returns the user's subscription tier (1–3), or 0 for a
// non-subscriber.
func (s *Sessions) SubscriberTier(u User) int {
	return s.source.SubscriberTier(u.Username)
}

// User.String is the user's name. Both callers are slog attribute values, so
// it has to stay plain text: an escape sequence in an attribute is shipped
// verbatim to Loki and OTLP, where it makes the field unmatchable rather than
// colored. Coloring belongs in the handler, which knows whether it is writing
// to a terminal.
func (u User) String() string { return u.Username }

// ErrLookupFailed and ErrCreateFailed mark which half of FindOrCreate gave up:
// an existing row that couldn't be read, versus a new row that couldn't be
// written. Both wrap the underlying DB error, so errors.Is still reaches it.
var (
	ErrLookupFailed = errors.New("users: lookup failed")
	ErrCreateFailed = errors.New("users: create failed")
)

// FindOrCreate will try to find the user in the DB, otherwise it will create a
// new user. Either failure comes back as a zero User alongside an error tagged
// with ErrLookupFailed or ErrCreateFailed; callers key off the zero ID to treat
// it as "no DB row" and retry on a later tick.
func FindOrCreate(ctx context.Context, platform, username string) (User, error) {
	user, err := Find(ctx, platform, username)
	if err == nil {
		return user, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		// A real DB error must not look like a new user — creating here could
		// duplicate an existing row.
		return User{}, fmt.Errorf("%w for %s: %w", ErrLookupFailed, username, err)
	}
	// create the user in the DB
	user, err = create(ctx, platform, username)
	if err != nil {
		return User{}, fmt.Errorf("%w: %w", ErrCreateFailed, err)
	}
	return user, nil
}

// Find looks up the username in the DB. A missing user surfaces as
// gorm.ErrRecordNotFound; any other error is a real DB failure.
func Find(ctx context.Context, platform, username string) (User, error) {
	var user User
	result := database.GormDB().WithContext(ctx).Where("platform = ? AND username = ?", platform, username).First(&user)
	if result.Error != nil {
		return User{}, result.Error
	}
	return user, nil
}

// FindByPlatformUserID looks up a chatter by the platform's own user id, which
// survives a rename where Find's username does not. An empty id is never a
// match — it's the "not stamped yet" state of every row predating the column,
// and treating it as a key would return an arbitrary one of them. A missing
// user surfaces as gorm.ErrRecordNotFound.
func FindByPlatformUserID(ctx context.Context, platform, platformUserID string) (User, error) {
	if platformUserID == "" {
		return User{}, gorm.ErrRecordNotFound
	}
	var user User
	result := database.GormDB().WithContext(ctx).
		Where("platform = ? AND platform_user_id = ?", platform, platformUserID).First(&user)
	if result.Error != nil {
		return User{}, result.Error
	}
	return user, nil
}

// RecordPlatformUserID stamps the platform's user id onto a chatter's row the
// first time it's seen, and re-stamps it if the platform reports a different
// one. A no-op when the id is empty (a platform that doesn't report one, or the
// bot's own mirrored output) or already matches, so the common case of a chatter
// talking repeatedly costs no writes.
//
// Writes the single column rather than going through save(), whose update map
// would push the whole in-memory user back — including a stale copy of this
// column on the session-tick path, which has no id to offer.
func RecordPlatformUserID(ctx context.Context, u *User, platformUserID string) {
	if platformUserID == "" || u == nil || u.PlatformUserID == platformUserID {
		return
	}
	if u.platformUserIDTaken {
		return
	}
	if u.ID == 0 {
		// No DB row (transient Find error, or a transient user on a platform
		// that doesn't persist). Updates() without a primary key would build an
		// UPDATE with no WHERE, which GORM refuses — same guard as save().
		return
	}
	// Update through a bare row carrying only the primary key, not through u:
	// GORM writes the new value into the struct it is given whether or not the
	// statement succeeds, so a rejected write would leave the in-memory user —
	// and the session entry mirroring it — claiming an id the DB never took.
	row := User{ID: u.ID}
	err := database.GormDB().WithContext(ctx).Model(&row).
		Update("platform_user_id", platformUserID).Error
	if err != nil {
		if isUniqueViolation(err) {
			// Another row on this platform already holds the id, so this
			// chatter has two rows: the id followed the person, the username
			// followed a rename. Which row wins is an identity-merge question
			// no single-column write can answer, so record that the stamp is
			// contested and stop re-issuing it on every message they send.
			u.platformUserIDTaken = true
			slog.WarnContext(ctx, "platform user id belongs to another row",
				"username", u.Username, "platform", u.Platform,
				"platform_user_id", platformUserID, "user_id", u.ID)
			return
		}
		slog.ErrorContext(ctx, "couldn't record platform user id", "err", err,
			"username", u.Username, "platform", u.Platform)
		return
	}
	u.PlatformUserID = platformUserID
}

// isUniqueViolation reports whether err is postgres' 23505 — the only failure
// this path can say something specific about.
func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}

// HasCommandAvailable lets users run a command once a day,
// unless they are a follower in which case they can run
// as many as they like.
//
// u is usually a copy handed out by get, so the grant is recorded on the
// live session entry too; otherwise the next message starts from the
// login-time timestamp again and the daily limit never applies.
func (s *Sessions) HasCommandAvailable(ctx context.Context, u *User) bool {
	// followers get unlimited commands
	if s.IsFollower(*u) {
		return true
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	live, ok := s.loggedIn[u.Username]
	last := u.lastCmd
	if ok {
		last = live.lastCmd
	}
	// check if they ran a command in the last 24 hrs
	if now.Sub(last) <= 24*time.Hour {
		return false
	}
	slog.InfoContext(ctx, "letting user run a command", "username", u.Username)
	u.lastCmd = now
	if ok {
		live.lastCmd = now
	}
	return true
}

// GuessCooldownRemaining returns the amount of time a user needs to
// wait before they can guess again
func (u User) GuessCooldownRemaining() time.Duration {
	now := time.Now()
	cooldownExpiry := u.lastLocation.Add(guessCooldown)

	if u.lastLocation.Add(guessCooldown).After(now) {
		return cooldownExpiry.Sub(now)
	}
	return 0 * time.Minute
}

// HasGuessCommandAvailable returns true if the user is allowed to use the guess command
func (u *User) HasGuessCommandAvailable(ctx context.Context, lastTimewarpTime time.Time) bool {
	// let the user run if there has been a timewarp recently
	if u.lastLocation.Before(lastTimewarpTime) {
		return true
	}

	// check if they ran a location command recently
	if u.GuessCooldownRemaining() <= 0 {
		slog.InfoContext(ctx, "letting user run guess command", "username", u.Username)
		return true
	}
	return false
}

func (u *User) SetLastLocationTime() {
	u.lastLocation = time.Now()
}

// SetLastLocationTime starts u's !guess cooldown and keeps the live session
// entry in step: the command path runs on a per-message copy, so a write to u
// alone is gone by the viewer's next message.
func (s *Sessions) SetLastLocationTime(u *User) {
	u.SetLastLocationTime()
	s.mu.Lock()
	if live, ok := s.loggedIn[u.Username]; ok {
		live.lastLocation = u.lastLocation
	}
	s.mu.Unlock()
}

// create() inserts the DB record and reads it back, so the returned User
// carries the assigned ID and the DB-defaulted columns. Any failure is
// returned rather than folded into a zero User.
func create(ctx context.Context, platform, username string) (User, error) {
	slog.InfoContext(ctx, "creating user", "username", username)
	// create a new row, using default vals and creating a single visit
	newUser := User{Username: username, Platform: platform, NumVisits: 1}
	if err := database.GormDB().WithContext(ctx).Create(&newUser).Error; err != nil {
		return User{}, fmt.Errorf("create user %s: %w", username, err)
	}
	user, err := Find(ctx, platform, username)
	if err != nil {
		return User{}, fmt.Errorf("find user %s after create: %w", username, err)
	}
	return user, nil
}
