package users

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database"
	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/scoreboards"
	"github.com/adanalife/tripbot/pkg/viewstats"
	"github.com/google/uuid"
	"github.com/hako/durafmt"
	"github.com/lib/pq"
)

// Sessions tracks the users currently logged in to one platform's chat plus
// the derived lifetime-miles leaderboard. The state lives on the struct, not
// in package-level globals, so a per-platform bot instance gets its own
// (the prerequisite for running, e.g., a YouTube bot beside the Twitch
// one). Its view of who is in chat comes from an injected ChatterSource.
//
// Sessions is accessed from multiple goroutines: the UpdateSession /
// UpdateLeaderboard crons, the inbound chat handlers, and command dispatch.
// mu guards loggedIn and lifetimeLeaderboard; it is held only for map/slice
// access, never across DB or chatter-source calls.
type Sessions struct {
	cfg    *c.TripbotConfig
	source ChatterSource
	// chat is the optional per-tick chat-message tally drained into each
	// viewer sample. nil means samples record NULL chat_messages. Set once at
	// wiring time, before the crons start, so it needs no lock.
	chat ChatCounter
	// video is the optional airing-footage source stamped onto login/logout
	// events. nil means those events record no airing context. Set once at
	// wiring time, before the crons start, so it needs no lock.
	video VideoSource
	// saveMu orders the users.miles writes. Logout, the checkpoint and a
	// correction each change a session under mu and then write the new total
	// outside it; each holds saveMu across both steps, so the totals reach the
	// DB in the order they were computed. Taken before mu, never inside it.
	saveMu sync.Mutex
	// afterBank runs between a checkpoint's in-memory banking and its DB
	// write. nil outside tests.
	afterBank func()
	mu        sync.Mutex
	// loggedIn maps username -> User for everyone currently in chat.
	loggedIn map[string]*User
	// lifetimeLeaderboard is the cached [username, miles] leaderboard,
	// hydrated by InitLeaderboard and rebuilt by UpdateLeaderboard.
	lifetimeLeaderboard [][]string
}

// New constructs a Sessions backed by the given ChatterSource. cmd/tripbot
// wires the production gatewayChatterSource; tests build their own.
func New(cfg *c.TripbotConfig, source ChatterSource) *Sessions {
	return &Sessions{
		cfg:      cfg,
		source:   source,
		loggedIn: make(map[string]*User),
	}
}

// SetChatCounter installs the chat-message tally drained into each viewer
// sample. Called once during wiring, before the session crons start; leaving
// it unset records NULL chat_messages.
func (s *Sessions) SetChatCounter(counter ChatCounter) { s.chat = counter }

// chatMessages drains the wired counter for one sample tick, or reports nil
// when none is wired — NULL in the row, distinct from a silent tick's 0.
func (s *Sessions) chatMessages() *int {
	if s.chat == nil {
		return nil
	}
	n := s.chat.Drain()
	return &n
}

// SetVideoSource installs the airing-footage source for login/logout events.
// Called once during wiring, before the session crons start; leaving it unset
// records no airing context.
func (s *Sessions) SetVideoSource(v VideoSource) { s.video = v }

// currentVideoID is the clip on screen now, or 0 with no video source wired.
func (s *Sessions) currentVideoID() int {
	if s.video == nil {
		return 0
	}
	return s.video.CurrentVideoID()
}

// airing reports the footage on screen now, for stamping onto a session event.
// The zero Airing — no clip, no playhead — is what an instance with no video
// source records.
func (s *Sessions) airing() events.Airing {
	if s.video == nil {
		return events.Airing{}
	}
	secs := s.video.CurrentProgressSec()
	return events.Airing{VideoID: s.video.CurrentVideoID(), TsSec: &secs}
}

