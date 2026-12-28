package contract

import (
	"bytes"
	"encoding/json"
)

// This file declares the *command* registry — the NATS subjects that
// drive the on-screen overlays (timewarp, middle text, leaderboard, GPS, reply,
// minimap, gas gauge, weather, state flag) plus the location and rotator-config feeds, the
// playout playback commands with the lastplayed record playout keeps, and the
// OBS browser-source reload,
// with each payload as a JSON Schema (draft 2020-12). It is emitted as the sibling commands.json by
// `go generate ./pkg/contract`, exactly like eventbus.json.
//
// The distinction from eventbus.json: eventbus is *observations* tripbot
// publishes and the console consumes (facts about what happened). This is
// *commands* — imperatives that onscreens-server subscribes to and acts on.
// tripbot already publishes them (pkg/onscreens-client); this contract lets the
// admin console publish the same subjects to drive the overlays from a button,
// without hand-rebuilding the subject strings or payload shapes (the exact
// hazard the eventbus contract was created for).
//
// Source of truth: the per-domain wire-format packages — pkg/onscreens-events
// (imported by both the tripbot publisher and the onscreens-server subscriber),
// pkg/playout-events (tripbot publishes; the playout server, in its own repo,
// subscribes and generates its subject constants from commands.json) and
// pkg/obs-events (the console publishes; tripbot subscribes).
// commands_schema_test.go reflects over those structs — flattening the embedded
// Envelope — to assert the declared field names + required-ness match, and
// renders each package's subject constructor against the declared template, so
// a struct or subject change that isn't mirrored here fails CI. Reflection
// stays in the test so pkg/contract never imports a wire package
// (package-boundary discipline).

const commandsComment = "Generated from pkg/onscreens-events, pkg/playout-events and pkg/obs-events via `go generate ./pkg/contract` — do not hand-edit. The NATS command subject + envelope registry: the onscreens commands tripbot and the admin console publish and onscreens-server consumes, the playback commands playout consumes with the lastplayed record it keeps, and the OBS reload tripbot consumes; payload schemas are JSON Schema (draft 2020-12)."

// commandSubjectPattern documents the command subject convention. It
// differs from the eventbus pattern by a trailing {platform} leaf — each
// subscriber (onscreens-twitch / onscreens-youtube, playout-twitch /
// playout-youtube, each platform's tripbot) subscribes only to its own
// platform, so a Twitch-triggered overlay never renders on YouTube. {verb} is
// one or two segments: onscreens commands spell it {overlay}.{verb}.
const commandSubjectPattern = "tripbot.{env}.{domain}.{verb}.{platform}"

// Declared onscreens command envelope field lists. Each mirrors the json tags of
// the matching pkg/onscreens-events struct in promoted-field order (the embedded
// Envelope's emitted_at comes first). commands_schema_test.go asserts the match.
var (
	middleShowFields = []field{
		{"emitted_at", dateType(), true},
		{"msg", strType(), true},
		{"hide_after_seconds", intType(), false},
	}
	timewarpShowFields = []field{
		{"emitted_at", dateType(), true},
		{"username", strType(), true},
		{"no_background", boolType(), false},
		{"direction", strType(), false},
	}
	leaderboardShowFields = []field{
		{"emitted_at", dateType(), true},
		{"title", strType(), true},
		{"rows", arrayType(arrayType(strType())), true},
	}
	gaugeShowFields = []field{
		{"emitted_at", dateType(), true},
		{"fraction", numType(), true},
		{"label", strType(), false},
	}
	replyShowFields = []field{
		{"emitted_at", dateType(), true},
		{"username", strType(), true},
		{"msg", strType(), true},
	}
	stateflagShowFields = []field{
		{"emitted_at", dateType(), true},
		{"state", strType(), true},
	}
	locationUpdateFields = []field{
		{"emitted_at", dateType(), true},
		{"location", strType(), true},
		{"state", strType(), true},
		{"date", strType(), true},
		{"weather", strType(), true},
		{"sunset", strType(), true},
		{"lat", numType(), true},
		{"lng", numType(), true},
	}
	rotatorVarFields = []field{
		{"emitted_at", dateType(), true},
		{"name", strType(), true},
		{"value", strType(), true},
		{"ttl_seconds", intType(), true},
	}
	// One rotator line: the text plus its optional platform scoping and
	// selection weight. Mirrors pkg/rotator.Message.
	rotatorMessageFields = []field{
		{"text", strType(), true},
		{"platforms", arrayType(strType()), false},
		{"weight", intType(), false},
	}
	// One corner's two pools: the full command-hint set, and the promo set used
	// where a hinted !command couldn't produce a visible result. Mirrors
	// pkg/rotator.Corner.
	rotatorCornerFields = []field{
		{"messages", arrayType(objectSchema("RotatorMessage", rotatorMessageFields)), true},
		{"promo_messages", arrayType(objectSchema("RotatorMessage", rotatorMessageFields)), true},
	}
	rotatorConfigFields = []field{
		{"emitted_at", dateType(), true},
		{"left", objectSchema("RotatorCorner", rotatorCornerFields), true},
		{"right", objectSchema("RotatorCorner", rotatorCornerFields), true},
		{"rare_message", strType(), false},
	}
	// commandFields is the bare envelope shared by every hide plus gps.show,
	// minimap.show and weather.show —
	// the pkg/onscreens-events Command type (no data beyond the envelope).
	commandFields = []field{
		{"emitted_at", dateType(), true},
	}

	// Playout payloads mirror pkg/playout-events. Skip and back share a shape
	// and keep their own titles, as they keep their own Go types.
	playoutStepFields = []field{
		{"emitted_at", dateType(), true},
		{"n", intType(), true},
	}
	playoutSeekFields = []field{
		{"emitted_at", dateType(), true},
		{"delta_ms", intType(), true},
	}
	playFileFields = []field{
		{"emitted_at", dateType(), true},
		{"file", strType(), true},
	}
	playFileAtFields = []field{
		{"emitted_at", dateType(), true},
		{"file", strType(), true},
		{"position_ms", intType(), false},
	}
	// emitted_at is a plain string here, not a date-time: playout publishes the
	// record with it empty, and nothing reads it back.
	lastPlayedFields = []field{
		{"emitted_at", strType(), true},
		{"file", strType(), true},
		{"position_ms", intType(), false},
	}
)

