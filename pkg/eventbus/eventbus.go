// Package eventbus publishes tripbot *observation* events to NATS — facts that
// "something happened" (a chat line arrived, the video changed, a viewer
// joined) for any subscriber to observe. The admin panel's live console is the
// first consumer. Every emit is fire-and-forget; when NATS is unconfigured
// (natsclient.Conn() is nil) each emit is a silent no-op.
//
// This is deliberately distinct from two neighbors:
//   - pkg/events — the Postgres-backed append-only session log (login/logout
//     rows). That's durable state; this is ephemeral pub/sub.
//   - onscreens *commands* (ShowMiddleText, ShowTimewarp, …) — imperatives aimed at
//     onscreens-server, with exactly one consumer that acts on them. Those live
//     with the onscreens surface, not here.
//
// Subjects follow the project convention tripbot.<env>.<domain>.<event>;
// envelopes are snake_case JSON carrying emitted_at (RFC3339Nano UTC) so a
// future protobuf schema maps 1-1.
package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/natsclient"
	"github.com/nats-io/nats.go/jetstream"
)

// Publisher is the fire-and-forget publish surface the Emit helpers use. Tests
// inject a fake via SetPublisher; production uses realPublisher, which delegates
// to the pkg/natsclient singleton.
//
// ponytail: Publisher duplicates natsclient.Publisher (identical signature) and
// realPublisher re-implements natsclient's connPublisher. Could collapse onto
// natsclient.Publisher + natsclient.DefaultPublisher(). Kept as an explicit local
// seam for now — deferred 2026-06-29 (ponytail-audit).
type Publisher interface {
	Publish(ctx context.Context, subject string, payload []byte)
}

// realPublisher reads the natsclient singleton lazily on each call so a NATS
// connection that lands after package init (always — main runs after package
// vars) is picked up. Errors are logged, never returned.
type realPublisher struct{}

func (realPublisher) Publish(ctx context.Context, subject string, payload []byte) {
	conn := natsclient.Conn()
	if conn == nil {
		return
	}
	if err := conn.Publish(subject, payload); err != nil {
		slog.ErrorContext(ctx, "eventbus publish failed", "err", err, "subject", subject)
	}
}

// Default is the package publisher the Emit helpers send through. Overridable in
// tests via SetPublisher (mirrors natsclient.SetConn).
var Default Publisher = realPublisher{}

// SetPublisher swaps the package publisher. Tests pass a recording fake; pass
// realPublisher{} to restore.
func SetPublisher(p Publisher) { Default = p }

// nowFn is overridable in tests for a deterministic emitted_at.
var nowFn = func() time.Time { return time.Now().UTC() }

func emittedAt() string { return nowFn().Format(time.RFC3339Nano) }

// subject builds the canonical tripbot.<env>.<domain>.<event> NATS subject.
func subject(env, domain, event string) string {
	return fmt.Sprintf("tripbot.%s.%s.%s", env, domain, event)
}

func emit(ctx context.Context, subj string, ev any) {
	payload, err := json.Marshal(ev)
	if err != nil {
		slog.ErrorContext(ctx, "eventbus marshal failed", "err", err, "subject", subj)
		return
	}
	Default.Publish(ctx, subj, payload)
}

// --- chat.message ---------------------------------------------------------

// ChatMessage is the wire format for tripbot.<env>.chat.message — one incoming
// chat line from whichever platform this instance serves.
//
// It carries enough to act on a message, not just display it: the sender's
// platform id, the message's own id, and the roles the platform reported. A
// subscriber can therefore be identified from the subject alone, without a
// consumer holding a database connection or a platform credential.
type ChatMessage struct {
	// Platform is the streaming platform the line came from ("twitch" /
	// "youtube"). Both per-platform instances publish into the same env's
	// subject, so this is what lets the admin console disambiguate. Empty on
	// events emitted before the tag existed.
	Platform string `json:"platform,omitempty"`
	Username string `json:"username"`
	// UserID is the sender's platform-native stable id. Username is a mutable
	// display name on some platforms, so this is what a consumer keys identity
	// on. Empty for the bot's own mirrored sends, and on any platform that
	// withholds it.
	UserID string `json:"user_id,omitempty"`
	Text   string `json:"text"`
	// MessageID is the platform's own id for this message — what a moderation
	// action addresses. Empty for the bot's own mirrored sends (the platform
	// hasn't assigned one yet at mirror time) and on platforms that surface no
	// id.
	MessageID string `json:"message_id,omitempty"`
	// Moderator, Subscriber, and Broadcaster are the sender's role in the
	// channel as the platform reported it on this message. All three are false
	// both for a viewer with no roles and on a platform that reports none, so a
	// consumer gating on them must know which platforms answer.
	Moderator   bool `json:"moderator,omitempty"`
	Subscriber  bool `json:"subscriber,omitempty"`
	Broadcaster bool `json:"broadcaster,omitempty"`
	// Badges and Emotes are the sender's chat decorations — what a renderer
	// needs to draw the line the way the platform's own client draws it, where
	// the roles above are what a consumer acts on. Badges maps a badge name to
	// its version, which is the part a role bool loses: for "subscriber" the
	// version is the months. Only Twitch reports either, so empty means "this
	// platform reports none", not "this viewer has none".
	Badges map[string]int `json:"badges,omitempty"`
	Emotes []Emote        `json:"emotes,omitempty"`
	// Reply is set when the line answers an earlier one — a viewer's threaded
	// reply on Twitch, or the bot's own answer to a command (which carries only
	// the parent id: the bot never saw the parent's text at send time). Nil on
	// a plain line and on every platform whose chat is flat.
	Reply *ChatReply `json:"reply,omitempty"`
	// MessageType is Twitch's word for a line it singles out: "user_intro"
	// for a chatter's first message in the channel,
	// "channel_points_highlighted" for one paid for with channel points, and
	// the rest of Twitch's list. Empty for an ordinary line, the bot's own
	// sends, and every other platform.
	MessageType string `json:"message_type,omitempty"`
	// Color is the name color the sender picked on their platform, as
	// "#RRGGBB". Empty for a chatter who never picked one, the bot's own
	// sends, and every platform that has no such setting — a renderer then
	// falls back to its own palette.
	Color string `json:"color,omitempty"`
	// VideoID, VideoFile and VideoTsSec are the clip on screen when the line
	// was said, and how far into it — what a reader needs to see what the
	// chatter saw. Empty when the writing instance had no playhead.
	VideoID    int      `json:"video_id,omitempty"`
	VideoFile  string   `json:"video_file,omitempty"`
	VideoTsSec *float64 `json:"video_ts_sec,omitempty"`
	EmittedAt  string   `json:"emitted_at"`
}

