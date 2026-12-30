package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/adanalife/tripbot/pkg/achievements"
	"github.com/adanalife/tripbot/pkg/bedprefs"
	"github.com/adanalife/tripbot/pkg/bootstrap"
	"github.com/adanalife/tripbot/pkg/chatbot"
	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"github.com/adanalife/tripbot/pkg/database"
	"github.com/adanalife/tripbot/pkg/discord"
	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/eventsub"
	"github.com/adanalife/tripbot/pkg/feature"
	"github.com/adanalife/tripbot/pkg/gateway"
	"github.com/adanalife/tripbot/pkg/ignorelist"
	"github.com/adanalife/tripbot/pkg/instrumentation"
	"github.com/adanalife/tripbot/pkg/knownbots"
	"github.com/adanalife/tripbot/pkg/locationfeed"
	"github.com/adanalife/tripbot/pkg/natsclient"
	"github.com/adanalife/tripbot/pkg/obs"
	"github.com/adanalife/tripbot/pkg/obs/audiowatchdog"
	"github.com/adanalife/tripbot/pkg/obs/beds"
	"github.com/adanalife/tripbot/pkg/obs/watchdog"
	onscreensClient "github.com/adanalife/tripbot/pkg/onscreens-client"
	playoutClient "github.com/adanalife/tripbot/pkg/playout-client"
	"github.com/adanalife/tripbot/pkg/rollups"
	"github.com/adanalife/tripbot/pkg/rotatorstore"
	"github.com/adanalife/tripbot/pkg/server"
	mytwitch "github.com/adanalife/tripbot/pkg/twitch"
	"github.com/adanalife/tripbot/pkg/users"
	"github.com/adanalife/tripbot/pkg/video"
	"github.com/adanalife/tripbot/pkg/viewstats"
	"github.com/go-co-op/gocron/v2"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"runtime/debug"
)

var cronTracer = otel.Tracer("github.com/adanalife/tripbot/cmd/tripbot/cron")

// tracedJob wraps a cron callback in a span so each tick shows up as its
// own trace, records run-count / duration / last-run-timestamp metrics
// per job, and recovers panics so a single failing job doesn't kill the
// scheduler goroutine. The scheduler's job ctx is the span's parent and
// is threaded into fn, so DB queries (otelsql) and outbound HTTP
// (otelhttp) nest under cron.<name> in Tempo as children of the cron tick.
// jobTimeout bounds every scheduled job's tick. The scheduler hands each tick
// the process context, which has no deadline, so without this a job that hangs
// on a slow upstream hangs forever: gocron runs ticks in their own goroutines,
// so most jobs leak one per tick, and rollups.Reconcile — the one job in
// LimitModeReschedule — stops running entirely after a single hang, silently.
//
// Every job is one gateway call (itself bounded at 15s), one playout read, one
// NATS publish, or one incremental DB transaction; none sleeps or paginates, so
// two minutes is an order of magnitude above the slowest legitimate tick. It is
// also below the 5m interval of the reschedule-mode job, so a timed-out
// Reconcile is picked up on the next tick rather than skipping one.
const jobTimeout = 2 * time.Minute

func tracedJob(name string, fn func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(ctx, jobTimeout)
		defer cancel()
		ctx, span := cronTracer.Start(ctx, "cron."+name,
			trace.WithAttributes(attribute.String("cron.job", name)))
		defer span.End()
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "cron panic recovered",
					"job", name,
					"err", fmt.Sprintf("%v", r),
					"stack", string(debug.Stack()),
				)
				instrumentation.Cron.Panic(name)
				span.SetStatus(codes.Error, fmt.Sprintf("panic: %v", r))
			}
			instrumentation.Cron.Observe(name, time.Since(start).Seconds(), time.Now().Unix())
		}()
		fn(ctx)
	}
}

// version and sha are overridable at build time via
// -ldflags "-X main.version=... -X main.sha=...".
var (
	version = "dev"
	sha     = "unknown"
)

// printVersion reports the build stamp and whether --version was asked for,
// so the release gate can read the stamp off the binary itself.
func printVersion(args []string) bool {
	if len(args) < 2 || args[1] != "--version" {
		return false
	}
	fmt.Println(version, sha)
	return true
}

// Tripbot holds the bot process's runtime dependencies and wiring. The boot
// sequence (Run) and graceful shutdown are methods on it, so startup ordering
// is explicit and the deps are fields rather than package-level globals.
type Tripbot struct {
	version string

	// cfg is the process config, loaded once in main and threaded into every
	// constructor — nothing reads a package-level config global.
	cfg *c.TripbotConfig

	// app is the chatbot App that owns the command registry and runs chat
	// commands + inbound handlers. Constructed in NewTripbot; connectViaGateway
	// installs its outbound chat client, and eventsub / cron register its
	// methods. cmd owns this App; the package holds no singleton.
	app *chatbot.App

	// beds owns which background-audio bed this platform's OBS is playing and
	// applies switches to it. Constructed in startBackgroundAudio and shared by
	// the console API (/api/audio) and the audio watchdog (album advance).
	beds *beds.Store

	// scheduler is the background cron scheduler, constructed in startCron and
	// shared by scheduleBackgroundJobs (job registration) and shutdown
	// (Shutdown). Also assigned onto t.app.Cron so the !shutdown command can
	// stop it.
	scheduler gocron.Scheduler

	// knownBots is the outside bot list new accounts are checked against,
	// constructed beside sessions and refreshed by a background job.
	knownBots *knownbots.List

	// srv is the console-API / metrics HTTP server, constructed in NewTripbot.
	// cmd installs the build version through it (SetVersion) and starts it
	// (Start). The rich admin panel lives in the standalone tripbot-console;
	// this server holds the /api/* endpoints the console proxies, plus /health,
	// /metrics, and /version.
	srv *server.Server

	// player owns "what's currently playing" — the single process-wide
	// instance, constructed in NewTripbot. The 60s cron tick refreshes it
	// (GetCurrentlyPlaying); findInitialVideo + shutdown read it; it's
	// wrapped into the chatbot Video adapter (NewVideoAdapter) so commands read
	// the same state, and it publishes video.changed to NATS for the console.
	player *video.Player

	// sessions tracks who's currently in chat (the login map) + the
	// lifetime-miles leaderboard — the single process-wide instance,
	// constructed in NewTripbot. Cron jobs refresh it (UpdateSession /
	// UpdateLeaderboard); boot hydrates it (InitLeaderboard); shutdown
	// flushes it (Shutdown); assigned onto the chatbot App (via the Sessions
	// adapter) and into discord so they read the same state. One *Sessions
	// per chat provider is the multi-provider seam.
	sessions *users.Sessions

	// audienceMu guards lastAudience, the concurrent-viewer reading the
	// session cron refreshes and reads back within the same tick.
	audienceMu   sync.Mutex
	lastAudience viewstats.Audience

	// discordSession is set by startDiscord when the Discord bot is enabled
	// for this env; shutdown calls Stop on it to deregister the per-guild
	// slash commands. Nil when Discord stays gated off.
	discordSession *discord.Session

	// flagClient is the process-wide feature flag evaluator. Initialized to an
	// empty in-memory client so unknown keys evaluate to false during the brief
	// startup window before startFeatureFlags swaps in the Postgres-backed
	// client — same fail-closed contract as pkg/feature.
	flagClient feature.FlagClient

	// rotatorStore owns the console-edited corner-rotator copy in Postgres.
	// Retained past the /api/rotators wiring so the NATS on-connect callback can
	// republish every stored platform's copy, refilling the last-value cache
	// onscreens-server restores from. Nil until startRotatorEditing runs.
	rotatorStore *rotatorstore.Store

	// gateway is the HTTP client for the platform-gateway — the single Helix
	// caller. Non-nil on a Twitch instance (TWITCH_API_URL is
	// set); nil on a non-Twitch instance, which never reaches the Twitch Helix
	// paths (all gated behind platformIsTwitch). The shared client the
	// non-chatbot Helix callers (the OBS watchdog's live-check, the chat-send
	// path) route through.
	gateway *gateway.Client

	// locationFeed publishes the currently-playing clip's location, state, date,
	// weather, and sunset to the onscreens rotators on a timer — the values their
	// $variables resolve to, and on a stream where no command can reply the
	// passive stand-in for the !location / !date hints. Runs on every instance,
	// since an authored $variable can appear in any platform's copy.
	locationFeed *locationfeed.Emitter
}

// newGatewayClient builds the platform-gateway client when TWITCH_API_URL is
// set (a Twitch instance), else returns nil (a non-Twitch instance has no
// Twitch Helix surface). Stateless and side-effect free, so it's safe to
// construct at NewTripbot time.
func newGatewayClient(cfg *c.TripbotConfig) *gateway.Client {
	if cfg.TwitchAPIURL == "" {
		return nil
	}
	return gateway.New(cfg.TwitchAPIURL)
}

