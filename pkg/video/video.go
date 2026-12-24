package video

import (
	"context"
	c "github.com/adanalife/tripbot/pkg/config/tripbot"
	"log/slog"
	"sync"
	"time"

	"github.com/adanalife/tripbot/pkg/eventbus"
	"github.com/adanalife/tripbot/pkg/events"
	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/adanalife/tripbot/pkg/instrumentation"
	playoutClient "github.com/adanalife/tripbot/pkg/playout-client"
	"github.com/adanalife/tripbot/pkg/viewstats"
)

// onscreens is the subset of the onscreens-client surface the Player drives
// (GPS overlay toggles on flagged-video transitions). Tests inject a
// recording fake; production uses *onscreensClient.Client, which mirrors
// each call to NATS + HTTP.
type onscreens interface {
	ShowGPSImage(ctx context.Context, dur time.Duration) error
	HideGPSImage(ctx context.Context) error
}

// Player owns the state of "what's currently playing" and the clients that
// drive the Playout playback + onscreens overlays. Construct via NewPlayer; the
// single process-wide instance lives on cmd/tripbot's Tripbot struct.
type Player struct {
	// pollMu serializes GetCurrentlyPlaying: the cron and the chat commands
	// that move the playhead both call it, and curVid/preVid are its own.
	pollMu         sync.Mutex
	curVid, preVid string

	// mu guards playing and timeStarted, which the poll writes while the
	// crons and chat commands read them through Current and CurrentProgress.
	mu          sync.RWMutex
	playing     Video
	timeStarted time.Time

	cfg       *c.TripbotConfig
	onscreens onscreens
	playout   *playoutClient.Client
	// OnChange, when set, is called with the new Video after each clip
	// transition (including ones where LoadOrCreate failed — handlers check
	// v.ID). Set once during boot, before the cron starts ticking.
	OnChange func(ctx context.Context, v Video)

	// airing is the US state the footage on screen was last seen in, and the
	// clip it was seen in — what TrackState compares each tick against. Its own
	// lock because TrackState runs on a faster cron than GetCurrentlyPlaying.
	airingMu sync.Mutex
	airing   airing
}

// airing is one observation of where the footage on screen is.
type airing struct {
	state string
	vid   Video
}

// NewPlayer returns a Player with its own Onscreens + Playout clients. cfg
// supplies the env + platform its video.changed events are tagged with and
// the read-only gate its video_plays writes honor.
func NewPlayer(cfg *c.TripbotConfig, onscreens onscreens, playout *playoutClient.Client) *Player {
	return &Player{cfg: cfg, onscreens: onscreens, playout: playout}
}

// GetCurrentlyPlaying asks Playout which dashcam video is on screen and
// advances the Player's state if it changed.
// ctx carries the cron tick's trace span; it isn't propagated into the
// playout-client / onscreens-client HTTP calls (those clients don't take a ctx,
// so the underlying Playout poll and GPS-image toggles don't nest as children).
// TODO: consider making this return a video struct
func (p *Player) GetCurrentlyPlaying(ctx context.Context) {
	p.pollMu.Lock()
	defer p.pollMu.Unlock()

	// figure out what's currently playing; a failed poll keeps the previous
	// video rather than reading as a switch to nothing
	vid, err := p.playout.CurrentlyPlaying(ctx)
	if err != nil {
		return
	}

	// save the video we used last time
	p.preVid = p.curVid
	p.curVid = vid

	// if the currently-playing video has changed
	if p.curVid != p.preVid {
		// share the Video with the system, resetting the stopwatch with it
		cur, err := LoadOrCreate(ctx, p.curVid)
		if err != nil && validate(slug(p.curVid)) == nil {
			// A well-named clip that would not load is the database failing,
			// not a clip with no record. Leave the previous clip in place so
			// the next tick reads this one again, rather than announcing an
			// empty Video for the length of the clip.
			slog.DebugContext(ctx, "unable to load Video, will retry", "err", err, "file", p.curVid)
			p.curVid = p.preVid
			return
		}
		p.mu.Lock()
		prev := p.playing
		p.playing, p.timeStarted = cur, time.Now()
		p.mu.Unlock()
		if err != nil {
			// Downstream of playout.CurrentlyPlaying; the wrapper there already
			// logged the root cause at Error. Debug-level keeps the breadcrumb
			// without double-counting in Sentry.
			slog.DebugContext(ctx, "unable to create Video", "err", err, "file", p.curVid)
		}

		slog.InfoContext(ctx, "now playing",
			"file", cur.File(),
			"state", helpers.StateToStateAbbrev(cur.State),
		)

		// Announce the switch so the admin panel's "now playing" card updates
		// live (no-op when NATS is unconfigured). emitted_at doubles as the
		// clip start time for the panel's elapsed ticker.
		p.emitVideoChanged(ctx, cur, 0)

		// Persist the switch as a video_plays row — the durable half of the
		// emission above (NATS core is fire-and-forget). The first tick after a
		// restart records a fresh play for the clip already on screen, since its
		// true start time wasn't observed.
		viewstats.RecordPlay(ctx, p.cfg, cur.ID, cur.State,
			cur.Flagged, cur.Lat, cur.Lng,
			p.switchCause(prev, cur))

		if p.OnChange != nil {
			p.OnChange(ctx, cur)
		}

		// show the no-GPS image
		if cur.Flagged {
			// the duration is ignored — the server owns the GPS overlay's duration
			p.onscreens.ShowGPSImage(ctx, 60*time.Second)
		} else {
			p.onscreens.HideGPSImage(ctx)
		}
	}
}