// ChatReply is the parent of a threaded chat line. ParentMessageID is the
// message_id of the line being answered; the parent's username, user id and
// text ride along when the platform reported them, so a renderer can show what
// is being answered without a log of its own.
type ChatReply struct {
	ParentMessageID string `json:"parent_message_id"`
	ParentUsername  string `json:"parent_username,omitempty"`
	ParentUserID    string `json:"parent_user_id,omitempty"`
	ParentText      string `json:"parent_text,omitempty"`
}

// Emote is one occurrence of a platform emote inside a chat message's Text —
// the same emote used twice arrives as two entries.
//
// Start and End index Text in code points, not bytes, and End is inclusive, so
// the emote's literal text is the substring Start through End. That is Twitch's
// convention, carried through untranslated because the console indexes strings
// by code point anyway; Go code must convert to []rune first.
//
// ID builds the image URL —
// static-cdn.jtvnw.net/emoticons/v2/<id>/default/<theme>/<scale> for Twitch.
// Third-party emotes (BTTV, FFZ) never appear here: nothing in the platform
// payload marks them, so resolving them needs a per-channel emote fetch and
// belongs wherever the render happens.
type Emote struct {
	ID    string `json:"id"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// ChatMessageSubject returns the subscribe/publish subject for chat messages in
// env. Subscribers (the admin hub) build the same string to subscribe.
func ChatMessageSubject(env string) string { return subject(env, "chat", "message") }

// EmitChatMessage publishes an incoming chat line. Pass the original-case
// username + text (not the lowercased command-parse copy); EmittedAt is
// stamped here, so callers leave it zero.
func EmitChatMessage(ctx context.Context, env string, msg ChatMessage) {
	msg.EmittedAt = emittedAt()
	emit(ctx, ChatMessageSubject(env), msg)
}

// --- viewers.count --------------------------------------------------------

// ViewerCount is the wire format for tripbot.<env>.viewers.count — the
// authoritative chatter total the platform reports, published on each
// chatter-list refresh so the console's "in chat" number updates live.
type ViewerCount struct {
	// Platform is the streaming platform this count is for ("twitch" /
	// "youtube"). Both per-platform instances publish into the same env's
	// subject, so this is what lets the console keep a separate count per
	// platform instead of the instances clobbering one another. Empty on
	// events emitted before the tag existed.
	Platform  string `json:"platform,omitempty"`
	Count     int    `json:"count"`
	EmittedAt string `json:"emitted_at"`
}

// ViewerCountSubject returns the subscribe/publish subject for viewer-count
// updates in env. The console builds the same string to subscribe.
func ViewerCountSubject(env string) string { return subject(env, "viewers", "count") }

// EmitViewerCount publishes the current chatter total for this instance's
// platform. The console compares it to the previous value to flash the count
// green (rising) or red (falling).
func EmitViewerCount(ctx context.Context, env, platform string, count int) {
	emit(ctx, ViewerCountSubject(env), ViewerCount{
		Platform:  platform,
		Count:     count,
		EmittedAt: emittedAt(),
	})
}

// --- video.changed --------------------------------------------------------

// VideoChanged is the wire format for tripbot.<env>.video.changed — published
// when playout switches to a new clip. State is the full state name (e.g.
// "Wyoming"); Flagged marks a no-GPS clip. The console's "now playing" card
// updates from this without a reload.
type VideoChanged struct {
	// Platform is the streaming platform whose playout switched clips ("twitch" /
	// "youtube"). Each platform runs its own playout at an independent corpus
	// position, so both per-platform instances publish into the same env's
	// subject; this is what lets the console keep a separate now-playing card
	// and map trail per platform. Empty on events emitted before the tag
	// existed.
	Platform string  `json:"platform,omitempty"`
	File     string  `json:"file"`
	State    string  `json:"state"`
	Flagged  bool    `json:"flagged"`
	Lat      float64 `json:"lat"` // GPS of the clip; 0/0 + Flagged means no fix
	Lng      float64 `json:"lng"`
	// Heading is the direction of travel at the playhead in degrees clockwise
	// from north, and SpeedMPS the ground speed in meters per second, both
	// read off the clip's per-moment coordinate track. Heading is absent when
	// the van is stopped or the clip has no track; SpeedMPS is absent only
	// without a track, so a stopped van reports 0 with no heading.
	Heading   *float64 `json:"heading,omitempty"`
	SpeedMPS  *float64 `json:"speed_mps,omitempty"`
	EmittedAt string   `json:"emitted_at"`
}

// VideoChangedSubject returns the subscribe/publish subject for video-change
// events in env.
func VideoChangedSubject(env string) string { return subject(env, "video", "changed") }

// EmitVideoChanged publishes a video switch for this instance's platform,
// stamping emitted_at — which doubles as the clip's start time, so the console
// can tick an elapsed timer from it.
func EmitVideoChanged(ctx context.Context, env string, ev VideoChanged) {
	ev.EmittedAt = emittedAt()
	emit(ctx, VideoChangedSubject(env), ev)
}

// --- auth.status ------------------------------------------------------------

// AuthAccount is one identity's token state inside an AuthStatus snapshot.
// Field semantics mirror mytwitch.AccountTokenStatus, but the type is defined
// here so the eventbus stays free of pkg/twitch (and its DB-reaching imports)
// — cmd/tripbot converts at the call site.
type AuthAccount struct {
	Account   string `json:"account"`              // "bot" | "broadcaster" | "youtube" — the consent account selector
	LoginAs   string `json:"login_as,omitempty"`   // the exact platform username/channel to sign in as
	ExpiresAt string `json:"expires_at,omitempty"` // RFC3339Nano UTC; empty when unknown (missing token, or auto-refreshed)
	Reason    string `json:"reason,omitempty"`     // "" healthy, else "missing" | "expired" | "missing_scope: <scopes>"
}

// AuthStatus is the wire format for tripbot.<env>.auth.status.<platform> — a
// full token-state snapshot for one platform instance's identities, emitted on
// a ~30s ticker. Consumers (the standalone console) render per-identity expiry
// countdowns from it; re-auth itself runs through the platform-gateway consent
// flow, so the console builds the re-auth link from the gateway host (mirroring
// how it already handles YouTube), not from this snapshot.
type AuthStatus struct {
	Platform  string        `json:"platform"`
	Accounts  []AuthAccount `json:"accounts"`
	EmittedAt string        `json:"emitted_at"`
}

// AuthStatusSubject returns the publish subject for one platform instance's
// auth snapshots. Unlike the other domains this subject is per-platform — the
// twitch and youtube instances own disjoint identities, and the per-platform
// leaf lets the TRIPBOT_AUTH stream keep a last-value cache of each
// (MaxMsgsPerSubject=1) instead of the instances clobbering one another.
func AuthStatusSubject(env, platform string) string {
	return subject(env, "auth", "status") + "." + platform
}

// AuthStatusWildcard returns the subscribe pattern covering every platform's
// auth snapshots in env.
func AuthStatusWildcard(env string) string { return subject(env, "auth", "status") + ".*" }

// EmitAuthStatus publishes a token-state snapshot for this instance's platform.
func EmitAuthStatus(ctx context.Context, env, platform string, accounts []AuthAccount) {
	emit(ctx, AuthStatusSubject(env, platform), AuthStatus{
		Platform:  platform,
		Accounts:  accounts,
		EmittedAt: emittedAt(),
	})
}

// --- youtube.broadcast ------------------------------------------------------

// YoutubeBroadcast is the wire format for tripbot.<env>.youtube.broadcast — the
// current live YouTube broadcast discovered via the gateway, emitted on a slow
// ticker by the youtube instance. VideoID is the watchable id
// (youtube.com/watch?v=<id>); Privacy is "public"/"unlisted"/"private". Live is
// false when no broadcast is active. The console needs this to link to (and
// embed) an unlisted broadcast, whose channel/handle "/live" redirect only
// resolves a public stream.
type YoutubeBroadcast struct {
	VideoID   string `json:"video_id"`
	Live      bool   `json:"live"`
	Privacy   string `json:"privacy"`
	EmittedAt string `json:"emitted_at"`
}

// YoutubeBroadcastSubject returns the subscribe/publish subject for the current
// YouTube broadcast in env. Only the youtube instance publishes it.
func YoutubeBroadcastSubject(env string) string { return subject(env, "youtube", "broadcast") }

// --- facebook.broadcast ------------------------------------------------------

// FacebookBroadcast is the wire format for tripbot.<env>.facebook.broadcast —
// the Page's current live video discovered via the gateway, emitted on a slow
// ticker by the facebook instance. VideoID is the watchable video object id
// (facebook.com/video.php?v=<id>); BroadcastID is the live-video object id
// (facebook.com/live/producer/<id>); PermalinkURL is the site-relative watch
// path — the only link that resolves an unpublished broadcast (admin-only).
// Privacy is "public"/"unpublished" — "unpublished" is the timeline-hidden
// (admin-only) dry-run state, facebook's analog of a youtube unlisted
// broadcast. Live is false when no broadcast is active. The console needs
// this to badge and link an unpublished rehearsal, which the Page timeline
// never shows.
type FacebookBroadcast struct {
	VideoID      string `json:"video_id"`
	Live         bool   `json:"live"`
	Privacy      string `json:"privacy"`
	BroadcastID  string `json:"broadcast_id"`
	PermalinkURL string `json:"permalink_url"`
	EmittedAt    string `json:"emitted_at"`
}

// FacebookBroadcastSubject returns the subscribe/publish subject for the
// current Facebook broadcast in env. Only the facebook instance publishes it.
func FacebookBroadcastSubject(env string) string { return subject(env, "facebook", "broadcast") }

// EmitFacebookBroadcast publishes the current Facebook broadcast snapshot. A
// last-value cache (TRIPBOT_FACEBOOK, MaxMsgsPerSubject=1) retains the latest
// so a fresh console renders the badge on connect.
func EmitFacebookBroadcast(ctx context.Context, env, videoID, broadcastID, permalinkURL, privacy string, live bool) {
	emit(ctx, FacebookBroadcastSubject(env), FacebookBroadcast{
		VideoID:      videoID,
		Live:         live,
		Privacy:      privacy,
		BroadcastID:  broadcastID,
		PermalinkURL: permalinkURL,
		EmittedAt:    emittedAt(),
	})
}

// EmitYoutubeBroadcast publishes the current YouTube broadcast snapshot. A
// last-value cache (TRIPBOT_YOUTUBE, MaxMsgsPerSubject=1) retains the latest so a
// fresh console renders the link on connect.
func EmitYoutubeBroadcast(ctx context.Context, env, videoID, privacy string, live bool) {
	emit(ctx, YoutubeBroadcastSubject(env), YoutubeBroadcast{
		VideoID:   videoID,
		Live:      live,
		Privacy:   privacy,
		EmittedAt: emittedAt(),
	})
}

// --- obs.stream -------------------------------------------------------------

// OBSStream is the wire format for tripbot.<env>.obs.stream.<platform> — the
// streaming state of one platform's OBS, as the instance's held OBS WebSocket
// connection last read it. State is "inactive"/"reconnecting"/"steady", and is
// empty when Reachable is false — the instance has no live connection to OBS
// and therefore no state to report, which is not the same as a stopped stream.
//
// Published on every read (each poll tick), not only on change, so EmittedAt is
// the freshness of the answer: a subscriber tells a steady stream from a
// snapshot left behind by an instance that died. It is a last-value cache
// (TRIPBOT_OBS, MaxMsgsPerSubject=1), so a fresh subscriber replays the current
// state and then sees every read, most of them repeating it.
type OBSStream struct {
	Platform  string `json:"platform"`
	State     string `json:"state,omitempty"`
	Reachable bool   `json:"reachable"`
	EmittedAt string `json:"emitted_at"`
}

// OBSStreamSubject returns the publish subject for one platform instance's OBS
// stream state. Per-platform for the same reason auth.status is: each instance
// watches its own OBS deployment, and the leaf lets TRIPBOT_OBS retain a
// last value per platform instead of the instances clobbering one another.
func OBSStreamSubject(env, platform string) string {
	return subject(env, "obs", "stream") + "." + platform
}

// OBSStreamWildcard returns the subscribe pattern covering every platform's OBS
// stream state in env.
func OBSStreamWildcard(env string) string { return subject(env, "obs", "stream") + ".*" }

// EmitOBSStream publishes this instance's OBS streaming state.
func EmitOBSStream(ctx context.Context, env, platform, state string, reachable bool) {
	emit(ctx, OBSStreamSubject(env, platform), OBSStream{
		Platform:  platform,
		State:     state,
		Reachable: reachable,
		EmittedAt: emittedAt(),
	})
}

// --- egress.state -----------------------------------------------------------

// EgressState is platform-gateway's snapshot of one platform's broadcast egress:
// whether the platform reports the stream live, plus the gateway's prose detail
// (e.g. TikTok's relay binding, Facebook's published/unpublished state). Published
// as a full snapshot on a ticker and after an operator start/stop, never as a delta.
// Ingest server/key are deliberately absent: those stay on the in-cluster HTTP response.
//
// tripbot declares the subject and the TRIPBOT_EGRESS last-value stream; the
// gateway is the only publisher, so there is no Emit helper here.
type EgressState struct {
	Platform   string `json:"platform"`
	Configured bool   `json:"configured"` // false when the platform has no egress credential yet (the HTTP route's 503)
	Live       bool   `json:"live"`
	Title      string `json:"title,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Lifecycle  string `json:"lifecycle,omitempty"` // platform-native lifecycle; YouTube only
	EmittedAt  string `json:"emitted_at"`
}

