package chatbot

import (
	"context"
	"sync"
	"time"

	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/feature"
	"github.com/adanalife/tripbot/pkg/natsclient"
	onscreensClient "github.com/adanalife/tripbot/pkg/onscreens-client"
	playoutClient "github.com/adanalife/tripbot/pkg/playout-client"
)

var Uptime time.Time

// App holds injectable dependencies for the chatbot. cmd/tripbot constructs the
// live one with New(); tests instantiate it directly with fakes.
type App struct {
	// Cfg is this App's view of the tripbot config. New() stores the cfg it
	// was handed; tests set a literal with just the fields their commands
	// read (ChannelName for admin checks, Environment for event emits, …).
	Cfg *c.TripbotConfig
	// Platform names the streaming platform this App serves ("twitch" /
	// "youtube" / "tiktok"). It gates which commands are indexed for dispatch
	// (indexCommands): Twitch runs the full registry, YouTube and TikTok run
	// the v1 allowlist. Empty is treated as Twitch. Set from cfg.Platform
	// in New().
	Platform string
	// Version is the build-time version stamp (-X main.version), passed
	// through New() by cmd/tripbot for !version to report. Empty on a
	// directly-constructed App, which !version reports as "dev".
	Version string
	// botless, when true, makes the rotating Chatter / !help lines advertise
	// promo copy (follow on Twitch, interactivity coming soon) instead of
	// command ads — for a YouTube instance running with inbound chat disabled,
	// where no command can respond. Set in New() from
	// cfg.Platform == "youtube" && !cfg.YouTubeInboundEnabled. The
	// zero value (false) keeps the normal per-platform command-filtered help,
	// so directly-constructed test Apps are unaffected unless they opt in.
	botless bool
	// recentComments is each chatter's latest comment, which a gift's find
	// effect takes as its query (see effectFind).
	recentCommentsMu sync.Mutex
	recentComments   map[string]recentComment
	// repliesOnScreen routes a command's answer to the reply overlay as well as
	// to Chat. Set by the Connect* of a platform the bot can read but not post
	// to, where the overlay is the only place a viewer can see the answer.
	repliesOnScreen bool
	// Onscreens drives the OBS browser-source overlays for chat-triggered
	// effects (leaderboards, flags, middle-text). Tests inject a no-op fake.
	Onscreens Onscreens
	// Playout drives playback operations (timewarp, jump, skip, back). Tests
	// inject a no-op fake; production uses the realPlayout adapter.
	Playout Playout
	// lastRaidFrom / lastRaidAt remember the most recent raid so RecordRaid can
	// fold a quick repeat from the same channel into one thank-you. raidMu
	// guards them: EventSub runs each event's handler on its own goroutine.
	raidMu       sync.Mutex
	lastRaidFrom string
	lastRaidAt   time.Time
	// Video reads / refreshes the currently-playing dashcam video. Tests
	// inject a no-op fake; production uses the realVideo adapter.
	Video Video
	// Chat sends chat output to the streaming platform. Tests inject a
	// recordingChat to assert on messages; production uses the gateway-backed
	// adapter (wrapped in the console mirror) that the platform's Connect*
	// installs. The provider-neutral seam: every platform's ChatClient drops in
	// here without touching command code.
	Chat ChatClient
	// Sessions is the pkg/users surface: command-time queries plus the
	// inbound login lifecycle and the follower/subscriber access reads. Tests
	// inject a recordingSessions to assert lookups and stage results;
	// production uses the realSessions adapter built by NewSessionsAdapter.
	Sessions Sessions
	// Flags evaluates feature flag values for command-time gating. Tests
	// inject noopFlags{} (every key false); New() defaults it to an empty
	// in-memory client (same fail-closed contract) for the startup window
	// before cmd/tripbot assigns the Postgres-backed client once the DB
	// connection is up.
	Flags feature.FlagClient
	// Cron stops the background scheduler during !shutdown. Defaults to
	// noopCron{} (set in New(), also what tests use); cmd/tripbot assigns the
	// constructed gocron.Scheduler — which satisfies Cron directly — once
	// cron has started.
	Cron Cron
	// Geocoder turns GPS coords into a place name for !location. Tests inject
	// a recordingGeocoder / noopGeocoder; production uses realGeocoder which
	// delegates to the pkg/geo default installed by connectViaGateway.
	Geocoder Geocoder
	// Weather returns historical conditions at a point for !weather. Tests
	// inject noopWeather; production uses pkg/weather's keyless Open-Meteo
	// archive client.
	Weather Weather
	// Twitch is the command-time Twitch Helix surface (follow lookups today).
	// Tests inject a recordingTwitch; production uses the gatewayTwitch adapter,
	// which reaches the platform-gateway (the out-of-process Helix service).
	Twitch Twitch
	// OBS drives live OBS WebSocket tweaks for chat commands — currently just
	// !refreshoverlays respawning the browser sources. Tests inject a fake;
	// production uses realOBS (which dials per call via pkg/obs).
	OBS OBS
	// Search runs visual search over the dashcam corpus for !find — it requests
	// a query embedding from the video-pipeline responder over NATS and runs the
	// pgvector cosine search. Tests inject a fake; production uses realSearch.
	Search Search
	// Beds reads and switches the background-audio bed for !audio. Tests inject
	// a fake; cmd/tripbot assigns the same *beds.Store the console's /api/audio
	// drives. Nil until then, which !audio reports as unavailable.
	Beds Beds
	// Scoreboards reads the miles / correct-guess leaderboards and credits a
	// correct guess. Tests inject a recordingScoreboards to stage rows and
	// assert credits; production uses realScoreboards.
	Scoreboards Scoreboards
	// Events records viewer-lifecycle events (subscribe, unsubscribe, miles
	// correction) to the append-only events table. Tests inject a noopEvents;
	// production uses realEvents.
	Events Events
	// ChatCounter tallies inbound chat messages for the chat-rate half of the
	// viewer-sample tick. cmd/tripbot wires the viewstats.MessageCounter it
	// shares with the session cron; nil (tests, an instance with no sampling)
	// leaves messages uncounted.
	ChatCounter ChatCounter
	// Ignores is the bot's ignore list: a sender on it is recorded and shown in
	// the console but never reaches the command path. cmd/tripbot wires the
	// platform's ignorelist.List once the DB is up; nil ignores no one.
	Ignores IgnoreList

	// commands is this App's command registry (built by buildRegistry);
	// singleWordLookup / multiWordLookup index it by trigger + alias for
	// dispatch. Built by indexCommands(), called from New() at construction.
	// Replaces the former package-level globals so the registry travels with
	// the App.
	commands         []Command
	singleWordLookup map[string]*Command
	multiWordLookup  map[string]*Command

	// helpMessages is the platform-filtered subset of c.HelpMessages — the
	// rotating !help / Chatter lines, minus any whose command isn't enabled on
	// this App's platform (so a YouTube instance doesn't advertise !miles etc.).
	// helpIndex walks it; randomized at indexCommands() so each restart starts
	// on a different line.
	helpMessages []string
	helpIndex    int

	// guessMisses remembers each chatter's most recent wrong !guess this round,
	// so the next miss can hint warmer or colder. Entries stamped before
	// lastTimewarpTime belong to a previous round and are ignored rather than
	// cleaned up — a timewarp resets every hint trail for free.
	guessMissesMu sync.Mutex
	guessMisses   map[string]guessMiss

	// reportedAt is when each chatter's last !report went out, so a repeat
	// inside reportCooldown can't spam Discord and Sentry.
	reportedAtMu sync.Mutex
	reportedAt   map[string]time.Time
	// reportWindowStart opens the current channel-wide report alert window,
	// reportAlertsSent counts the alerts that have gone out in it, and
	// reportsHeld the reports held back since the last alert; all guarded by
	// reportedAtMu.
	reportWindowStart time.Time
	reportAlertsSent  int
	reportsHeld       int
	// lastFind is when the last !find search ran, channel-wide.
	lastFindMu sync.Mutex
	lastFind   time.Time
	// finds tracks the !find searches running off the chat loop.
	finds sync.WaitGroup
	// lastReveal is the most recent chat command that named where the van is
	// (!location, !state, or a !jump to a named state), so a guess at that
	// state soon after is stamped with who gave the answer away and how long
	// before.
	// Channel-wide, unlike the per-viewer guess cooldown: the piggyback on
	// someone else's answer is the thing being measured.
	lastRevealMu sync.Mutex
	lastReveal   reveal

	// flood holds the limiter state for the emergency rate-limit switches.
	flood floodGuard
}