// NewTripbot constructs a Tripbot with default runtime state. Dependencies
// that need I/O or ordering (the scheduler, Discord session,
// Postgres-backed flag client) are filled in by the boot-sequence methods.
func NewTripbot(version string, cfg *c.TripbotConfig) *Tripbot {
	t := &Tripbot{
		version: version,
		cfg:     cfg,
		app:     chatbot.New(version, cfg),
		srv:     server.New(cfg),
		player: video.NewPlayer(
			cfg,
			onscreensClient.New(natsclient.DefaultPublisher(), cfg.Environment, cfg.Platform),
			playoutClient.New(cfg.PlayoutHost, natsclient.DefaultPublisher(), cfg.Environment, cfg.Platform),
		),
		flagClient: feature.NewInMemoryClient(nil),
		gateway:    newGatewayClient(cfg),
	}
	// The audience source routes chatter refresh + the follower check through
	// the gateway; with none wired the refreshes no-op and the follower check
	// fails closed. It reads t.gateway lazily, so wiring it here against the
	// partially-built t is fine.
	t.sessions = users.New(t.cfg, gatewayChatterSource{t: t})
	// One tally shared by both halves of the chat-rate sample: the chatbot
	// increments it per inbound message, the session tick drains it into each
	// viewer_samples row.
	chatCounter := &viewstats.MessageCounter{}
	t.app.ChatCounter = chatCounter
	t.sessions.SetChatCounter(chatCounter)
	// Stamp login/logout events with what's airing, so joins and leaves can be
	// attributed to the footage that earned them.
	t.sessions.SetVideoSource(playerVideoSource{t: t})
	// Classify a view-bot on its first login rather than waiting on !makebot.
	// Filled by the Twitch-only knownbots.Refresh job; empty elsewhere.
	t.knownBots = knownbots.New(knownbots.URL)
	t.sessions.SetBotRegistry(t.knownBots)
	// Feed the rotators what's playing, so their $variables resolve. Reuses the
	// chatbot's Geocoder and Weather adapters (the pkg/geo default is installed by
	// whichever Connect* path this platform takes).
	t.locationFeed = locationfeed.New(
		onscreensClient.New(natsclient.DefaultPublisher(), t.cfg.Environment, t.cfg.Platform),
		t.app.Geocoder,
		t.app.Weather,
	)
	return t
}

func main() {
	if printVersion(os.Args) {
		return
	}
	printBanner()
	NewTripbot(version, c.Load()).Run()
}

// printBanner prints the repo-root banner.txt if it's there. The file is a
// local-dev nicety and isn't copied into the container image, so an absent
// file is the ordinary production case and prints nothing — hence the ignored
// error.
func printBanner() {
	if art, err := os.ReadFile("banner.txt"); err == nil {
		fmt.Print(string(art))
	}
}

// platformIsTwitch reports whether this instance serves Twitch. Empty
// Platform is treated as Twitch, matching the chatbot registry's contract.
func (t *Tripbot) platformIsTwitch() bool {
	return t.cfg.Platform == "" || t.cfg.Platform == "twitch"
}

// Run performs the various steps to get the bot running. The spine —
// telemetry, HTTP server, player, sessions, cron, feature flags, NATS, the
// admin hub — is platform-neutral and runs on every instance; only the
// chat-transport bring-up swaps on STREAM_PLATFORM. Twitch-only steps (broadcaster
// token plumbing, EventSub, subscriber polling, the admin chat-send
// subscriber, Discord) are gated off non-Twitch instances.
func (t *Tripbot) Run() {
	slog.Info("tripbot starting", "version", t.version, "platform", t.cfg.Platform)
	// ctx is canceled on SIGINT/SIGTERM; every background goroutine hangs
	// off it and the HTTP server uses it to trigger its graceful drain.
	// When the blocking chat loop returns, t.shutdown runs the cleanup
	// sequence and the process exits 0 — there is no separate
	// signal-handler goroutine.
	ctx, flush := bootstrap.Start("tripbot", t.version, t.cfg)
	defer flush()
	t.srv.SetVersion(t.version)
	t.srv.SetUserFlags(t.sessions) // the console's presence report flips is_bot / exclude_from_leaderboard through it
	t.srv.SetPlayhead(t.player)    // the console's map walks its pin along the clip on screen
	httpDone := t.startHttpServer(ctx)
	t.findInitialVideo()
	// after findInitialVideo: its DB round-trip proves the DB is reachable
	t.recordDeploy(ctx)
	t.recordSchemaDeploy(ctx)
	instrumentation.ChannelLive.OnTransition = t.streamTransitionHook() // before any liveness poll starts below
	go t.reportOrphanedSessions(ctx, time.Now())
	t.app.Video = chatbot.NewVideoAdapter(t.player, t.cfg.Corpora)          // commands read the same Player the cron refreshes
	t.app.Sessions = chatbot.NewSessionsAdapter(t.cfg.Platform, t.sessions) // command-time queries
	// Set after findInitialVideo so a restart doesn't re-award achievements for
	// the clip already on screen.
	t.player.OnChange = func(ctx context.Context, v video.Video) {
		// The minimap, the state flag and the rotators' $variables move with the
		// clip, not at the feed's next tick. Off this goroutine: a geocode or
		// weather lookup inside Emit must not hold up the jump that got here.
		go t.locationFeed.Emit(context.WithoutCancel(ctx), v)
		// Award viewer achievements on each clip transition. Twitch-only:
		// it's the instance with presence tracking, and achievements key off
		// who's in chat. Collected silently: nothing is said in chat until the
		// viewer-facing design exists, and only the console's owner sees them,
		// on a chatter's card.
		if !t.platformIsTwitch() {
			return
		}
		for _, msg := range achievements.HandleVideoChange(ctx, t.cfg, v, t.sessions.LoggedInHumans()) {
			slog.InfoContext(ctx, "achievement awarded", "award", msg)
		}
	}
	t.sessions.InitLeaderboard(context.Background())
	t.startFeatureFlags(ctx)
	t.startRotatorEditing()
	t.startIgnoreList(ctx)
	// Install the outbound chat client before anything that can post through
	// it: EventSub's follow/sub announcements, the cron's rotators, and the
	// chat.send subscriber all start below.
	chat := t.gatewayPlatform()
	if chat.apiURL != "" {
		chat.connect()
	}
	if t.platformIsTwitch() {
		if t.gateway == nil {
			// There is no in-process Helix fallback, so audience polls, the
			// follower check, and broadcaster send have no backend here.
			// Real deploys always wire TWITCH_API_URL; this is local/CI.
			slog.WarnContext(ctx, "no TWITCH_API_URL: Twitch audience/follower/broadcaster-send features disabled (gateway not wired)")
		}
		t.loadTwitchToken(ctx)     // provides the broadcaster token EventSub needs
		t.setUpTwitchCredentials() // required for the below
		t.updateSubscribers()
		t.getCurrentUsers()
		t.startEventSub(ctx)
	}
	t.startCron()
	t.startNATS(ctx)
	t.player.EmitCurrentVideo(ctx) // after startNATS: publishes the current video.changed for the standalone console
	if t.platformIsTwitch() {
		// after startNATS: the first auth.status snapshot for the standalone
		// console. The twitch.EmitAuthStatus cron job keeps it fresh.
		t.emitAuthStatus(ctx)
	}
	t.startOBSRefreshSubscriber(ctx)  // after startNATS: per-platform (each instance owns its OBS)
	t.startFindRunSubscriber(ctx)     // after startNATS: per-platform (each instance drives its playout)
	t.startChatDeletedSubscriber(ctx) // after startNATS: per-platform (each instance's rows carry its platform)
	// Poll this instance's OBS WebSocket for streaming state + render/output
	// stats, stamping the series with the platform. These obs_* gauges feed
	// the stream-health dashboards and alerts.
	go obs.PollStreamingActive(ctx, t.cfg.Environment, t.cfg.Platform, 30*time.Second)
	t.startBackgroundAudio(ctx)         // every platform: owns its own OBS's bed
	t.startBackgroundAudioWatchdog(ctx) // recovers radio outages; advances album tracks
	go t.publishConsoleState(ctx)       // after startNATS + startBackgroundAudio: bed + flags for the console
	t.startStreamWatchdog(ctx)          // twitch, tiktok, youtube: recovers a stream the platform stopped showing
	if t.platformIsTwitch() {
		// chat.send subjects are per-env, not per-platform — both platform
		// instances would receive every admin send, so only the Twitch instance
		// (which owns the bot/broadcaster identities the command names)
		// subscribes.
		t.startChatSendSubscriber(ctx) // after startNATS: needs the conn and t.app.Chat
		t.startDiscord(ctx)            // Discord stays Twitch-side for v1
	}
	t.connectViaGateway(ctx, chat) // blocks until shutdown
	t.shutdown(httpDone)
}