// EgressStateSubject returns the publish subject for one platform's egress
// state. Per-platform so TRIPBOT_EGRESS retains a last value per platform.
func EgressStateSubject(env, platform string) string {
	return subject(env, "egress", "state") + "." + platform
}

// EgressStateWildcard returns the subscribe pattern covering every platform's
// egress state in env.
func EgressStateWildcard(env string) string { return subject(env, "egress", "state") + ".*" }

// LastEgressState reads the egress snapshot TRIPBOT_EGRESS retains for one
// platform. The error is jetstream.ErrMsgNotFound when the gateway has published
// nothing for it yet; a nil js is an error too, so a caller with NATS off falls
// back the same way it does for a missing snapshot. Freshness is the caller's
// call: the stream keeps the last value however old it is.
func LastEgressState(ctx context.Context, js jetstream.JetStream, env, platform string) (EgressState, error) {
	if js == nil {
		return EgressState{}, errors.New("egress state: jetstream unavailable")
	}
	stream, err := js.Stream(ctx, egressStreamName)
	if err != nil {
		return EgressState{}, err
	}
	raw, err := stream.GetLastMsgForSubject(ctx, EgressStateSubject(env, platform))
	if err != nil {
		return EgressState{}, err
	}
	var s EgressState
	if err := json.Unmarshal(raw.Data, &s); err != nil {
		return EgressState{}, fmt.Errorf("egress state: decode: %w", err)
	}
	return s, nil
}