// commandEnvelopeFields maps each declared schema title to its field list so the
// reflection test can cross-check against the real pkg/onscreens-events structs.
var commandEnvelopeFields = map[string][]field{
	"MiddleShow":      middleShowFields,
	"TimewarpShow":    timewarpShowFields,
	"LeaderboardShow": leaderboardShowFields,
	"GaugeShow":       gaugeShowFields,
	"ReplyShow":       replyShowFields,
	"LocationData":    locationUpdateFields,
	"RotatorVar":      rotatorVarFields,
	"RotatorConfig":   rotatorConfigFields,
	"Command":         commandFields,
	"PlayoutSkip":     playoutStepFields,
	"PlayoutBack":     playoutStepFields,
	"PlayoutSeek":     playoutSeekFields,
	"PlayFile":        playFileFields,
	"PlayFileAt":      playFileAtFields,
	"LastPlayed":      lastPlayedFields,
}

// domainSubject renders one subject entry: the subject template, the transport
// (core NATS for every command — fire-and-forget, nothing replayed), and the
// payload schema.
func domainSubject(domain, verb, schemaTitle string, fields []field) orderedObject {
	return orderedObject{
		{"subject", "tripbot.{env}." + domain + "." + verb + ".{platform}"},
		{"transport", "core"},
		{"schema", objectSchema(schemaTitle, fields)},
	}
}

// commandSubject renders one onscreens command entry.
func commandSubject(overlay, verb, schemaTitle string, fields []field) orderedObject {
	return domainSubject("onscreens", overlay+"."+verb, schemaTitle, fields)
}

// commandsContract builds the full command registry in stable on-disk
// order: onscreens grouped by overlay (show before hide), then the feeds, then
// playout, then obs.
func commandsContract() orderedObject {
	return orderedObject{
		{"_comment", commandsComment},
		{"subject_pattern", commandSubjectPattern},
		{"subjects", orderedObject{
			{"middle_show", commandSubject("middle", "show", "MiddleShow", middleShowFields)},
			{"middle_hide", commandSubject("middle", "hide", "Command", commandFields)},
			{"leaderboard_show", commandSubject("leaderboard", "show", "LeaderboardShow", leaderboardShowFields)},
			{"leaderboard_hide", commandSubject("leaderboard", "hide", "Command", commandFields)},
			{"timewarp_show", commandSubject("timewarp", "show", "TimewarpShow", timewarpShowFields)},
			{"timewarp_hide", commandSubject("timewarp", "hide", "Command", commandFields)},
			{"gps_show", commandSubject("gps", "show", "Command", commandFields)},
			{"gps_hide", commandSubject("gps", "hide", "Command", commandFields)},
			{"reply_show", commandSubject("reply", "show", "ReplyShow", replyShowFields)},
			{"minimap_show", commandSubject("minimap", "show", "Command", commandFields)},
			{"minimap_hide", commandSubject("minimap", "hide", "Command", commandFields)},
			{"gauge_show", commandSubject("gauge", "show", "GaugeShow", gaugeShowFields)},
			{"gauge_hide", commandSubject("gauge", "hide", "Command", commandFields)},
			{"weather_show", commandSubject("weather", "show", "Command", commandFields)},
			{"stateflag_show", commandSubject("stateflag", "show", "StateflagShow", stateflagShowFields)},
			{"location_update", commandSubject("location", "update", "LocationData", locationUpdateFields)},
			{"rotator_var", commandSubject("rotator", "var", "RotatorVar", rotatorVarFields)},
			{"rotator_config", commandSubject("rotator", "config", "RotatorConfig", rotatorConfigFields)},
			{"playout_play_random", domainSubject("playout", "play.random", "Command", commandFields)},
			{"playout_play_file", domainSubject("playout", "play.file", "PlayFile", playFileFields)},
			{"playout_play_at", domainSubject("playout", "play.at", "PlayFileAt", playFileAtFields)},
			{"playout_skip", domainSubject("playout", "skip", "PlayoutSkip", playoutStepFields)},
			{"playout_back", domainSubject("playout", "back", "PlayoutBack", playoutStepFields)},
			{"playout_seek", domainSubject("playout", "seek", "PlayoutSeek", playoutSeekFields)},
			// State, not a command: playout publishes where its playhead is and
			// reads it back on startup; the stream keeps the last record per
			// platform. It sits here because playout reads this file and no other.
			{"playout_lastplayed", orderedObject{
				{"subject", "tripbot.{env}.playout.lastplayed.{platform}"},
				{"wildcard", "tripbot.{env}.playout.lastplayed.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_PLAYOUT_LASTPLAYED"},
				{"schema", objectSchema("LastPlayed", lastPlayedFields)},
			}},
			{"obs_refresh", domainSubject("obs", "refresh", "Command", commandFields)},
		}},
	}
}

// MarshalCommands renders commands.json: the registry as 2-space-indented JSON
// with stable key order + trailing newline (the bytes the generator writes and
// the golden test compares against).
func MarshalCommands() ([]byte, error) {
	compact, err := commandsContract().MarshalJSON()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