// gatewayPlatform describes how one non-Twitch platform reaches its chat. All
// of them go through a platform-gateway service: outbound via its SendChat,
// inbound via its GET /v1/chat/inbound poll, so tripbot holds no credential for
// any of them. What differs is the URL, which outbound client gets installed,
// and whether the inbound poll runs at all.
type gatewayPlatform struct {
	name    string // platform slug, used in log messages
	envVar  string // config var holding the gateway URL; named in the error when unset
	apiURL  string // that var's value
	connect func() // installs the outbound chat client on the App

	// directions describes the platform's chat reach for the log line.
	// "inbound only" platforms have no post API — TikTok's webcast protocol is
	// observe-only, Instagram's Graph API can read live comments but not create
	// them — so their outbound client drops sends.
	directions string

	// reportsLiveness marks a platform whose chat poll is also its only
	// liveness signal, so the poll should write the live gauge. TikTok has no
	// broadcast-discovery tick, and the webcast room the gateway tracks for
	// chat is the same room viewers watch — so that poll is what catches a room
	// reaped out from under a healthy OBS push. Platforms with their own
	// discovery tick leave it off rather than have two writers fight over one
	// gauge.
	reportsLiveness bool

	// longPolls marks a gateway that holds an otherwise-empty inbound request
	// open until a message arrives, so the poller shouldn't sleep afterwards.
	// Only Twitch, whose gateway terminates IRC and therefore has a message to
	// wait for rather than an API to re-query.
	longPolls bool

	// reportsChatConnection marks a platform whose inbound poll is the signal for
	// "is the bot in chat" — true where the gateway holds a chat transport open
	// that can be down independently of the platform being live. Twitch's chat is
	// reachable off-stream, so this is a different question from liveness and
	// feeds a different gauge.
	reportsChatConnection bool

	// skipInbound turns the inbound poll off, leaving outbound and the
	// background jobs running. Only YouTube uses it: the poll is the expensive
	// YouTube Data API spend, and until the quota extension lands the instance
	// runs bot-less. inboundOffReason is logged in its place.
	skipInbound      bool
	inboundOffReason string
	inboundOffFix    string
}

// gatewayPlatform returns the descriptor for this instance's platform. An
// unrecognized platform falls through to youtube (empty PLATFORM never reaches
// here — platformIsTwitch claims it).
func (t *Tripbot) gatewayPlatform() gatewayPlatform {
	switch t.cfg.Platform {
	case "", "twitch":
		// gateway-twitch terminates the channel's IRC connection and re-serves it
		// on the shared inbound contract, so tripbot holds no chat credential here
		// either. Liveness stays with the OBS-side watchdog — Twitch chat is
		// reachable whether or not the channel is streaming — but the poll does
		// report whether the bot can reach chat at all.
		return gatewayPlatform{
			name: "twitch", envVar: "TWITCH_API_URL", apiURL: t.cfg.TwitchAPIURL,
			connect: t.app.ConnectTwitchViaGateway, directions: "inbound + outbound",
			longPolls: true, reportsChatConnection: true,
		}
	case "facebook":
		// The gateway owns the Page access token and the live-video resolution,
		// so outbound sends land as a Page comment on the live video.
		return gatewayPlatform{
			name: "facebook", envVar: "FACEBOOK_API_URL", apiURL: t.cfg.FacebookAPIURL,
			connect: t.app.ConnectFacebookViaGateway, directions: "inbound + outbound",
		}
	case "instagram":
		// The broadcast itself is started by a human — there is no API to go
		// live on Instagram — so the poller idles on rediscovery until one
		// appears.
		return gatewayPlatform{
			name: "instagram", envVar: "INSTAGRAM_API_URL", apiURL: t.cfg.InstagramAPIURL,
			connect: t.app.ConnectInstagramViaGateway, directions: "inbound only",
		}
	case "tiktok":
		return gatewayPlatform{
			name: "tiktok", envVar: "TIKTOK_API_URL", apiURL: t.cfg.TikTokAPIURL,
			connect: t.app.ConnectTikTokViaGateway, directions: "inbound only",
			reportsLiveness: true,
		}
	default:
		return gatewayPlatform{
			name: "youtube", envVar: "YOUTUBE_API_URL", apiURL: t.cfg.YouTubeAPIURL,
			connect: t.app.ConnectYouTubeViaGateway, directions: "inbound + outbound",
			skipInbound:      !t.cfg.YouTubeInboundEnabled,
			inboundOffReason: "youtube inbound chat disabled (bot-less mode); outbound + jobs only",
			inboundOffFix:    "set YOUTUBE_INBOUND_ENABLED=true to read chat",
		}
	}
}

// connectViaGateway starts p's inbound chat and blocks until shutdown. Boot
// installs p's outbound client earlier, before anything that posts.
//
// The gateway URL is required — without it there's no way to reach the platform
// — but a missing one is not fatal: the instance comes up Ready with everything
// else working and no chat, logging loudly. Same "stay up with limited
// functionality" contract as loadTwitchToken.
func (t *Tripbot) connectViaGateway(ctx context.Context, p gatewayPlatform) {
	if p.apiURL == "" {
		slog.ErrorContext(ctx, p.envVar+" unset; "+p.name+" chat disabled",
			"fix", "set "+p.envVar+" to the gateway-"+p.name+" service URL")
		<-ctx.Done()
		return
	}

	if p.skipInbound {
		// Outbound posting (rotators) and the background jobs stay up, but no
		// command responds. The chatbot serves promo copy instead of command
		// ads (see enabledHelpMessages).
		slog.WarnContext(ctx, p.inboundOffReason, "gateway", p.apiURL, "fix", p.inboundOffFix)
	} else {
		poller := t.app.NewGatewayChatPoller(p.apiURL)
		if p.reportsLiveness {
			poller = poller.ReportsLiveness()
		}
		if p.longPolls {
			poller = poller.LongPolls()
		}
		if p.reportsChatConnection {
			poller = poller.ReportsChatConnection()
		}
		go poller.Run(ctx)
		slog.InfoContext(ctx, p.name+" chat via gateway ("+p.directions+")", "gateway", p.apiURL)
	}

	// nothing else to do on the main goroutine — the poller and HTTP server
	// run until shutdown begins.
	<-ctx.Done()
}

// featureFlagRefreshInterval is how often the Postgres-backed flag client
// re-reads the feature_flags table. 30s is chat-acceptable lag for
// dark-launches and kill-switches; revisit if a use case wants instant.
const featureFlagRefreshInterval = 30 * time.Second

// startFeatureFlags brings up the Postgres-backed feature flag client and
// installs it into the chatbot package. Non-fatal: a startup failure (DB
// hiccup, missing migration) logs loudly and leaves chatbot's package-level
// empty in-memory client in place — every flag evaluates to its default
// (false) until the next restart loads cleanly. Mirrors the loadTwitchToken
// "stay up with limited functionality" pattern.
func (t *Tripbot) startFeatureFlags(ctx context.Context) {
	fc, err := feature.NewPostgresClient(ctx, database.GormDB(), featureFlagRefreshInterval, t.cfg.Platform)
	if err != nil {
		slog.WarnContext(ctx, "feature flag client init failed; flags will default to off",
			"fix", "ensure migration 013_create_feature_flags has run",
			"err", err)
		return
	}
	t.flagClient = fc
	t.app.Flags = fc   // command-time flag gating reads the same Postgres-backed client
	t.srv.SetFlags(fc) // the console's /api/flags endpoints read/toggle the same client
	go fc.Start(ctx)
}

// startRotatorEditing wires the console's /api/rotators surface: the Postgres
// store that owns the edited corner-rotator copy, and the NATS publisher that
// pushes a save to the platform's onscreens-server. Needs only the DB, so it
// runs before NATS is up; the stream-declare and republish happen on connect
// (see ensureRotatorCopyPublished).
//
// Without it the endpoints answer 503 and the overlays run the copy compiled
// into onscreens-server — copy editing must never be what keeps the bot down.
func (t *Tripbot) startRotatorEditing() {
	t.rotatorStore = rotatorstore.New(database.GormDB())
	t.srv.SetRotators(t.rotatorStore,
		onscreensClient.New(natsclient.DefaultPublisher(), t.cfg.Environment, t.cfg.Platform))
}

// startIgnoreList loads this platform's chat ignore list and hands the one
// in-memory copy to both readers: the chatbot, which checks every inbound
// message against it, and the console's /api/chat/ignores. A failed load is
// logged and the list starts empty, so the console can still add to it, and
// the load is retried each minute until the stored ignores are back in force.
func (t *Tripbot) startIgnoreList(ctx context.Context) {
	list := ignorelist.New(database.GormDB(), t.cfg.Platform)
	if err := list.Load(ctx); err != nil {
		slog.ErrorContext(ctx, "couldn't load the chat ignore list, retrying each minute", "err", err)
		go func() {
			list.KeepLoading(ctx, time.Minute)
			if ctx.Err() == nil {
				slog.InfoContext(ctx, "chat ignore list loaded on a retry")
			}
		}()
	}
	t.app.Ignores = list
	t.srv.SetIgnores(list)
}