// --- audio.bed --------------------------------------------------------------

// AudioBed is the wire format for tripbot.<env>.audio.bed.<platform> — one
// platform instance's background-audio bed, as its bed store holds it. Bed is
// the selection and Playing what is audible; they differ only while the audio
// watchdog has a fallback standing in for the radio. Track is the fallback album track's
// title and is empty on the radio, whose song comes from the station's metadata through GET
// /api/audio rather than from the store.
//
// The option lists (stations, voicings) are deliberately absent: they change
// on a deploy, not on a click, and GET
// /api/audio still serves them.
type AudioBed struct {
	Platform     string          `json:"platform"`
	Bed          string          `json:"bed"`
	Playing      string          `json:"playing"`
	Station      string          `json:"station"`
	Voicing      string          `json:"voicing"`
	PlayingAlbum string          `json:"playing_album,omitempty"`
	Track        string          `json:"track,omitempty"`
	Pending      *AudioBedSwitch `json:"pending,omitempty"`
	EmittedAt    string          `json:"emitted_at"`
}

// AudioBedSwitch is a bed switch waiting out the store's delay. At is when it
// lands, as a timestamp rather than GET /api/audio's seconds-left: a retained
// message is read at an unknown time after it was sent, so only a deadline
// stays true.
type AudioBedSwitch struct {
	Bed     string `json:"bed"`
	Station string `json:"station,omitempty"`
	Voicing string `json:"voicing,omitempty"`
	At      string `json:"at"`
}