// switchCause is the structural reading of why the clip changed, for a
// switch no chatbot command claims: the first observation after boot found
// the clip already up; a clip that follows the previous one in corpus order
// advanced naturally; anything else is a jump this process did not send.
// Unknown ("") when either clip has no DB row to compare.
func (p *Player) switchCause(prev, cur Video) string {
	switch {
	case p.preVid == "":
		return viewstats.CauseResume
	case prev.ID == 0 || cur.ID == 0:
		return ""
	case prev.NextVid.Valid && int(prev.NextVid.Int64) == cur.ID:
		return viewstats.CauseNatural
	default:
		return viewstats.CauseExternal
	}
}

// TrackState records a state_crossing event when the footage on screen has
// entered a new US state, and keeps the current-state gauge on that state.
//
// It reads the playhead rather than the clip: video_coords knows which state
// each moment of a clip is in, so a line crossed mid-clip is recorded at the
// moment it happens — 48 clips in the corpus cross one — instead of at the
// next clip switch. A clip with no track answers with its clip-level state;
// the first observation after boot records nothing, since there is nothing
// to cross from.
//
// sequential says the van drove across the line: either the same clip is still
// on screen, or the new clip follows the previous one in corpus order
// (next_vid). Anything else is a playhead jump landing in another state.
// ponytail: a !seek within one clip also reads as sequential; the seek is a
// few seconds of the same road, so the answer is right often enough.
//
// Best-effort, like the video_plays write: a failed insert logs and drops the
// event rather than disturbing the tick.
func (p *Player) TrackState(ctx context.Context) {
	vid, at := p.Playhead(ctx)
	if vid.Slug == "" {
		return
	}
	state, moment := vid.State, events.Airing{VideoID: vid.ID}
	if m, ok := CoordAt(ctx, vid, at); ok && m.State != "" {
		sec := at.Seconds()
		state, moment.TsSec = m.State, &sec
	}
	if state == "" {
		return
	}

	p.airingMu.Lock()
	prev := p.airing
	p.airing = airing{state: state, vid: vid}
	p.airingMu.Unlock()

	// A blank abbrev (unresolvable state) records as "unknown" so a stuck
	// playhead is alertable.
	instrumentation.CurrentState.Set(helpers.StateToStateAbbrev(state), p.cfg.Platform)

	if prev.state == "" || prev.state == state {
		return
	}
	sequential := prev.vid.ID == vid.ID ||
		(prev.vid.NextVid.Valid && int(prev.vid.NextVid.Int64) == vid.ID)
	if err := events.StateCrossing(ctx, p.cfg, prev.state, state, moment, sequential); err != nil {
		slog.ErrorContext(ctx, "error recording state crossing", "err", err)
	}
}

// CurrentProgress represents how long the video has been playing
// it will be useful eventually for choosing the exact right screenshot
func (p *Player) CurrentProgress() time.Duration {
	_, progress := p.snapshot()
	return progress
}

// snapshot reads the clip on screen and how long it has played in one lock,
// so the pair always describes the same clip.
func (p *Player) snapshot() (Video, time.Duration) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.playing, time.Since(p.timeStarted)
}

// Playhead returns the clip on screen and how far into it the stream is.
//
// The stopwatch behind CurrentProgress starts when the cron *notices* a clip
// change, and it only looks once a minute, so both the clip and the offset can
// be that far behind — a kilometer and a half of driving at highway speed,
// which is more than enough to undo the precision a per-moment coordinate
// buys. playout reports its real file and position every five seconds, so that
// is the answer whenever it's readable; the Player's own state is the fallback
// for when it isn't.
func (p *Player) Playhead(ctx context.Context) (Video, time.Duration) {
	cur, progress := p.snapshot()
	file, pos, ok := p.playout.Playhead(ctx)
	if !ok {
		return cur, progress
	}
	if slug(file) == cur.Slug {
		return cur, pos
	}
	// playout has moved on and the cron hasn't caught up yet. Answer for the
	// clip actually on screen rather than the one that stopped playing.
	vid, err := LoadOrCreate(ctx, file)
	if err != nil {
		slog.DebugContext(ctx, "playhead clip lookup failed", "err", err, "file", file)
		return cur, progress
	}
	return vid, pos
}

// Current returns the currently-playing video.
func (p *Player) Current() Video {
	cur, _ := p.snapshot()
	return cur
}

// EmitCurrentVideo re-publishes the current clip as a video.changed without a
// transition. cmd calls this once right after the live-console hub subscribes
// to NATS, so a freshly-started hub shows "now playing" immediately instead of
// waiting for the next clip change (NATS core has no replay). No-op when
// nothing is playing yet. A periodic re-emit for a separately-started console
// is the tripbot-console split's concern, not this.
func (p *Player) EmitCurrentVideo(ctx context.Context) {
	cur, progress := p.snapshot()
	if cur.Slug == "" {
		return
	}
	p.emitVideoChanged(ctx, cur, progress)
}

// emitVideoChanged publishes cur with the van's velocity `at` into it, so the console can point its marker and glide it between clips.
// A clip with no track publishes without one; a stopped van publishes a
// speed of 0 and no heading.
func (p *Player) emitVideoChanged(ctx context.Context, cur Video, at time.Duration) {
	ev := eventbus.VideoChanged{
		Platform: p.cfg.Platform,
		File:     cur.File(),
		State:    cur.State,
		Flagged:  cur.Flagged,
		Lat:      cur.Lat,
		Lng:      cur.Lng,
	}
	if v, ok := VelocityAt(ctx, cur, at); ok {
		ev.SpeedMPS = &v.SpeedMPS
		if v.Moving {
			ev.Heading = &v.Bearing
		}
	}
	eventbus.EmitVideoChanged(ctx, p.cfg.Environment, ev)
}