// reveal is one answer-naming command: who, which, when, and the state it
// named.
type reveal struct {
	by, command, state string
	at                 time.Time
}

// revealWindow is how long a reveal keeps counting against guesses at the
// state it named. Clips run three minutes and a drive stays in one state for
// many of them, so the answer outlives the clip it was given on; past the
// window, the same state back on screen is footage chat has to place afresh.
const revealWindow = 10 * time.Minute

// New constructs an App wired with the production (realX) dependency adapters,
// with its command registry built and indexed. version is the build-time stamp
// !version reports. cmd/tripbot builds the live App
// with this and owns it; nothing in the package holds a singleton. Construction
// touches no network or DB — the realX adapters are lazy.
func New(version string, cfg *c.TripbotConfig) *App {
	a := &App{
		Cfg:         cfg,
		Platform:    cfg.Platform,
		Version:     version,
		botless:     cfg.Platform == platformYouTube && !cfg.YouTubeInboundEnabled,
		Onscreens:   realOnscreens{c: onscreensClient.New(natsclient.DefaultPublisher(), cfg.Environment, cfg.Platform)},
		Playout:     realPlayout{c: playoutClient.New(cfg.PlayoutHost, natsclient.DefaultPublisher(), cfg.Environment, cfg.Platform), platform: cfg.Platform},
		Video:       realVideo{corpora: cfg.Corpora},
		Chat:        disconnectedChat{},
		Sessions:    realSessions{},
		Flags:       feature.NewInMemoryClient(nil),
		Cron:        noopCron{},
		Geocoder:    realGeocoder{},
		Weather:     realWeather,
		OBS:         realOBS{},
		Search:      realSearch{env: cfg.Environment, corpora: cfg.Corpora},
		Scoreboards: realScoreboards{cfg: cfg},
		Events:      realEvents{cfg: cfg},
	}
	// Wired after the literal because the adapter selector takes the App itself.
	a.Twitch = newTwitch(a)
	a.indexCommands()
	return a
}