// AudioBedSubject returns the publish subject for one platform instance's bed.
// Per-platform because each instance owns its own OBS's bed.
func AudioBedSubject(env, platform string) string {
	return subject(env, "audio", "bed") + "." + platform
}

// AudioBedWildcard returns the subscribe pattern covering every platform's bed.
func AudioBedWildcard(env string) string { return subject(env, "audio", "bed") + ".*" }

// EmitAudioBed publishes bed, stamped now.
func EmitAudioBed(ctx context.Context, env string, bed AudioBed) {
	bed.EmittedAt = emittedAt()
	emit(ctx, AudioBedSubject(env, bed.Platform), bed)
}

// --- flags.snapshot ---------------------------------------------------------

// FeatureFlags is the wire format for tripbot.<env>.flags.snapshot.<platform> —
// every feature flag one platform instance evaluates, as GET /api/flags serves
// them. Flags are rows per platform, so each instance speaks for its own.
type FeatureFlags struct {
	Platform  string        `json:"platform"`
	Flags     []FeatureFlag `json:"flags"`
	EmittedAt string        `json:"emitted_at"`
}

// FeatureFlag is one flag in a FeatureFlags snapshot.
type FeatureFlag struct {
	Key                 string   `json:"key"`
	Description         string   `json:"description"`
	Enabled             bool     `json:"enabled"`
	EnabledForUsernames []string `json:"enabled_for_usernames,omitempty"`
	EnabledForRoles     []string `json:"enabled_for_roles,omitempty"`
	TargetRemovalDate   string   `json:"target_removal_date,omitempty"`
}

// FeatureFlagsSubject returns the publish subject for one platform's flags.
func FeatureFlagsSubject(env, platform string) string {
	return subject(env, "flags", "snapshot") + "." + platform
}

// FeatureFlagsWildcard returns the subscribe pattern covering every platform's
// flags.
func FeatureFlagsWildcard(env string) string { return subject(env, "flags", "snapshot") + ".*" }