// UpdateSession uses the chatter source to maintain the list of
// currently-logged-in users.
func (s *Sessions) UpdateSession(ctx context.Context) {
	// fetch the latest chatters from the platform
	s.source.UpdateChatters()
	currentChatters := s.source.Chatters()

	// Publish the authoritative chatter total so the admin panel's live console
	// updates the "in chat" number (and flashes it on a change) without a reload.
	eventbus.EmitViewerCount(ctx, s.cfg.Environment, s.cfg.Platform, s.source.ChatterCount())

	// Refresh how many people are watching. Distinct from the chatter total
	// above: chatters are who has spoken, a self-selecting slice, so sizing
	// the audience from it understates it and biases toward whatever provokes
	// typing.
	s.source.UpdateAudience()

	// Persist both totals as a viewer_samples row — the durable half of the
	// emission above, tagged with the clip currently on screen and carrying the
	// tick's chat-message tally.
	viewstats.RecordSample(ctx, s.cfg, s.source.ChatterCount(), s.source.Audience(), s.currentVideoID(), s.chatMessages())

	// One snapshot serves both passes below, so the lock isn't held across the
	// DB work logout does and the login pass costs no per-chatter lock.
	loggedIn := s.sessionSnapshot()

	// log out the people who aren't present
	var departed []string
	for username := range loggedIn {
		if _, ok := currentChatters[username]; !ok {
			departed = append(departed, username)
		}
	}
	s.logoutAll(ctx, departed)

	// log in the chatters missing from the session, so the work scales with
	// the number of arrivals rather than with the size of the audience.
	var arrived []string
	for chatter := range currentChatters {
		if _, ok := loggedIn[chatter]; !ok {
			arrived = append(arrived, chatter)
		}
	}
	s.loginAll(ctx, arrived)
}

// SampleAudience records how many people are watching on an instance that
// tracks no chatters, so its platform has a viewer series beside Twitch's. A
// tick with no reading writes nothing: a platform whose gateway reports no
// viewer count would otherwise fill the table with rows that say nothing.
func (s *Sessions) SampleAudience(ctx context.Context) {
	s.source.UpdateAudience()
	audience := s.source.Audience()
	if !audience.Reported {
		return
	}
	viewstats.RecordAudience(ctx, s.cfg, audience, s.currentVideoID(), s.chatMessages())
}

// LoginIfNecessary checks the list of currently-logged in users and will
// run login() if this user isn't currently logged in
func (s *Sessions) LoginIfNecessary(ctx context.Context, username string) User {
	if user, ok := s.get(username); ok {
		return user
	}
	// they weren't logged in, so note in the DB
	return s.login(ctx, username)
}

// RecordPlatformUserID persists u's platform-side ID and keeps the live
// session entry in step, so later messages from the same chatter short-circuit
// on the already-set field instead of re-issuing the write every time.
func (s *Sessions) RecordPlatformUserID(ctx context.Context, u User, platformUserID string) User {
	RecordPlatformUserID(ctx, &u, platformUserID)
	s.mu.Lock()
	if live, ok := s.loggedIn[u.Username]; ok {
		live.PlatformUserID = u.PlatformUserID
		live.platformUserIDTaken = u.platformUserIDTaken
	}
	s.mu.Unlock()
	return u
}

// LogoutIfNecessary will log out the user if it finds them in the session
func (s *Sessions) LogoutIfNecessary(ctx context.Context, username string) {
	s.logout(ctx, username)
}

// get returns a copy of the logged-in User for username, if present. It takes
// mu; callers must not already hold it. The copy is what makes it safe: the
// map holds *User, and handing that pointer out would let a caller read the
// entry while a miles grant writes it under mu.
func (s *Sessions) get(username string) (User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.loggedIn[username]
	if !ok {
		return User{}, false
	}
	return *user, true
}

// sessionSnapshot returns a copy of every logged-in User, so callers can
// iterate (and do slow DB work per entry) without holding mu. The entries are
// values for the reason described on get.
func (s *Sessions) sessionSnapshot() map[string]User {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := make(map[string]User, len(s.loggedIn))
	for username, user := range s.loggedIn {
		snapshot[username] = *user
	}
	return snapshot
}