// ensureRotatorCopyPublished declares the rotator-copy last-value stream and
// republishes every stored platform's copy onto it. Runs from the NATS
// on-connect callback — at boot and after every reconnect — so it executes
// against a live server. Repeating it is safe: the copy comes from the
// Postgres record of truth, which a console save writes before it publishes.
//
// The republish is the repair path for that cache: it rides a local-path PVC
// that `talosctl upgrade` wipes even with --preserve, so refilling it from the
// Postgres record of truth is what keeps a wipe from costing hand-authored copy.
// Best-effort per platform — a failure logs, and the next restart or console
// save covers it.
func (t *Tripbot) ensureRotatorCopyPublished(ctx context.Context) {
	if err := natsclient.RetryDeclare(ctx, func(ctx context.Context) error {
		return onscreensClient.EnsureRotatorConfigStream(ctx, natsclient.JetStream(), t.cfg.Environment)
	}); err != nil {
		slog.WarnContext(ctx, "rotator config stream setup failed; edits won't survive an onscreens restart",
			"err", err)
	}
	if t.rotatorStore == nil {
		return
	}
	platforms, err := t.rotatorStore.Platforms(ctx)
	if err != nil {
		slog.WarnContext(ctx, "couldn't list stored rotator copy to republish",
			"fix", "ensure migration 037_create_onscreens_rotators has run", "err", err)
		return
	}
	pub := onscreensClient.New(natsclient.DefaultPublisher(), t.cfg.Environment, t.cfg.Platform)
	for _, platform := range platforms {
		cfg, _, err := t.rotatorStore.GetOrDefault(ctx, platform)
		if err != nil {
			slog.WarnContext(ctx, "couldn't read stored rotator copy", "err", err, "platform", platform)
			continue
		}
		if err := pub.PublishRotatorConfig(ctx, platform, cfg); err != nil {
			slog.WarnContext(ctx, "couldn't republish rotator copy", "err", err, "platform", platform)
		}
	}
	if len(platforms) > 0 {
		slog.InfoContext(ctx, "republished stored rotator copy", "platforms", len(platforms))
	}
}

// startNATS connects to the in-cluster NATS broker and declares the JetStream
// streams that back the standalone tripbot-console's durable history. Optional —
// when NATS_URL is empty the connection is skipped and publishes no-op silently.
//
// EnsureStreams declares the JetStream streams the standalone tripbot-console
// consumes (chat + video history), so they exist before the publishers emit.
// It runs in the on-connect callback so it executes against a live server
// even when the first dial loses the boot race and the client connects late,
// and again after every reconnect so a NATS restart that wiped its storage
// gets its streams back. A declare that fails while JetStream is still
// recovering is retried with a bounded backoff. It no-ops when JetStream is
// unavailable (a server without JetStream) — publishes then fall back to
// live-only core subjects, so a stream-declare failure must not be fatal.
func (t *Tripbot) startNATS(ctx context.Context) {
	natsclient.Connect(t.cfg.NatsURL, "tripbot", func(*nats.Conn) {
		if err := natsclient.RetryDeclare(ctx, func(ctx context.Context) error {
			return eventbus.EnsureStreams(ctx, natsclient.JetStream(), t.cfg.Environment)
		}); err != nil {
			slog.WarnContext(ctx, "jetstream stream setup failed; console will run without durable history",
				"err", err)
		}
		t.ensureRotatorCopyPublished(ctx)
	})
}

// authStatusInterval is how often the instance publishes its auth.status
// snapshot. Matches the in-process panel's 30s pollAuth cadence — token expiry
// moves on the order of minutes/hours, and the TRIPBOT_AUTH last-value stream
// means a freshly-connected console is at most one interval stale.
const authStatusInterval = 30 * time.Second

// emitAuthStatus publishes this instance's token state to
// tripbot.<env>.auth.status.twitch. The in-process admin hub ignores the
// subject (it polls token state directly); the standalone console is the
// consumer. Snapshots are assembled here — not in pkg/eventbus — so the
// eventbus stays free of pkg/twitch imports.
//
// Run once from Run, after NATS is up so the first snapshot isn't published
// into a connecting client, then on authStatusInterval as a cron job. Only the
// Twitch instance holds tokens: YouTube auth lives entirely on the
// platform-gateway (gateway-youtube owns the oauth_tokens youtube row), so a
// youtube instance has no token state to report and the job is Twitch-gated
// with the rest. (Surfacing YouTube auth status to the console is the gateway's
// job once it grows a NATS publisher — tracked separately.)
func (t *Tripbot) emitAuthStatus(ctx context.Context) {
	eventbus.EmitAuthStatus(ctx, t.cfg.Environment, "twitch", t.twitchAuthAccounts())
}

// twitchAuthAccounts converts the live Twitch token state (bot + broadcaster)
// into the eventbus wire shape.
func (t *Tripbot) twitchAuthAccounts() []eventbus.AuthAccount {
	statuses := mytwitch.TokenStatuses(t.cfg.BotUsername, t.cfg.ChannelName)
	accounts := make([]eventbus.AuthAccount, 0, len(statuses))
	for _, s := range statuses {
		expiresAt := ""
		if !s.ExpiresAt.IsZero() {
			expiresAt = s.ExpiresAt.UTC().Format(time.RFC3339Nano)
		}
		accounts = append(accounts, eventbus.AuthAccount{
			Account:   s.Account,
			LoginAs:   s.LoginAs,
			ExpiresAt: expiresAt,
			Reason:    s.Reason,
		})
	}
	return accounts
}

// startStreamWatchdog launches the goroutine that detects the silent
// disconnect — OBS reporting outputActive=true while the platform reports the
// channel offline — and forces recovery after several consecutive
// minute-spaced misalignments. First seen in prod on Twitch 2026-05-27, ~30h
// into an OBS session.
//
// Both live-checks route through the platform-gateway. That wiring lives here
// in cmd rather than in pkg/obs/watchdog, so the shared package takes no
// binary-specific dependency.
//
// Each platform diverges its own way — Twitch's ingest half-closes, TikTok's
// room is reaped, YouTube's broadcast never leaves pending — so the live-check
// and the recovery are per-leg even though the loop is shared. Platforms whose
// broadcast is a set-and-forget ingest key have nothing to recover from outside
// OBS and get no watchdog.
func (t *Tripbot) startStreamWatchdog(ctx context.Context) {
	switch {
	case t.platformIsTwitch():
		t.startTwitchWatchdog(ctx)
	case t.cfg.Platform == "tiktok":
		t.startTikTokWatchdog(ctx)
	case t.cfg.Platform == "youtube":
		t.startYouTubeWatchdog(ctx)
	}
}

// startTwitchWatchdog recovers the half-open RTMP socket: Twitch's ingest
// closed the session without the FIN/RST reaching OBS, so a StopStream +
// StartStream opens a fresh connection.
func (t *Tripbot) startTwitchWatchdog(ctx context.Context) {
	deps := watchdog.DefaultWatchdogDeps()
	deps.Platform = "twitch"
	// A nil gateway is a misconfigured Twitch instance (TWITCH_API_URL unset) —
	// report the check as errored rather than force-restarting on a false
	// negative. Polled: the Twitch gateway manages no broadcast, so it publishes
	// no egress snapshot to read instead.
	deps.ChannelLive = func(ctx context.Context) (bool, error) {
		if t.gateway == nil {
			return false, errors.New("watchdog live-check: no gateway configured")
		}
		live, err := t.gateway.IsLive(ctx, t.cfg.ChannelName)
		if err == nil {
			instrumentation.ChannelLive.Set(live, t.cfg.Platform)
		}
		return live, err
	}
	deps.OnRestart = t.watchdogRestartHook("twitch")
	deps.OnRecovered = t.watchdogRecoveredHook("twitch")
	go watchdog.WatchSilentDisconnect(ctx, deps, 60*time.Second, 3, 10*time.Minute)

	// Twitch ends a broadcast at 48 hours. Restarting an hour early trades
	// Twitch's abrupt cut for a gap of a few minutes at a time of our choosing.
	// The start time is Twitch's own, read off the viewers payload; a gateway
	// that doesn't send it answers zero, and the loop leaves a zero alone.
	go watchdog.WatchBroadcastCap(ctx, watchdog.BroadcastCapDeps{
		Platform: "twitch",
		OBSState: obs.LastStreamState,
		StartedAt: func(ctx context.Context) (time.Time, error) {
			if t.gateway == nil {
				return time.Time{}, errors.New("broadcast-cap watchdog: no gateway configured")
			}
			a, err := t.gateway.Viewers(ctx)
			return a.StartedAt, err
		},
		Restart: func(ctx context.Context) error {
			return watchdog.RestartBroadcast(ctx, deps.ChannelLive)
		},
		OnRestart: t.watchdogRestartHook("twitch_cap"),
	}, time.Minute, twitchBroadcastCap)
}

// twitchBroadcastCap is how old a Twitch broadcast gets before the watchdog
// restarts it: an hour inside Twitch's 48-hour limit.
const twitchBroadcastCap = 47 * time.Hour