// EmitFeatureFlags publishes one platform's flag snapshot, stamped now.
func EmitFeatureFlags(ctx context.Context, env, platform string, flags []FeatureFlag) {
	emit(ctx, FeatureFlagsSubject(env, platform), FeatureFlags{
		Platform:  platform,
		Flags:     flags,
		EmittedAt: emittedAt(),
	})
}

// --- chat.deleted -----------------------------------------------------------

// ChatDeleted is the wire format for tripbot.<env>.chat.deleted — a moderation
// removal of chat already published on chat.message, so a consumer holding the
// log can strike or drop the lines it names. It rides the TRIPBOT_CHAT stream
// beside the messages it addresses, so a replay from the stream applies the
// removal in the same order the platform did and a restarted console does not
// resurrect a deleted line.
//
// MessageID set names one message (the platform's own id, the same value the
// matching ChatMessage carries). MessageID empty means every message by UserID
// — a timeout, ban, or clear-user action, which Twitch reports as one event
// with no message list.
//
// platform-gateway is the only publisher (its EventSub session is where the
// platform reports the removal), so there is no Emit helper here; tripbot
// declares the subject and the stream.
type ChatDeleted struct {
	Platform  string `json:"platform"`
	UserID    string `json:"user_id"`              // the sender whose line(s) were removed
	Username  string `json:"username,omitempty"`   // their login, for a consumer that logs by name
	MessageID string `json:"message_id,omitempty"` // one message; empty = all of user_id's
	EmittedAt string `json:"emitted_at"`
}

// ChatDeletedSubject returns the subscribe/publish subject for chat removals in
// env. The console builds the same string to subscribe.
func ChatDeletedSubject(env string) string { return subject(env, "chat", "deleted") }

// --- chat.mode --------------------------------------------------------------

// ChatMode is the wire format for tripbot.<env>.chat.mode.<platform> — the
// restrictions a platform's chat holds, as the gateway last read them. The
// Twitch gateway reads them from Helix when its chat session connects and follows
// channel.chat_settings.update after that.
//
// SlowSeconds is 0 when slow mode is off. FollowerMinutes is absent when
// followers-only is off, and 0 when it admits any follower. A consumer counts
// slow mode down from its own caller's last send: the platform doesn't say when
// that was.
//
// platform-gateway is the only publisher, so there is no Emit helper here.
type ChatMode struct {
	Platform        string `json:"platform"`
	SlowSeconds     int    `json:"slow_seconds"`
	FollowerMinutes *int   `json:"follower_minutes,omitempty"`
	SubscribersOnly bool   `json:"subscribers_only"`
	EmoteOnly       bool   `json:"emote_only"`
	UniqueOnly      bool   `json:"unique_only"`
	EmittedAt       string `json:"emitted_at"`
}

// ChatModeWildcard returns the subscribe pattern covering every platform's chat
// mode in env.
func ChatModeWildcard(env string) string { return subject(env, "chat", "mode") + ".*" }

// --- chat.held --------------------------------------------------------------

// ChatHeld is the wire format for tripbot.<env>.chat.held.<platform> — every
// chat message AutoMod is holding for a moderator's ruling, as the gateway last
// saw them. Twitch has no read of the held queue, so the gateway follows
// automod.message.hold and automod.message.update and publishes the whole list
// on each change; the stream retains it, so a client that connects after a hold
// still sees it. Held is empty, not absent, once the queue clears.
//
// platform-gateway is the only publisher, so there is no Emit helper here.
type ChatHeld struct {
	Platform  string        `json:"platform"`
	Held      []HeldMessage `json:"held"`
	EmittedAt string        `json:"emitted_at"`
}

// HeldMessage is one message in ChatHeld. Category and Level are AutoMod's
// reason for holding it (e.g. "swearing", 1–4).
type HeldMessage struct {
	MessageID string `json:"message_id"`
	Author    string `json:"author"`
	AuthorID  string `json:"author_id"`
	Text      string `json:"text"`
	Category  string `json:"category"`
	Level     int    `json:"level"`
	HeldAt    string `json:"held_at"`
}

// ChatHeldWildcard returns the subscribe pattern covering every platform's held
// queue in env.
func ChatHeldWildcard(env string) string { return subject(env, "chat", "held") + ".*" }

// --- chat.subscriber --------------------------------------------------------