// login will record the users presence in the DB
// TODO: do we want to make a DB update here? we could do it on logout()
func (s *Sessions) login(ctx context.Context, username string) User {
	now := time.Now()

	user, err := FindOrCreate(ctx, s.cfg.Platform, username)
	if err != nil {
		slog.ErrorContext(ctx, "error finding or creating user", "err", err, "username", username)
	}
	// A zero ID means FindOrCreate couldn't get a DB row (transient Find error
	// or a failed create). Don't cache an un-saveable user in the session, or
	// every later logout tick would fail save(). Return without logging them in;
	// the next tick retries FindOrCreate and self-heals once the DB recovers.
	if user.ID == 0 {
		slog.WarnContext(ctx, "could not find or create user, skipping login", "username", username)
		return user
	}
	// increment the number of visits
	user.NumVisits = user.NumVisits + 1
	// set the login time
	user.LoggedIn = now
	// assign a session ID to link this login with its eventual logout
	user.sessionID = uuid.New()
	// update the last seen date
	user.LastSeen = now
	// set their last command date yesterday
	user.lastCmd = now.AddDate(0, 0, -1)
	// set their last !location date to yesterday
	user.lastLocation = now.AddDate(0, 0, -1)
	user.save(ctx)

	// just a silly message to confirm subscriber feature is working
	if s.source.IsSubscriber(username) {
		slog.InfoContext(ctx, "subscriber logged in", "username", username)
	}

	// add them to the session
	s.mu.Lock()
	s.loggedIn[username] = &user
	s.mu.Unlock()

	if err := events.Login(ctx, s.cfg, username, user.sessionID, s.airing()); err != nil {
		slog.ErrorContext(ctx, "error creating login event", "err", err)
	}

	return user
}

// sessionBatch bounds how many viewers one batched statement carries.
const sessionBatch = 1000

// loginAll is login for everyone a reconcile tick found arriving, in two
// statements per sessionBatch viewers instead of three to five per viewer: a
// raid or a front page lands thousands of arrivals in one tick, and serial
// logins outlast the tick's interval.
//
// One row Postgres refuses fails its whole statement, so a name the username
// column cannot hold is dropped before the batch is built. A batch that
// fails anyway logs nobody in, and the next tick retries it.
func (s *Sessions) loginAll(ctx context.Context, usernames []string) {
	usernames = slices.DeleteFunc(usernames, func(name string) bool { return !storable(name) })
	for chunk := range slices.Chunk(usernames, sessionBatch) {
		now := time.Now()
		var arrived []User
		// A new row opens at two visits because create() opens with one and
		// login() counts this one on top.
		err := database.GormDB().WithContext(ctx).Raw(`
			INSERT INTO users (username, platform, num_visits, first_seen, last_seen, date_created)
			SELECT name, ?, 2, ?, ?, ? FROM unnest(?::text[]) AS name
			ON CONFLICT (platform, username) DO UPDATE
			SET num_visits = users.num_visits + 1, last_seen = EXCLUDED.last_seen
			RETURNING *`,
			s.cfg.Platform, now, now, now, pq.StringArray(chunk),
		).Scan(&arrived).Error
		if err != nil {
			slog.ErrorContext(ctx, "error logging in arrivals", "err", err, "count", len(chunk))
			continue
		}

		sessions := make([]events.Session, 0, len(arrived))
		s.mu.Lock()
		for i := range arrived {
			user := &arrived[i]
			if _, ok := s.loggedIn[user.Username]; ok {
				// an inbound message logged them in since the tick's snapshot
				continue
			}
			user.LoggedIn = now
			user.sessionID = uuid.New()
			user.lastCmd = now.AddDate(0, 0, -1)
			user.lastLocation = now.AddDate(0, 0, -1)
			s.loggedIn[user.Username] = user
			sessions = append(sessions, events.Session{Username: user.Username, SessionID: user.sessionID})
		}
		s.mu.Unlock()

		if err := events.Logins(ctx, s.cfg, sessions, s.airing()); err != nil {
			slog.ErrorContext(ctx, "error creating login events", "err", err, "count", len(sessions))
		}
		slog.InfoContext(ctx, "logged in arrivals", "count", len(sessions))
	}
}

// storable reports whether a chatter's name fits users.username: valid text
// of at most 64 characters with no NUL.
func storable(username string) bool {
	return utf8.ValidString(username) && !strings.ContainsRune(username, 0) &&
		utf8.RuneCountInString(username) <= 64
}

// logout removes the user from the list of currently-logged in users,
// and updates the DB with their most up-to-date values. It is a no-op for
// anyone not logged in.
func (s *Sessions) logout(ctx context.Context, username string) {
	s.logoutAll(ctx, []string{username})
}