// startTikTokWatchdog recovers a reaped LIVE room. TikTok's failure is one
// layer above Twitch's: the Streamlabs-minted room is gone once a push gap
// outlives the relay target's idleTimeout, and reconnecting OBS's push into a
// dead room changes nothing — the room has to be re-minted through the gateway,
// which binds a fresh portrait relay target, and the push re-opened onto it.
//
// Slower to fire and slower to repeat than the Twitch watchdog: a re-mint
// costs a brand-new LIVE (viewers have to rejoin), so it waits out five
// consecutive misses rather than three, and holds a 30m cooldown — which the
// watchdog retires once a re-mint has held for five ticks, so the long timer
// only ever suppresses re-mints that aren't taking.
func (t *Tripbot) startTikTokWatchdog(ctx context.Context) {
	if t.cfg.TikTokAPIURL == "" {
		slog.WarnContext(ctx, "no TIKTOK_API_URL: silent-disconnect watchdog disabled (gateway not wired)")
		return
	}
	gw := gateway.New(t.cfg.TikTokAPIURL)
	deps := watchdog.DefaultWatchdogDeps()
	deps.Platform = "tiktok"
	// No gauge write here: the inbound chat poll already owns
	// tripbot_channel_live for TikTok (gatewayPlatform.reportsLiveness), and two
	// writers on one gauge would fight.
	//
	// The live-check reads the gateway's pushed egress snapshot first and only
	// asks IsLive when no fresh one is retained. The snapshot's live is the same
	// room lookup IsLive makes, so a reaped room reads not-live from either.
	readEgress := t.egressSnapshotReader("tiktok")
	deps.ChannelLive = snapshotThenPoll(readEgress, func(ctx context.Context) (bool, error) {
		return gw.IsLive(ctx, t.cfg.ChannelName)
	})
	deps.Restart = func(ctx context.Context) error {
		// The gateway's relay-binding detail is the one clue to why the room was
		// reaped, and the re-mint is about to replace it.
		if s, err := readEgress(ctx); err == nil {
			slog.InfoContext(ctx, "tiktok watchdog: re-minting egress",
				"egress_detail", s.Detail, "egress_live", s.Live, "egress_emitted_at", s.EmittedAt)
		}
		return remintTikTokEgress(ctx, gw, tiktokRemintGap, watchdog.RestartOBSOutput)
	}
	deps.OnRestart = t.watchdogRestartHook("tiktok")
	deps.OnRecovered = t.watchdogRecoveredHook("tiktok")
	go watchdog.WatchSilentDisconnect(ctx, deps, 60*time.Second, 5, 30*time.Minute)
}

// startYouTubeWatchdog recovers a broadcast YouTube isn't serving. The failure
// presents from the other side to Twitch's: the RTMP push is healthy and it is
// YouTube that hasn't moved, so liveBroadcasts reports nothing active while OBS
// reports outputActive.
//
// Two distinct faults land here — the broadcast sits waiting on an encoder it
// didn't recognize, or no broadcast exists at all — and recoverYouTubeEgress
// covers both without having to tell them apart.
//
// Ticks at BroadcastDiscovery's 2m cadence rather than the Twitch leg's 60s.
// Both ask the gateway the same question, and each answer spends a YouTube
// Data API quota unit — the same budget that already keeps this platform's chat
// bot-less — so the tick trades detection latency for quota deliberately. Three
// misses is six minutes, against an outage this exists to stop measuring in
// hours.
//
// The live-check reads the gateway's pushed egress snapshot first and only asks
// ActiveBroadcast when no fresh one is retained, so in steady state the
// watchdog spends no quota of its own. The snapshot's live is the managed
// broadcast's lifecycle reading "live", which answers false for a pending
// broadcast just as ActiveBroadcast does.
func (t *Tripbot) startYouTubeWatchdog(ctx context.Context) {
	if t.cfg.YouTubeAPIURL == "" {
		slog.WarnContext(ctx, "no YOUTUBE_API_URL: silent-disconnect watchdog disabled (gateway not wired)")
		return
	}
	gw := gateway.New(t.cfg.YouTubeAPIURL)
	deps := watchdog.DefaultWatchdogDeps()
	deps.Platform = "youtube"
	// No gauge write here: the BroadcastDiscovery job already owns
	// tripbot_channel_live for YouTube, and two writers on one gauge would fight.
	deps.ChannelLive = snapshotThenPoll(t.egressSnapshotReader("youtube"), youtubeChannelLive(gw))
	deps.Restart = func(ctx context.Context) error {
		return recoverYouTubeEgress(ctx, gw, watchdog.RestartOBSOutput)
	}
	deps.OnRestart = t.watchdogRestartHook("youtube")
	deps.OnRecovered = t.watchdogRecoveredHook("youtube")
	go watchdog.WatchSilentDisconnect(ctx, deps, youtubeWatchdogInterval, 3, 10*time.Minute)
}

// youtubeWatchdogInterval matches the BroadcastDiscovery job's ticker so the
// watchdog costs the same quota per hour as the liveness source it shares.
const youtubeWatchdogInterval = 2 * time.Minute

// youtubeChannelLive reads liveness off the active-broadcast lookup, the source
// BroadcastDiscovery reports the gauge from. A broadcast that exists but is
// still pending answers false — which is the point, since that pending state is
// precisely the one an output restart clears.
func youtubeChannelLive(gw *gateway.Client) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		b, err := gw.ActiveBroadcast(ctx)
		if err != nil {
			return false, err
		}
		return b.Live, nil
	}
}

// recoverYouTubeEgress mints a broadcast if the channel has none, then restarts
// the OBS output so YouTube sees the encoder.
//
// The two faults this leg meets want opposite fixes — a broadcast waiting on an
// unrecognised encoder needs the push re-opened, and a channel with no broadcast
// needs one created and bound — and telling them apart from outside would mean
// reading a lifecycle the gateway reports only as a human status line. It does
// not need telling apart: the gateway's egress start is idempotent, returning
// the existing broadcast untouched rather than minting a second one that would
// take the channel's /live redirect away from the encoder still feeding the
// first. So one sequence serves both, and the step that isn't needed is a no-op.
//
// Order matters the same way TikTok's does: the broadcast has to exist and be
// bound before a fresh RTMP session arrives, or the push has nothing listening.
// A mint leans on enableAutoStart rather than a transition, so an encoder
// already pushing is picked up with nothing to race against — the bounce is
// what covers the case where it isn't.
//
// Costs 2 quota units per attempt on the no-op path (the broadcast lookup) and
// ~150 when it actually mints, against the 10k/day this platform's cadence is
// budgeted around. Recovery fires after three misses at youtubeWatchdogInterval,
// so the floor is six minutes between attempts.
func recoverYouTubeEgress(ctx context.Context, gw *gateway.Client, restartOBS func(context.Context) error) error {
	// A failed mint doesn't skip the bounce, unlike TikTok's re-mint: there is no
	// half-torn-down state to make worse, and the bounce alone is the recovery
	// that worked by hand for the fault seen twice in prod. Both errors are
	// reported so a permanently broken egress path stays visible in
	// tripbot_obs_silent_disconnect_restarts' result attribute.
	startErr := gw.StartEgress(ctx)
	if startErr != nil {
		slog.ErrorContext(ctx, "watchdog: youtube egress start failed, restarting the output anyway",
			"err", startErr)
	}
	return errors.Join(startErr, restartOBS(ctx))
}

// tiktokRemintGap lets the old relay target unbind before the new room binds
// its replacement. Mirrors the settle pause in the OBS restart next door.
const tiktokRemintGap = 5 * time.Second

// remintTikTokEgress stops the gateway's egress, starts a fresh one after gap,
// then restarts the OBS output so the push lands on the target the new room
// bound.
//
// The bounce is the load-bearing step. A push already in flight is not moved
// onto a target that binds under it: the relay keeps accepting frames and
// forwards them at the target that was unbound, so the fresh room sits at
// "LIVE will begin shortly" with no source while the gateway reports it live —
// a state nothing else detects (2026-07-29). Only an RTMP session opened after
// the bind reaches the new room.
func remintTikTokEgress(ctx context.Context, gw *gateway.Client, gap time.Duration, restartOBS func(context.Context) error) error {
	if err := gw.StopEgress(ctx); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(gap):
	}
	if err := gw.StartEgress(ctx); err != nil {
		return err
	}
	return restartOBS(ctx)
}