// SubscriberEvent is the wire format for tripbot.<env>.chat.subscriber — a
// notable community event (new follow, new sub, gifted subs, a resub with a
// message, a raid, a shared watch streak, or a paid gift) the console surfaces in its chat panel: a distinctly-styled inline
// line for every kind, plus a large celebratory banner for the sub kinds. Kind
// selects the treatment and which of the optional fields carry meaning:
//
//	follow → username, and the follower's profile when the platform gave one:
//	         followers, account_created_at, broadcaster_type
//	         and their history on this channel when they have one:
//	         miles, guesses, guesses_correct
//	sub    → username, tier
//	gift   → username (the gifter, or "" when is_anonymous), tier, gift_count
//	resub  → username, tier, months (cumulative), streak, message
//	raid   → username (the raiding channel)
//	watch_streak → username, streak (consecutive broadcasts watched), message
//	tip    → username, gift_name, gift_count (times sent), message, effect
//
// Emitted core (not streamed): these are live-only "don't miss it" moments —
// there's nothing to replay for a viewer who wasn't watching, and the console
// deliberately never re-animates a past event on reload.
type SubscriberEvent struct {
	// Platform is the streaming platform the event came from; empty on events
	// emitted before the tag existed. Twitch's kinds all arrive from EventSub;
	// the other platforms send only follows, found by the follower diff.
	Platform  string `json:"platform,omitempty"`
	Kind      string `json:"kind"`     // "follow" | "sub" | "gift" | "resub" | "raid" | "watch_streak" | "tip"
	Username  string `json:"username"` // the actor; "" for an anonymous gifter
	Tier      string `json:"tier,omitempty"`
	Months    int    `json:"months,omitempty"`     // cumulative months (resub)
	Streak    int    `json:"streak,omitempty"`     // consecutive months (resub), 0 when the subscriber hides it; consecutive broadcasts (watch_streak)
	GiftCount int    `json:"gift_count,omitempty"` // subs gifted in this event (gift); times the gift was sent (tip)
	// GiftName is what a paid gift was, as display text: "Rose", "$5.00 Super
	// Chat" (tip). A "gift" is gifted subscriptions; a "tip" is a TikTok gift
	// or a YouTube paid message.
	GiftName string `json:"gift_name,omitempty"`
	// Effect is what a paid gift set off on stream ("timewarp"); empty when it
	// moved nothing — effects switched off, or one was still playing (tip).
	Effect      string `json:"effect,omitempty"`
	IsAnonymous bool   `json:"is_anonymous,omitempty"` // anonymous gifter (gift)
	Message     string `json:"message,omitempty"`      // the text the viewer shared with it (resub, watch_streak, tip)
	// Followers is how many accounts follow the actor's own channel (follow).
	// A pointer because zero is an answer: nil means the profile wasn't read.
	Followers        *int    `json:"followers,omitempty"`
	AccountCreatedAt string  `json:"account_created_at,omitempty"` // RFC 3339; when the actor's account was made (follow)
	BroadcasterType  string  `json:"broadcaster_type,omitempty"`   // "affiliate" | "partner"; empty for an ordinary account (follow)
	AvatarURL        string  `json:"avatar_url,omitempty"`         // the actor's profile picture (follow)
	Miles            float32 `json:"miles,omitempty"`              // the actor's lifetime miles on this channel (follow)
	Guesses          int64   `json:"guesses,omitempty"`            // answerable state guesses the actor has made (follow)
	GuessesCorrect   int64   `json:"guesses_correct,omitempty"`    // how many of Guesses were right (follow)
	EmittedAt        string  `json:"emitted_at"`
}

// SubscriberEventSubject returns the subscribe/publish subject for subscriber
// events in env. The console builds the same string to subscribe.
func SubscriberEventSubject(env string) string { return subject(env, "chat", "subscriber") }

// EmitSubscriberEvent publishes one subscriber event. Callers build the struct
// (Kind + the fields that kind carries); EmittedAt is stamped here.
func EmitSubscriberEvent(ctx context.Context, env string, ev SubscriberEvent) {
	ev.EmittedAt = emittedAt()
	emit(ctx, SubscriberEventSubject(env), ev)
}

// --- JetStream streams (durable history) ----------------------------------
//
// Two subjects need to survive a tripbot reboot so the admin live console can
// backfill on load: chat.message (the chat log) and video.changed (the
// now-playing card + the live-map breadcrumb trail). Each gets its own stream
// so its retention cap is independent — a stream's MaxMsgs is whole-stream, and
// these two want different depths. Publishers are unchanged: a core publish to a
// subject a stream covers is captured automatically. viewers.count is NOT
// streamed — it's a momentary value with nothing to replay.

const (
	chatStreamName     = "TRIPBOT_CHAT"
	videoStreamName    = "TRIPBOT_VIDEO"
	authStreamName     = "TRIPBOT_AUTH"
	youtubeStreamName  = "TRIPBOT_YOUTUBE"
	facebookStreamName = "TRIPBOT_FACEBOOK"
	obsStreamName      = "TRIPBOT_OBS"
	egressStreamName   = "TRIPBOT_EGRESS"
	audioStreamName    = "TRIPBOT_AUDIO"
	flagsStreamName    = "TRIPBOT_FLAGS"
	chatModeStreamName = "TRIPBOT_CHAT_MODE"
	chatHeldStreamName = "TRIPBOT_CHAT_HELD"
)

// Retention caps sized so a console restart's backfill refills its in-memory
// buffers (tripbot-console/src/console/hub.py: CHAT_RING_SIZE=100,
// MAP_TRAIL_SIZE=1000 breadcrumbs *per platform*). Every platform's tripbot
// publishes video.changed to the one shared subject, so the video cap is the
// per-platform trail length times the supported-platform count — otherwise a
// fresh console seeds each map trail with only cap/platforms points and the
// trail looks stubby until it grows back live.
const (
	chatStreamMaxMsgs  = 500
	videoStreamMaxMsgs = 5000 // 1000-point trail × 5 platforms
)