// logoutAll logs out everyone named who is logged in, in three statements
// per sessionBatch viewers — the users rows, the monthly scoreboard, the
// logout events — however many leave at once.
//
// The session entries are claimed (copied and deleted under mu) before
// anything is computed, which makes a logout safe against what runs beside
// it: miles a checkpoint, gift or correction added before the claim are in
// the copy, ones after it find no entry, and of two logouts racing for one
// session (Shutdown against a reconcile tick) only the first closes it.
// saveMu keeps a checkpoint or correction that banked before the claim from
// writing its smaller total after this one.
func (s *Sessions) logoutAll(ctx context.Context, usernames []string) {
	// a session that crossed 24h between checkpoints still reports it
	for _, username := range usernames {
		s.reportLongSession(ctx, username)
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	claimed := make([]User, 0, len(usernames))
	for _, username := range usernames {
		if live, ok := s.loggedIn[username]; ok {
			claimed = append(claimed, *live)
			delete(s.loggedIn, username)
		}
	}
	s.mu.Unlock()
	if len(claimed) == 0 {
		return
	}

	now := time.Now()
	banked := make(map[int]float32, len(claimed))
	sessions := make([]events.Session, len(claimed))
	for i := range claimed {
		u := &claimed[i]
		sessionMiles := s.inFlightMiles(*u)

		// print logout message if they're human
		if !u.IsBot {
			slog.InfoContext(ctx, "logging out user",
				"username", u.Username,
				"duration", durafmt.ParseShort(now.Sub(u.LoggedIn)).String(),
				"session_miles", sessionMiles,
			)
		}

		u.Miles += sessionMiles
		u.LastSeen = now
		banked[u.ID] = sessionMiles

		// extra_miles_earned: the bonus portion of this session the events pairing
		// can't see — community sub-grants received (sessionExtraMiles) plus the 5%
		// subscriber bonus, computed the same way the live award was. Recorded at
		// source; left NULL when zero (most sessions).
		extra := float64(u.sessionExtraMiles)
		if s.IsSubscriber(*u) {
			extra += float64(s.sessionBonus(*u))
		}
		sessions[i] = events.Session{Username: u.Username, SessionID: u.sessionID}
		if extra > 0 {
			sessions[i].ExtraMiles = &extra
		}
	}

	saveAll(ctx, claimed)
	// AddToScores logs its own failure.
	_ = scoreboards.AddToScores(ctx, s.cfg.Platform, scoreboards.CurrentMilesScoreboard(), banked)
	if err := events.Logouts(ctx, s.cfg, sessions, s.airing()); err != nil {
		slog.ErrorContext(ctx, "error creating logout events", "err", err, "count", len(sessions))
	}
}

// saveAll is save for many users: the same four columns, one statement per
// sessionBatch users.
func saveAll(ctx context.Context, users []User) {
	for chunk := range slices.Chunk(users, sessionBatch) {
		ids := make([]int64, len(chunk))
		lastSeen := make([]time.Time, len(chunk))
		visits := make([]int64, len(chunk))
		miles := make([]float32, len(chunk))
		isBot := make([]bool, len(chunk))
		for i, u := range chunk {
			ids[i], lastSeen[i], visits[i], miles[i], isBot[i] = int64(u.ID), u.LastSeen, int64(u.NumVisits), u.Miles, u.IsBot
		}
		err := database.GormDB().WithContext(ctx).Exec(`
			UPDATE users
			SET last_seen = v.last_seen, num_visits = v.num_visits, miles = v.miles, is_bot = v.is_bot
			FROM unnest(?::int[], ?::timestamptz[], ?::int[], ?::real[], ?::bool[])
				AS v(id, last_seen, num_visits, miles, is_bot)
			WHERE users.id = v.id`,
			pq.Int64Array(ids), pq.Array(lastSeen), pq.Int64Array(visits), pq.Float32Array(miles), pq.BoolArray(isBot),
		).Error
		if err != nil {
			slog.ErrorContext(ctx, "error saving users", "err", err, "count", len(chunk))
		}
	}
}

// CheckpointMiles banks every logged-in user's in-flight session miles — into
// users.miles and the monthly scoreboard, the same two writes logout does —
// and records what it banked so logout only counts the remainder. Without it a
// session's accrual lives only in memory until logout, so an ungraceful exit
// discards all of it and the !miles reply reads backwards. Runs on a cron, so
// a crash costs one interval instead of the whole session.
func (s *Sessions) CheckpointMiles(ctx context.Context) {
	// Price each session from a snapshot, so the chatter-source reads the
	// subscriber bonus makes stay outside mu.
	snapshot := s.sessionSnapshot()
	inFlight := make(map[string]float32, len(snapshot))
	for username, user := range snapshot {
		s.reportLongSession(ctx, username)
		if miles := s.inFlightMiles(user); miles > 0 {
			inFlight[username] = miles
		}
	}

	// Bank the miles in memory first, then write them, so the DB work stays
	// outside mu. users.miles is written as a total, so a failed save is made
	// good by the next one. The scoreboard write is an increment and is not
	// retried: a failed tick costs each viewer that interval's miles on the
	// monthly board.
	banked := make(map[int]float32, len(inFlight))
	updated := make([]User, 0, len(inFlight))
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	for username, miles := range inFlight {
		live, ok := s.loggedIn[username]
		if !ok || live.sessionID != snapshot[username].sessionID {
			// logged out mid-checkpoint, which banked the miles itself
			continue
		}
		live.Miles += miles
		live.milesCheckpointed += miles
		banked[live.ID] = miles
		updated = append(updated, *live)
	}
	s.mu.Unlock()
	if s.afterBank != nil {
		s.afterBank()
	}

	saveAll(ctx, updated)
	// AddToScores logs its own failure.
	_ = scoreboards.AddToScores(ctx, s.cfg.Platform, scoreboards.CurrentMilesScoreboard(), banked)
}

// reportLongSession writes the session_over_24h event the first time username's
// session reaches longSessionDuration. Known bots are skipped: they sit in
// chat around the clock by design.
func (s *Sessions) reportLongSession(ctx context.Context, username string) {
	s.mu.Lock()
	live, ok := s.loggedIn[username]
	due := ok && !live.IsBot && !live.longSessionReported && time.Since(live.LoggedIn) >= longSessionDuration
	var sessionID uuid.UUID
	if due {
		live.longSessionReported = true
		sessionID = live.sessionID
	}
	s.mu.Unlock()
	if !due {
		return
	}
	if err := events.SessionOver24h(ctx, s.cfg, username, sessionID); err != nil {
		slog.ErrorContext(ctx, "error creating session_over_24h event", "err", err, "username", username)
	}
}

// isLoggedIn checks if the user is currently logged in
func (s *Sessions) isLoggedIn(username string) bool {
	_, ok := s.get(username)
	return ok
}

// Shutdown loops through all of the logged-in users and logs them out
func (s *Sessions) Shutdown(ctx context.Context) {
	s.mu.Lock()
	usernames := s.sortedUsernameList()
	s.mu.Unlock()
	s.logoutAll(ctx, usernames)
}

// GiveEveryoneMiles gives all logged-in users miles
func (s *Sessions) GiveEveryoneMiles(gift float32) {
	slog.Info("giving all logged-in users gift miles", "gift", gift)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, user := range s.loggedIn {
		user.Miles += gift
		// track the grant separately so logout can record it as extra_miles_earned
		user.sessionExtraMiles += gift
	}
}

// CorrectMiles applies a manual miles delta (may be negative) to a user and
// persists it immediately, to both places a viewer sees their miles: the
// lifetime total and the current monthly scoreboard. If they're logged in, the
// live session copy is adjusted so logout doesn't clobber the correction.
// Returns the new lifetime total and the delta actually applied to it: a
// clawback larger than the lifetime balance removes exactly the balance, so
// the total never goes below zero. The delta is deliberately NOT added to
// sessionExtraMiles — the caller logs a separate correction event carrying it,
// and doing both would double-count.
//
// Both stores move because a correction restores (or removes) miles the viewer
// should have earned by watching, and the monthly board is what !miles leads
// with and the overlay rotates. Gifted miles are the other case and stay
// lifetime-only — see GiveEveryoneMiles.
//
// An error means the correction was not applied at all: the returned total is
// meaningless, so callers must neither report it nor record a correction event
// for it. events is append-only, so an event without the matching users write
// is a permanent divergence in the rollups.
func (s *Sessions) CorrectMiles(ctx context.Context, username string, delta float32) (total, applied float32, err error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	live, ok := s.loggedIn[username]
	var updated User
	if ok {
		delta = clampClawback(live.Miles, delta)
		live.Miles += delta
		updated = *live
	}
	s.mu.Unlock()
	if ok {
		// login() never caches an ID-less user, so this row is always saveable;
		// and the live copy carries the delta either way, so logout re-persists
		// it if this write hits a transient failure.
		updated.save(ctx)
		s.correctMonthly(ctx, updated, delta)
		return updated.Miles, delta, nil
	}
	u, err := FindOrCreate(ctx, s.cfg.Platform, username)
	if err != nil {
		// save() refuses an ID-less user, so there is no total to report: the
		// correction is dropped rather than half-applied.
		return 0, 0, err
	}
	delta = clampClawback(u.Miles, delta)
	u.Miles += delta
	u.save(ctx)
	s.correctMonthly(ctx, u, delta)
	return u.Miles, delta, nil
}

// clampClawback limits a negative delta to the balance it comes out of, so a
// clawback can empty a balance but never take it below zero. A balance already
// at or below zero gives nothing back: clamping against it would turn the
// clawback into a credit.
func clampClawback(balance, delta float32) float32 {
	if delta >= 0 {
		return delta
	}
	return max(delta, -max(balance, 0))
}

// correctMonthly applies a correction's delta to the current monthly
// scoreboard. A negative delta is clamped to the score on the board: miles
// clawed back may have been earned in an earlier month, and a monthly score
// below zero would render that way on the leaderboard overlay.
func (s *Sessions) correctMonthly(ctx context.Context, u User, delta float32) {
	if u.ID == 0 {
		// no DB row, so the lifetime half was dropped too — see above
		return
	}
	board := scoreboards.CurrentMilesScoreboard()
	if delta < 0 {
		owed := u.GetScore(ctx, board)
		if owed < 0 {
			// GetScore's error sentinel. Skip rather than clamp against it —
			// treating -1 as a real score would turn a clawback into a credit.
			return
		}
		if owed+delta < 0 {
			delta = -owed
		}
	}
	if delta == 0 {
		return
	}
	u.AddToScore(ctx, board, delta)
}

// The snapshot helpers below (sortedUsernameList, humanUsernames, humans,
// countHumans, bots, countBots) read loggedIn directly and assume the caller
// holds mu.

// sortedUsernameList creates a list of only usernames, and sort it
func (s *Sessions) sortedUsernameList() []string {
	usernames := make([]string, 0, len(s.loggedIn))
	for username := range s.loggedIn {
		usernames = append(usernames, username)
	}
	slices.Sort(usernames)
	return usernames
}

// humanUsernames drops the bots from a sorted name list — the snapshot counts
// them separately, so naming them too would just make the line longer.
func (s *Sessions) humanUsernames(usernames []string) []string {
	humans := make([]string, 0, len(usernames))
	for _, username := range usernames {
		user := *s.loggedIn[username]
		if user.IsBot {
			continue
		}
		humans = append(humans, user.String())
	}
	return humans
}

// humans returns the users in the session who are not bots
func (s *Sessions) humans() []*User {
	var humans []*User
	for _, user := range s.loggedIn {
		if !user.IsBot {
			humans = append(humans, user)
		}
	}
	return humans
}

// countHumans returns the number of humans in the session
func (s *Sessions) countHumans() int {
	return len(s.humans())
}

// bots returns the users in the session who are known bots
func (s *Sessions) bots() []*User {
	var bots []*User
	for _, user := range s.loggedIn {
		if user.IsBot {
			bots = append(bots, user)
		}
	}
	return bots
}

// countBots returns the number of bots in the session
func (s *Sessions) countBots() int {
	return len(s.bots())
}

// PrintCurrentSession simply prints info about the current session.
// ctx links the snapshot log line to the parent cron-tick span.
func (s *Sessions) PrintCurrentSession(ctx context.Context) {
	s.mu.Lock()
	loggedIn := s.humanUsernames(s.sortedUsernameList())
	humanCount := s.countHumans()
	botCount := s.countBots()
	s.mu.Unlock()

	slog.InfoContext(ctx, "session snapshot",
		"chatters", s.source.ChatterCount(),
		"humans", humanCount,
		"bots", botCount,
		"logged_in", strings.Join(loggedIn, ", "),
	)
}

// LoggedInCount returns the number of users currently in chat.
func (s *Sessions) LoggedInCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.loggedIn)
}

// LoggedInHumans returns the usernames of everyone currently in chat,
// excluding bots.
func (s *Sessions) LoggedInHumans() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.loggedIn))
	for name, u := range s.loggedIn {
		if u.IsBot {
			continue
		}
		names = append(names, name)
	}
	return names
}