// startBackgroundAudio constructs this instance's bed store and hands it to the
// console API. The radio is every platform's default bed and the seed that
// stands in until the audio watchdog reads the real bed off OBS — on its first
// tick, and again after every OBS restart.
func (t *Tripbot) startBackgroundAudio(ctx context.Context) {
	// The fallback album library is read from the mounted index rather than the
	// share, so the bot lists the music without the music PVC being a scheduling
	// dependency of it. OBS holds that claim and plays the paths.
	// The station list is mounted from SSM; the store's default station is its
	// first selectable entry, so it loads before the store is built.
	beds.LoadStations(beds.RadioStationsFile)
	prefs := bedprefs.New(database.GormDB())
	saved, err := prefs.Station(ctx, t.cfg.Platform)
	if err != nil {
		slog.WarnContext(ctx, "background audio: could not load the saved station", "err", err)
	}
	t.beds = beds.NewStore(beds.RealOBS{}, beds.Radio, "", t.cfg.Platform).
		WithIndex(beds.MusicIndexFile).
		WithStation(saved, func(ctx context.Context, station string) error {
			return prefs.SaveStation(ctx, t.cfg.Platform, station)
		})
	t.srv.SetBeds(t.beds) // the console's /api/audio reads + switches through it
	t.app.Beds = t.beds   // and !audio, so chat and console report the same bed
}

// startBackgroundAudioWatchdog launches the volume-meter connection + the
// background-audio watchdog. It does two jobs, both tied to the single
// "Background Audio" source: it keeps audible music on the stream when the radio
// drops (swapping onto the album fallback, or the car hum without one, and back
// once the radio answers — which is also how a freshly booted OBS, which starts
// on the album, reaches the radio), and it advances the fallback album to its
// next track when OBS reports the current one ended. The meter's subscription carries that
// report, so a track boundary is a WebSocket event rather than the watchdog's
// next tick — the difference between a hard cut and seconds of dead air. The
// tick still advances as a backstop for an ending missed while the subscription
// was reconnecting.
//
// Runs on every platform: every platform boots on the fallback and selects the
// radio, so neither job is Twitch-specific. On the car-hum bed it only records
// the audio gauges.
func (t *Tripbot) startBackgroundAudioWatchdog(ctx context.Context) {
	meter := audiowatchdog.NewVolumeMeter(
		audiowatchdog.BackgroundAudioInputName, 30*time.Second, t.beds.Advance)
	go meter.Run(ctx)
	go audiowatchdog.Watch(ctx, t.cfg.Platform, audiowatchdog.DefaultDeps(meter, t.beds), audiowatchdog.DefaultConfig())
}

// startDiscord brings up the bot's Discord slash-command session when
// the env supplies the required config and the discord.bot_enabled feature
// flag is on. Every failure path here logs and returns so it can't block
// (or crash) tripbot startup — Discord is additive to the core chat /
// EventSub paths.
func (t *Tripbot) startDiscord(ctx context.Context) {
	if ok, reason := discord.ShouldStart(t.cfg); !ok {
		slog.InfoContext(ctx, "discord disabled", "reason", reason)
		return
	}
	if !t.flagClient.Bool(ctx, discord.FlagKey, feature.EvalContext{Env: t.cfg.Environment}) {
		slog.InfoContext(ctx, "discord disabled by feature flag", "flag", discord.FlagKey)
		return
	}
	session, err := discord.New(t.cfg, t.sessions)
	if err != nil {
		slog.ErrorContext(ctx, "discord init failed", "err", err)
		return
	}
	if err := session.Start(ctx); err != nil {
		slog.ErrorContext(ctx, "discord start failed", "err", err)
		return
	}
	t.discordSession = session
}

// eventsubRedialDelay paces redials after Twitch closes the EventSub socket for
// any reason other than a wholly rejected token.
const eventsubRedialDelay = 10 * time.Second

// tokenReloadInterval is how often the in-memory oauth_tokens copies are
// re-read from the rows the platform-gateway keeps fresh. It doubles as the
// EventSub redial delay after a token rejection: retrying sooner than one
// reload cannot pick up a different credential than the one just refused.
const tokenReloadInterval = 5 * time.Minute

// errBroadcasterTokenUnloaded means there is no broadcaster row in memory to
// present. loadTwitchToken runs to completion before EventSub starts, so this is
// an unseeded or unconsented install rather than a startup race, and only the
// twitch.ReloadTokens job can change it — which is why the redial loop paces it
// with a token reload instead of the much shorter socket-redial delay.
var errBroadcasterTokenUnloaded = errors.New("eventsub: no broadcaster token loaded")

// startEventSub kicks off the EventSub WebSocket listener in a goroutine so
// real-time follow/subscribe events fire chat shouts without a 5min polling
// delay.
//
// Every precondition lives inside the dialed function rather than in front of
// it, so an unmet one costs a redial instead of the pod's whole run. The
// channel ID is the one that bites: it is resolved through the gateway, and a
// tripbot that wins the race against the gateway's readiness gate — which a
// simultaneous restart of both makes likely — would otherwise skip EventSub
// until someone restarted it by hand.
func (t *Tripbot) startEventSub(ctx context.Context) {
	// Publish the gauge before anything can return, so the series exists from
	// boot on the one instance that owns it. An alert on a metric that is merely
	// absent doesn't fire, which would let the failure paths below — no
	// broadcaster row, unresolved channel ID — stay as quiet as the outage this
	// measures.
	instrumentation.EventSubSubscriptions.Set(0, 0)

	go runEventSubLoop(ctx, mytwitch.BroadcasterUserAccessToken, t.eventSubAttempt, eventsubRedialDelay, tokenReloadInterval)
}

// eventSubAttempt runs one dial: it re-checks the preconditions and, when they
// hold, keeps the session open until it ends. Everything it needs is resolved
// here rather than by the caller, so runEventSubLoop's backoff covers a
// precondition that is merely late as readily as a socket that dropped.
func (t *Tripbot) eventSubAttempt(ctx context.Context, token string) error {
	if err := t.eventSubPreflight(ctx, token); err != nil {
		return err
	}
	return eventsub.Run(ctx, eventsub.Config{
		ClientID:          t.cfg.TwitchClientID,
		BroadcasterToken:  token,
		BroadcasterUserID: mytwitch.ChannelID(),
	}, eventsub.Handlers{
		OnFollow:      t.app.AnnounceNewFollower,
		OnSubscribe:   t.app.AnnounceSubscriber,
		OnUnsubscribe: t.app.RecordUnsubscribe,
		OnGift:        t.app.AnnounceGiftSub,
		OnResub:       t.app.AnnounceResub,
		OnRaid:        t.app.RecordRaid,
		OnCheer:       t.app.AnnounceCheer,
		OnWatchStreak: t.app.AnnounceWatchStreak,
		// The console's auth card reads this through the auth status
		// snapshot, so a short grant shows as needing a re-consent.
		OnMissingScopes: mytwitch.SetBroadcasterMissingScopes,
	})
}

// eventSubPreflight reports whether a dial can be attempted, resolving the
// channel ID through the gateway the first time it is needed.
//
// It returns an error rather than reporting "skip" so that no failure here is
// terminal: each one is a condition that clears on its own — the gateway
// finishing its readiness gate, the token-reload job writing a row — and the
// caller's loop is what waits for it.
func (t *Tripbot) eventSubPreflight(ctx context.Context, token string) error {
	if token == "" {
		return errBroadcasterTokenUnloaded
	}
	if mytwitch.ChannelID() == "" {
		// The gateway owns Helix, so nothing populates channelID in-process.
		// Resolve it via the gateway's /v1/users/{login} so EventSub gets a
		// BroadcasterUserID.
		if t.gateway == nil {
			return errors.New("eventsub: no gateway wired to resolve the channel id")
		}
		id, err := t.gateway.UserID(ctx, t.cfg.ChannelName)
		if err != nil {
			return fmt.Errorf("eventsub: resolving channel id via gateway: %w", err)
		}
		mytwitch.SetChannelID(id)
	}
	return nil
}