// EnsureStreams idempotently declares the JetStream streams backing the admin
// live console's durable buffers. Both are file-backed and bounded to the most
// recent N messages (DiscardOld), so the hub replays recent history after a
// restart and JetStream evicts the oldest beyond the cap.
//
// No-op when js is nil (NATS off / JetStream unavailable) — the hub then falls
// back to live-only core subscriptions. Safe on every startup:
// CreateOrUpdateStream reconciles config in place, so changing a cap later just
// updates the stream. Stream names are constant: each env runs its own NATS in
// its own namespace, so there's no cross-env collision.
func EnsureStreams(ctx context.Context, js jetstream.JetStream, env string) error {
	if js == nil {
		return nil
	}
	configs := []jetstream.StreamConfig{
		{
			Name:        chatStreamName,
			Description: "Admin live-console chat history (bounded recent ring), with the removals that apply to it.",
			Subjects:    []string{ChatMessageSubject(env), ChatDeletedSubject(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			MaxMsgs:     chatStreamMaxMsgs,
		},
		{
			Name:        videoStreamName,
			Description: "Admin live-console video.changed history (now-playing + map trail).",
			Subjects:    []string{VideoChangedSubject(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			MaxMsgs:     videoStreamMaxMsgs,
		},
		{
			Name:        authStreamName,
			Description: "Last-known auth.status snapshot per platform instance (last-value cache).",
			Subjects:    []string{AuthStatusWildcard(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			// One retained message per subject leaf (= per platform): a fresh
			// console replays exactly the latest snapshot from each instance,
			// then live updates arrive on the same subscription.
			MaxMsgsPerSubject: 1,
		},
		{
			Name:        obsStreamName,
			Description: "Last-known OBS stream state per platform instance (last-value cache).",
			Subjects:    []string{OBSStreamWildcard(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			// One retained message per platform leaf, same as auth.status.
			MaxMsgsPerSubject: 1,
		},
		{
			Name:        egressStreamName,
			Description: "Last-known egress.state snapshot per platform (last-value cache); published by platform-gateway.",
			Subjects:    []string{EgressStateWildcard(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			// One retained message per platform leaf, same as auth.status.
			MaxMsgsPerSubject: 1,
		},
		{
			Name:        audioStreamName,
			Description: "Last-known background-audio bed per platform instance (last-value cache).",
			Subjects:    []string{AudioBedWildcard(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			// One retained message per platform leaf, same as auth.status.
			MaxMsgsPerSubject: 1,
		},
		{
			Name:              flagsStreamName,
			Description:       "Last-known feature-flag snapshot per platform instance (last-value cache).",
			Subjects:          []string{FeatureFlagsWildcard(env)},
			Storage:           jetstream.FileStorage,
			Retention:         jetstream.LimitsPolicy,
			Discard:           jetstream.DiscardOld,
			MaxMsgsPerSubject: 1,
		},
		{
			Name:              chatModeStreamName,
			Description:       "Last-known chat mode per platform (last-value cache); published by platform-gateway.",
			Subjects:          []string{ChatModeWildcard(env)},
			Storage:           jetstream.FileStorage,
			Retention:         jetstream.LimitsPolicy,
			Discard:           jetstream.DiscardOld,
			MaxMsgsPerSubject: 1,
		},
		{
			Name:              chatHeldStreamName,
			Description:       "Last-known AutoMod held queue per platform (last-value cache); published by platform-gateway.",
			Subjects:          []string{ChatHeldWildcard(env)},
			Storage:           jetstream.FileStorage,
			Retention:         jetstream.LimitsPolicy,
			Discard:           jetstream.DiscardOld,
			MaxMsgsPerSubject: 1,
		},
		{
			Name:        youtubeStreamName,
			Description: "Last-known YouTube broadcast snapshot (last-value cache).",
			Subjects:    []string{YoutubeBroadcastSubject(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			// One retained message: a fresh console renders the current
			// watch/embed link on connect, then live updates follow.
			MaxMsgsPerSubject: 1,
		},
		{
			Name:        facebookStreamName,
			Description: "Last-known Facebook broadcast snapshot (last-value cache).",
			Subjects:    []string{FacebookBroadcastSubject(env)},
			Storage:     jetstream.FileStorage,
			Retention:   jetstream.LimitsPolicy,
			Discard:     jetstream.DiscardOld,
			// One retained message: a fresh console renders the current
			// badge/link on connect, then live updates follow.
			MaxMsgsPerSubject: 1,
		},
	}
	names := make([]string, 0, len(configs))
	for _, cfg := range configs {
		if _, err := js.CreateOrUpdateStream(ctx, cfg); err != nil {
			return fmt.Errorf("ensure stream %s: %w", cfg.Name, err)
		}
		names = append(names, cfg.Name)
	}
	slog.InfoContext(ctx, "jetstream streams ensured", "streams", strings.Join(names, ","), "env", env)
	return nil
}