const followerMsg = "Right now only followers of the channel can run unlimited commands :)"
const subscriberMsg = "You must be a subscriber to run that command :)"

// wrongPlatformMsg answers a command that exists but isn't dispatchable here.
// The %s is the trigger as the viewer typed it.
const wrongPlatformMsg = "Sorry, %s doesn't work on this platform :("

// Emergency switches for a chat flood, flipped from the admin console's flags
// list. On means the measure is in force, so a missing row reads as normal
// operation. They are channel-wide: evaluated with no per-user targeting.
const (
	// modsOnlyFlagKey drops every command from a non-mod without a reply or
	// an event row.
	modsOnlyFlagKey = "emergency.commands_mods_only"
	// followerGateFlagKey turns on the RequiresFollow access check, which
	// first-time viewers otherwise never meet.
	followerGateFlagKey = "emergency.follower_gate"
	// quietFollowsFlagKey records new follows without the chat thank-you.
	quietFollowsFlagKey = "emergency.quiet_follows"
	// userCooldownFlagKey lets each non-mod run one command per userCooldown.
	userCooldownFlagKey = "emergency.user_cooldown"
	// commandBudgetFlagKey caps non-mod commands at channelBudget per
	// channelBudgetWindow.
	commandBudgetFlagKey = "emergency.command_budget"
	// noRepliesFlagKey runs non-mods' commands without answering them.
	noRepliesFlagKey = "emergency.no_replies"
	// skipChatLogFlagKey stops logging and storing ordinary chat lines.
	skipChatLogFlagKey = "emergency.skip_chat_log"
	// findOffFlagKey turns !find off for everyone but the broadcaster.
	findOffFlagKey = "emergency.find_off"
	// noNamesFlagKey keeps viewer names off the overlay: the timewarp credit
	// is blanked, the miles and guess leaderboards stay in chat only, and the
	// leaderboard rotation pauses.
	noNamesFlagKey = "emergency.no_names_on_screen"
)

// emergency reads one of the emergency switches.
func (a *App) emergency(ctx context.Context, key string) bool {
	return a.Flags.Bool(ctx, key, feature.EvalContext{})
}

// Chatter is designed to post a randomized message on a timer.
// Right now it just posts random "help messages."
// ctx is forward-compat plumbing — a.Chat.Say doesn't take ctx yet, so it's
// not propagated into the chat write.
func (a *App) Chatter(_ context.Context) {
	// the "/me " twitch emote prefix adds some color on Twitch; gatewayYouTubeChat.Say
	// strips it (it would render as literal text on YouTube).
	a.sayBackground("/me " + a.help())
}

// help returns the next rotating help message for this App's platform and
// advances the index. Empty when no help messages are enabled (guards against
// a divide-by-zero on the modulo).
func (a *App) help() string {
	if len(a.helpMessages) == 0 {
		return ""
	}
	text := a.helpMessages[a.helpIndex]
	a.helpIndex = (a.helpIndex + 1) % len(a.helpMessages)
	return text
}