// runEventSubLoop redials run until ctx ends or it returns cleanly, reading a
// broadcaster token from token for every attempt and waiting redialDelay between
// them — rejectedDelay instead when the attempt failed on the credential itself,
// which no redial can outpace and only a token reload can clear.
//
// The per-attempt read is the point: the platform-gateway rotates the
// broadcaster grant every few hours and twitch.ReloadTokens pulls the new value
// into memory, so a loop that captured one string would keep presenting a
// credential Twitch has already retired, and every resubscribe after the first
// rotation would be refused.
func runEventSubLoop(ctx context.Context, token func() string, run func(context.Context, string) error, redialDelay, rejectedDelay time.Duration) {
	for {
		if ctx.Err() != nil {
			return
		}
		err := run(ctx, token())
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		delay := redialDelay
		switch {
		case errors.Is(err, errBroadcasterTokenUnloaded):
			// Nothing here can present a token the reload job hasn't written
			// yet, so pace with that job rather than the redial delay — an
			// unseeded install would otherwise log this 8640 times a day.
			slog.ErrorContext(ctx, "eventsub: no broadcaster oauth_tokens row; waiting for a token reload before redialing — if this repeats, re-auth via the platform-gateway consent flow (surfaced in tripbot-console)", "retry_in", rejectedDelay)
			delay = rejectedDelay
		case errors.Is(err, eventsub.ErrUnauthorized):
			// Every subscription was refused, which a rotation produces as
			// readily as a revocation — and the two are indistinguishable from
			// here. So keep redialing rather than shutting EventSub down for the
			// life of the pod, but wait out a token-reload interval first:
			// without a fresh row to read, an immediate retry just repeats the
			// rejection at the ~10s period Twitch drops a subscription-less
			// session on.
			slog.ErrorContext(ctx, "eventsub: broadcaster token rejected; waiting for a token reload before redialing — if this repeats, re-consent via the platform-gateway flow (surfaced in tripbot-console)", "err", err, "retry_in", rejectedDelay)
			delay = rejectedDelay
		default:
			// Either a precondition the attempt re-checks was not ready (the
			// gateway that resolves the channel ID is the usual one, and clears
			// within seconds of a co-restart) or Twitch closed the socket
			// outright — the latter surfaces here instead of as a
			// session_reconnect frame the library handles itself. Both have to
			// be redialed or follower/sub announcements stay dead until the pod
			// restarts. A dial resubscribes on the new session's welcome.
			slog.WarnContext(ctx, "eventsub attempt failed; retrying", "err", err, "retry_in", delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// startHttpServer starts a webserver, which is used for admin tools and
// receiving webhooks, in a goroutine. The passed context is honored by the
// server for graceful shutdown — when it's canceled, the server stops
// accepting new connections and drains in-flight requests up to its
// shutdown timeout. The returned channel closes once that drain completes;
// t.shutdown waits on it so the process doesn't exit mid-drain.
func (t *Tripbot) startHttpServer(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A listener that never comes up leaves the bot without its auth
		// pages, console API, and /metrics — nothing downstream can recover
		// from that, so the binary exits rather than running degraded.
		if err := t.srv.Start(ctx); err != nil {
			terrors.FatalContext(ctx, err, "couldn't start server")
		}
	}()
	return done
}

// findInitialVideo determines the video that is currently playing. Run it
// early, otherwise it stays unset until the first cron job runs.
func (t *Tripbot) findInitialVideo() {
	t.player.GetCurrentlyPlaying(context.Background())
	v := t.player.Current()
	_, err := video.LoadOrCreate(context.Background(), v.String())
	if err != nil {
		// Warn rather than error: playout having nothing to report is an
		// ordinary state at boot, and the video is filled in by the first cron
		// run regardless.
		slog.Warn("no initial video, is there a video playing?", "err", err)
	}
}

// startCron starts the background workers
func (t *Tripbot) startCron() {
	s, err := gocron.NewScheduler()
	if err != nil {
		slog.Error("error creating background scheduler", "err", err)
		os.Exit(1)
	}
	t.scheduler = s
	slog.Info("starting cron")
	t.scheduler.Start()
	// let !shutdown stop the same scheduler instance (gocron.Scheduler
	// satisfies chatbot.Cron directly)
	t.app.Cron = t.scheduler
	t.scheduleBackgroundJobs()
}

// loadTwitchToken pulls the bot's OAuth row from the oauth_tokens table.
// Non-fatal: when the row is missing (nobody has completed the gateway's
// consent flow yet, or the DB was freshly restored) or the DB is briefly
// unreachable, the bot comes up with limited functionality and polls in the
// background until the token lands — rather than crashlooping (a crashlooping
// pod can also race a concurrent DB restore's migrate init). The pod stays
// Ready throughout (readiness doesn't gate on Twitch), so the console can still
// reach this instance to show what's wrong; "not in chat" is surfaced via the
// tripbot_twitch_connected gauge.
func (t *Tripbot) loadTwitchToken(ctx context.Context) {
	if err := mytwitch.LoadFromDB(ctx, t.cfg.BotUsername, t.cfg.ChannelName); err != nil {
		slog.WarnContext(ctx, "no usable Twitch token at boot; starting without a chat connection and polling",
			"login_as", t.cfg.BotUsername,
			"fix", "re-auth via the platform-gateway consent flow (surfaced in tripbot-console)",
			"err", err)
		go t.pollForTwitchToken(ctx)
	}
}

// pollForTwitchToken retries LoadFromDB until the bot's oauth_tokens row is
// available, so the token-dependent features (EventSub, the token-expiry gauge)
// pick it up without a restart. Started only when the token was missing at
// boot; stops on shutdown.
func (t *Tripbot) pollForTwitchToken(ctx context.Context) {
	// Check often so the token is picked up promptly once it lands, but log
	// the "still waiting" warning at a much slower cadence — boot already
	// logged the reauth link once, so re-surfacing it every 15s is just noise.
	const (
		interval = 15 * time.Second
		logEvery = 15 * time.Minute
	)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// Suppress the first poll-failure log: loadTwitchToken just logged the
	// same warning at boot. The next one waits a full logEvery.
	lastLogged := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := mytwitch.LoadFromDB(ctx, t.cfg.BotUsername, t.cfg.ChannelName); err != nil {
				if time.Since(lastLogged) >= logEvery {
					slog.WarnContext(ctx, "still waiting for Twitch token (re-auth via the platform-gateway consent flow, surfaced in tripbot-console)",
						"login_as", t.cfg.BotUsername, "err", err)
					lastLogged = time.Now()
				}
				continue
			}
			slog.InfoContext(ctx, "Twitch token loaded")
			return
		}
	}
}

// setUpTwitchCredentials checks that TWITCH_CLIENT_ID is set — the EventSub
// websocket handshake sends it, so a twitch instance without it announces no
// follows or subs.
//
// Fatal when absent: unlike a missing gateway URL — where the instance stays up
// serving everything but that platform's chat — there is no useful Twitch
// instance without it. Nothing outside this twitch-only path needs it, which is
// why the check lives here rather than in config.Load or a package init.
func (t *Tripbot) setUpTwitchCredentials() {
	if t.cfg.TwitchClientID == "" {
		log.Fatal("You must set TWITCH_CLIENT_ID")
	}
}

// updateSubscribers gets the list of current subscribers from the gateway —
// see refreshSubscribers.
func (t *Tripbot) updateSubscribers() {
	t.refreshSubscribers(context.Background())
}

// getCurrentUsers gets the users watching the stream
func (t *Tripbot) getCurrentUsers() {
	// fetch initial session
	t.sessions.UpdateSession(context.Background())
	t.sessions.PrintCurrentSession(context.Background())
}

// logLastPlayed records the clip that was on screen when the bot stopped. An
// empty Slug means the player never resolved a clip, so there is no filename
// to report — a run that died during boot says so rather than naming a file.
func logLastPlayed(cur video.Video) {
	if cur.Slug == "" {
		slog.Info("no video played this run")
		return
	}
	slog.Info("last played video", "file", cur.File())
}

// shutdown runs the cleanup sequence once the blocking chat loop returns:
// stop the cron scheduler (no new ticks), stop Discord, flush session
// state to the still-open DB, wait for the HTTP drain, then close the DB.
// Sentry and telemetry flush afterwards, in bootstrap's deferred flush.
func (t *Tripbot) shutdown(httpDone <-chan struct{}) {
	slog.Warn("shutting down")
	logLastPlayed(t.player.Current())
	// Shutdown cancels in-flight job contexts, so any ctx-aware work in those
	// jobs unwinds rather than running to completion. Cron jobs here are short
	// idempotent ticks that retry on the next interval, so losing an in-flight
	// execution is fine. Nil until startCron runs, so a signal arriving during
	// boot doesn't panic the cleanup path.
	if t.scheduler != nil {
		slog.Info("stopping cron")
		if err := t.scheduler.Shutdown(); err != nil {
			slog.Error("error shutting down gocron scheduler", "err", err)
		}
	}
	if t.discordSession != nil {
		if err := t.discordSession.Stop(); err != nil {
			slog.Error("discord stop failed", "err", err)
		}
	}
	t.sessions.Shutdown(context.Background())
	<-httpDone
	if err := database.Close(); err != nil {
		slog.Error("error closing DB connection", "err", err)
	}
}

// scheduleBackgroundJobs schedules the various background jobs.
// Lives in this package (not pkg/background) to avoid circular deps with
// the job-target packages.
func (t *Tripbot) scheduleBackgroundJobs() {
	// platform-neutral jobs: every instance plays video and posts the periodic
	// help message, YouTube only once a day.
	// A chat command reads the clip itself right after it jumps, so this tick is
	// how late a jump from the console, or a natural advance, reaches the overlays.
	t.addJob(10*time.Second, "video.GetCurrentlyPlaying", t.player.GetCurrentlyPlaying)
	// The tick is the precision a mid-clip state crossing is recorded to.
	t.addJob(10*time.Second, "video.TrackState", t.player.TrackState)
	chatterEvery := 2*time.Hour + 57*time.Minute + 30*time.Second
	if t.cfg.Platform == "youtube" {
		chatterEvery = 24 * time.Hour
	}
	t.addJob(chatterEvery, "chatbot.Chatter", t.app.Chatter)
	// Refresh the rotators' clip-data feed every minute. Re-publishing (OnChange
	// covers the clip changing) recovers a restarted onscreens-server within a tick;
	// the geocode and weather lookups are throttled inside Emit.
	t.addJob(60*time.Second, "video.LocationFeed", func(ctx context.Context) {
		t.locationFeed.Emit(ctx, t.player.Current())
	})
	// Every instance has its own onscreens-server, which can't record its own
	// deploys (no database). Start immediately so a rollout of both lands the
	// onscreens row beside tripbot's own.
	t.addJob(onscreensDeployInterval, "events.OnscreensDeploy", t.recordOnscreensDeploy, gocron.WithStartAt(gocron.WithStartImmediately()))

	// YouTube instances (bot-less or full): discover the current broadcast's
	// videoId on a slow ticker and publish it for the console, which links to and
	// embeds the broadcast directly. Needed because an unlisted broadcast's
	// channel/handle "/live" redirect only resolves a public stream. One quota
	// unit per poll — negligible even against prod's constrained quota — and it
	// runs regardless of YOUTUBE_INBOUND_ENABLED (discovery is not the chat read).
	// WithStartImmediately so a fresh console sees the link without a full
	// interval's wait; the last-value cache then retains it.
	if !t.platformIsTwitch() && t.cfg.YouTubeAPIURL != "" {
		ytGateway := gateway.New(t.cfg.YouTubeAPIURL)
		t.addJob(2*time.Minute, "youtube.BroadcastDiscovery", func(ctx context.Context) {
			b, err := ytGateway.ActiveBroadcast(ctx)
			if errors.Is(err, gateway.ErrUpstreamUnavailable) {
				slog.WarnContext(ctx, "youtube broadcast discovery unavailable", "err", err)
				return
			}
			if err != nil {
				slog.ErrorContext(ctx, "youtube broadcast discovery failed", "err", err)
				return
			}
			eventbus.EmitYoutubeBroadcast(ctx, t.cfg.Environment, b.VideoID, b.Privacy, b.Live)
			// This tick is YouTube's liveness source rather than the inbound chat
			// poll: it runs whether or not chat is enabled, and it reports an
			// active broadcast as live even when that broadcast has no live chat.
			instrumentation.ChannelLive.Set(b.Live, t.cfg.Platform)
		}, gocron.WithStartAt(gocron.WithStartImmediately()))
	}

	// YouTube's half of the follower diff, against its own gateway: the
	// unfollow rows are stamped with this instance's platform.
	if !t.platformIsTwitch() && t.cfg.YouTubeAPIURL != "" {
		ytGateway := gateway.New(t.cfg.YouTubeAPIURL)
		t.addJob(followerDiffInterval, "youtube.FollowerDiff", func(ctx context.Context) {
			t.diffFollowers(ctx, ytGateway)
		}, gocron.WithStartAt(gocron.WithStartImmediately()), gocron.WithSingletonMode(gocron.LimitModeReschedule))
	}

	// The facebook analog of the youtube ticker above: snapshot the Page's
	// current broadcast (video id + public/unpublished privacy) so the
	// console can badge and link an unpublished rehearsal, which the Page
	// timeline never shows.
	if !t.platformIsTwitch() && t.cfg.FacebookAPIURL != "" {
		fbGateway := gateway.New(t.cfg.FacebookAPIURL)
		t.addJob(2*time.Minute, "facebook.BroadcastDiscovery", func(ctx context.Context) {
			b, err := fbGateway.ActiveBroadcast(ctx)
			if errors.Is(err, gateway.ErrUpstreamUnavailable) {
				slog.WarnContext(ctx, "facebook broadcast discovery unavailable", "err", err)
				return
			}
			if err != nil {
				slog.ErrorContext(ctx, "facebook broadcast discovery failed", "err", err)
				return
			}
			eventbus.EmitFacebookBroadcast(ctx, t.cfg.Environment, b.VideoID, b.BroadcastID, b.PermalinkURL, b.Privacy, b.Live)
			instrumentation.ChannelLive.Set(b.Live, t.cfg.Platform)
		}, gocron.WithStartAt(gocron.WithStartImmediately()))
	}

	if !t.platformIsTwitch() {
		// Twitch-sourced jobs stay off non-Twitch instances: session/presence
		// tracking reads Twitch chatters (YouTube presence is not tracked),
		// the leaderboards back excluded commands, the subscriber /
		// follower polls hit Helix, and the token reload reads Twitch
		// oauth_tokens rows this instance never holds.
		return
	}
	// A failed refresh keeps the last list, and until the first one lands new
	// accounts are created as people.
	t.addJob(6*time.Hour, "knownbots.Refresh", func(ctx context.Context) {
		if err := t.knownBots.Refresh(ctx); err != nil {
			slog.WarnContext(ctx, "known-bots refresh failed", "err", err, "kept", t.knownBots.Len())
			return
		}
		slog.InfoContext(ctx, "known-bots list refreshed", "bots", t.knownBots.Len())
	}, gocron.WithStartAt(gocron.WithStartImmediately()))
	// A tick that outlasts its interval is skipped, not run beside the next:
	// two reconciles at once both see the same arrivals as logged out and log
	// each one in twice.
	t.addJob(61*time.Second, "users.UpdateSession", t.sessions.UpdateSession,
		gocron.WithSingletonMode(gocron.LimitModeReschedule))
	// Session miles are otherwise only written at logout, so anything that
	// kills the process mid-session loses them all. Banking on a timer bounds
	// that loss to one interval.
	t.addJob(5*time.Minute, "users.CheckpointMiles", t.sessions.CheckpointMiles)
	t.addJob(62*time.Second, "users.UpdateLeaderboard", t.sessions.UpdateLeaderboard)
	// Derived-state reconciler over the events table (all platforms' events,
	// but only one instance should run it — the twitch gate above covers that).
	// Singleton mode + the reconciler's own row lock make overlap harmless.
	// The tick that freezes a finished month announces its final boards.
	t.addJob(5*time.Minute, "rollups.Reconcile", func(ctx context.Context) {
		if rollups.Reconcile(ctx, t.cfg) {
			t.app.AnnounceLastMonth(ctx)
		}
	}, gocron.WithSingletonMode(gocron.LimitModeReschedule))
	t.addJob(5*time.Minute, "chatbot.ShowRotatingLeaderboard", t.app.ShowRotatingLeaderboard)
	// Start immediately so a restart has $miles_leader back before the first tick.
	t.addJob(5*time.Minute, "chatbot.PublishMilesLeader", t.app.PublishMilesLeader, gocron.WithStartAt(gocron.WithStartImmediately()))
	t.addJob(5*time.Minute, "users.PrintCurrentSession", t.sessions.PrintCurrentSession)
	t.addJob(5*time.Minute, "twitch.GetSubscribers", t.refreshSubscribers)
	t.addJob(5*time.Minute, "twitch.GetFollowerCount", t.refreshFollowerCount)
	t.addJob(followerDiffInterval, "twitch.FollowerDiff", func(ctx context.Context) {
		if t.gateway != nil {
			t.diffFollowers(ctx, t.gateway)
		}
	}, gocron.WithStartAt(gocron.WithStartImmediately()), gocron.WithSingletonMode(gocron.LimitModeReschedule))
	// Run publishes the first snapshot once NATS is connected; this keeps it
	// fresh. Registered here rather than as its own goroutine so a panic in the
	// token read is recovered and each publish gets a span and duration metric.
	t.addJob(authStatusInterval, "twitch.EmitAuthStatus", t.emitAuthStatus)
	// The platform-gateway owns token refresh now; tripbot only reads the rows
	// it keeps fresh. Re-read on a timer so the in-memory tokens track the
	// gateway's rotations — EventSub's redial token and the token-expiry gauge
	// (both fed by LoadFromDB) — without tripbot ever refreshing itself.
	t.addJob(tokenReloadInterval, "twitch.ReloadTokens", func(ctx context.Context) {
		if err := mytwitch.LoadFromDB(ctx, t.cfg.BotUsername, t.cfg.ChannelName); err != nil {
			slog.WarnContext(ctx, "periodic oauth_tokens reload failed", "err", err)
		}
	})
}

// addJob registers a gocron job at the given interval, wrapping fn with
// tracedJob so each tick opens a span and centralising the error logging.
// Extra gocron.JobOptions (e.g. WithStartAt for an immediate first run) are
// appended verbatim; existing callers pass none.
//
// name reaches gocron itself via WithName, not just the span and the error log,
// so the scheduler can be asked what it holds — which is how the platform gates
// in scheduleBackgroundJobs are tested without running a single tick.
func (t *Tripbot) addJob(interval time.Duration, name string, fn func(context.Context), opts ...gocron.JobOption) {
	_, err := t.scheduler.NewJob(
		gocron.DurationJob(interval),
		gocron.NewTask(tracedJob(name, fn)),
		append([]gocron.JobOption{gocron.WithName(name)}, opts...)...,
	)
	if err != nil {
		slog.Error("error adding background job", "job", name, "err", err)
	}
}
