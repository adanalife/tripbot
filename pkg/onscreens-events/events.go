// Package onscreensEvents holds the wire format for the onscreens command
// events published over NATS (subjects of the form
// tripbot.<env>.onscreens.<overlay>.<verb>).
//
// It is imported by both the publisher (cmd/tripbot, via
// pkg/onscreens-client) and the subscriber (cmd/onscreens-server). To stay
// safe as a shared package it is side-effect-free: no init(), no pkg/config
// import, env is always a parameter rather than read from config here. Its
// only non-stdlib import is pkg/rotator, which holds to the same rules.
package onscreensEvents

import (
	"time"

	"github.com/adanalife/tripbot/pkg/rotator"
)

// Envelope is embedded in every onscreens command event. EmittedAt is an
// RFC3339Nano UTC timestamp, useful for latency/debugging. Snake_case JSON
// so a future protobuf schema maps 1-1.
type Envelope struct {
	EmittedAt string `json:"emitted_at"`
}

// NewEnvelope returns an Envelope stamped with the current UTC time.
func NewEnvelope() Envelope {
	return Envelope{EmittedAt: time.Now().UTC().Format(time.RFC3339Nano)}
}

// MiddleShow is the payload for the middle.show subject.
type MiddleShow struct {
	Envelope
	Msg string `json:"msg"`
	// HideAfterSeconds auto-hides the text that many seconds after it lands.
	// Optional on the wire: omitted (or zero) leaves the text up until
	// something hides it.
	HideAfterSeconds int `json:"hide_after_seconds,omitempty"`
}

// MiddleState is the last-value state onscreens-server publishes about the
// middle-text overlay so the text (and its shown/hidden status) survives a
// server restart. Unlike MiddleShow — a *command* from tripbot — this is
// *state* the server emits about itself, read back from the
// MaxMsgsPerSubject=1 stream on startup. Mirrors the playout lastplayed cache.
type MiddleState struct {
	Envelope
	Msg     string `json:"msg"`
	Showing bool   `json:"showing"`
}

// LeaderboardShow is the payload for the leaderboard.show subject. The
// server renders Rows into the on-screen HTML, so the wire carries
// structured data rather than a pre-rendered blob.
type LeaderboardShow struct {
	Envelope
	Title string     `json:"title"`
	Rows  [][]string `json:"rows"`
}

// TimewarpShow is the payload for the timewarp.show subject. Username is the
// chatter who triggered the warp (via !timewarp or a correct !guess); the
// overlay surfaces it as a credit line under the TIMEWARP wordmark. Empty
// when no user is attributable — the overlay then shows no credit. (The
// server still supplies the warp's duration; only the credit travels here.)
type TimewarpShow struct {
	Envelope
	Username string `json:"username"`
	// NoBackground strips the overlay's opaque cover, leaving the wordmark
	// over the live video. Feature-flagged by the caller, and optional on the
	// wire: a publisher that omits it (the console's timewarp button) gets the
	// normal warp, cover and all.
	NoBackground bool `json:"no_background,omitempty"`
	// Direction is which way through the trip the warp went, by filming date:
	// WarpForward or WarpBack. The landing clip is only known once the cover
	// is up, so it travels in a second message: a show that carries a
	// direction marks the warp already on screen and starts none.
	Direction string `json:"direction,omitempty"`
}

// The values of TimewarpShow.Direction.
const (
	WarpForward = "forward"
	WarpBack    = "back"
)

// ReplyShow is the payload for the reply.show subject: one command answer and
// the chatter it answers. The server queues these and shows them one at a time,
// so the wire carries no duration.
type ReplyShow struct {
	Envelope
	Username string `json:"username"`
	Msg      string `json:"msg"`
}

// LocationData is the payload for the location.update subject — everything
// onscreens-server knows about the currently-playing clip, pre-formatted for
// display: the location ("City, State", or a bare state when geocoding is
// unavailable), the state on its own, the date ("January 2, 2006"), the
// conditions when it was filmed ("Partly cloudy, 71°F"), and that day's sunset
// at that spot ("8:42 PM").
//
// onscreens-server caches it and resolves the rotators' $variables from it. Any
// field may be empty (no geocode yet, an archive lookup that failed), and a
// rotator line referencing an empty one simply isn't eligible to render — so
// the wire carries "unknown" as an absent value rather than a placeholder.
//
// Lat and Lng are the clip's coordinate, which the minimap overlay plots. The
// feed only publishes for a clip with a fix, so they are always a real place.
type LocationData struct {
	Envelope
	Location string  `json:"location"`
	State    string  `json:"state"`
	Date     string  `json:"date"`
	Weather  string  `json:"weather"`
	Sunset   string  `json:"sunset"`
	Lat      float64 `json:"lat"`
	Lng      float64 `json:"lng"`
}

// RotatorVar is the payload for the rotator.var subject: one named value a
// rotator line can embed as $name, from whichever producer knows it. The clip's
// own data travels on location.update; this carries everything else (who leads
// the month's miles, say), one name per message so each producer publishes on
// its own cadence.
//
// TTLSeconds is how long the value stays eligible without being republished —
// the producer knows how quickly its answer goes stale. An empty Value clears
// the name at once, which is how a producer withdraws what it said.
type RotatorVar struct {
	Envelope
	Name       string `json:"name"`
	Value      string `json:"value"`
	TTLSeconds int    `json:"ttl_seconds"`
}

// RotatorConfig is the payload for the rotator.config subject: the full
// corner-rotator copy for one platform, as edited in the admin console and
// stored in Postgres. It replaces the receiving server's pools wholesale rather
// than describing a delta — the console edits a whole list at a time, and a
// whole-document swap can't half-apply.
//
// Left and Right each carry a full command-hint pool and a promoMode promo pool;
// RareMessage is the left corner's easter egg ("" disables it). The live
// location/date lines aren't here — onscreens-server generates those from the
// playing clip and mixes them in at render time.
type RotatorConfig struct {
	Envelope
	Left        rotator.Corner `json:"left"`
	Right       rotator.Corner `json:"right"`
	RareMessage string         `json:"rare_message,omitempty"`
}

// RotatorConfigStreamName is the JetStream stream holding the last rotator copy
// published per platform — a last-value cache so a restarted onscreens-server
// reads its copy straight back instead of falling to the compiled-in defaults.
const RotatorConfigStreamName = "TRIPBOT_ONSCREENS_ROTATOR"

// GaugeShow is the payload for the gauge.show subject: how full the gas gauge
// reads, from 0 (empty) to 1 (full), and an optional caption beside it. What a
// full tank stands for is the publisher's business; the overlay only draws the
// level it is told.
type GaugeShow struct {
	Envelope
	Fraction float64 `json:"fraction"`
	Label    string  `json:"label,omitempty"`
}

// StateflagShow is the payload for the stateflag.show subject: the state whose
// flag to show, by full name ("Utah") or two-letter abbreviation.
type StateflagShow struct {
	Envelope
	State string `json:"state"`
}

// Command is the payload for events that carry no data beyond the
// envelope: every hide, plus gps.show and minimap.show (the server supplies
// its content and duration). A single type rather than a swarm of identical empty structs —
// the subject distinguishes them, and any event that grows a field
// graduates to its own named type then (as timewarp.show did).
type Command struct {
	Envelope
}
