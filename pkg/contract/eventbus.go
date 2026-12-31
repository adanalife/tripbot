package contract

import (
	"bytes"
	"encoding/json"
)

// This file declares the eventbus registry — the NATS subjects tripbot
// publishes and tripbot-console consumes, with each payload as a JSON Schema
// (draft 2020-12). It is emitted as the sibling eventbus.json by
// `go generate ./pkg/contract`, exactly like the service/port contract.
//
// Why it lives here: tripbot's pkg/eventbus is the single source of truth for
// these subjects + envelopes (the only publisher), but the Python console
// rebuilt the subject strings + payload field names by hand, with no shared
// artifact — a Go rename silently broke the consumer (and stalled real work,
// e.g. a wrong subject string is an on-stream no-op). eventbus.json is the one
// synced file the console reads (`task contract:sync`), so every subject,
// transport, stream, and exact payload shape is discoverable in one place
// instead of guessed.
//
// Drift guard: this is hand-declared (like the service/port constants), and
// eventbus_schema_test.go reflects over the real pkg/eventbus structs to assert
// the declared field names + required-ness match field-for-field — so a struct
// change that isn't mirrored here fails CI. Reflection stays in the test so
// pkg/contract itself never imports pkg/eventbus (package-boundary discipline).
//
// JSON Schema (not a bespoke shape) so a consumer can run a standard
// schema->types generator, and so a later protobuf migration maps 1-1: each
// schema title is the future message name, and the snake_case fields already
// match protobuf convention.

const eventbusComment = "Generated from pkg/eventbus via `go generate ./pkg/contract` — do not hand-edit. The NATS subject + envelope registry tripbot publishes and tripbot-console consumes; payload schemas are JSON Schema (draft 2020-12)."

// subjectPattern documents the project-wide subject convention. The env segment
// is templated per deploy; {domain}.{event} is filled by each subject below.
const subjectPattern = "tripbot.{env}.{domain}.{event}"

// orderedObject marshals as a JSON object with members in slice order, so the
// generated eventbus.json is stable + reviewable (mirrors the ordered Marshal
// the service/port contract uses). Reuses pair for its entries.
type orderedObject []pair

func (o orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := marshalNoEscape(e.Key)
		if err != nil {
			return nil, err
		}
		val, err := marshalNoEscape(e.Value)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// marshalNoEscape JSON-marshals v without HTML escaping (so subject templates
// like "tripbot.{env}.{domain}.{event}" render literally rather than as <
// sequences) and without the trailing newline json.Encoder appends.
func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// field is one declared envelope property: its JSON name, its JSON Schema node,
// and whether it's required (present unconditionally — i.e. the Go struct field
// carries no omitempty). The field lists below are the source the reflection
// test checks against the real pkg/eventbus structs.
type field struct {
	Name     string
	Schema   orderedObject
	Required bool
}

// JSON Schema node builders.
func strType() orderedObject  { return orderedObject{{"type", "string"}} }
func dateType() orderedObject { return orderedObject{{"type", "string"}, {"format", "date-time"}} }
func intType() orderedObject  { return orderedObject{{"type", "integer"}} }
func numType() orderedObject  { return orderedObject{{"type", "number"}} }
func boolType() orderedObject { return orderedObject{{"type", "boolean"}} }

func refType(name string) orderedObject { return orderedObject{{"$ref", "#/$defs/" + name}} }

// mapType renders a Go map with string keys: an object whose keys are open and
// whose values all share one schema.
func mapType(values orderedObject) orderedObject {
	return orderedObject{{"type", "object"}, {"additionalProperties", values}}
}

func arrayType(items orderedObject) orderedObject {
	return orderedObject{{"type", "array"}, {"items", items}}
}

// objectSchema renders []field as a JSON Schema object node (type/title/
// properties/required), properties in declared order.
func objectSchema(title string, fields []field) orderedObject {
	props := make(orderedObject, 0, len(fields))
	required := make([]string, 0, len(fields))
	for _, f := range fields {
		props = append(props, pair{f.Name, f.Schema})
		if f.Required {
			required = append(required, f.Name)
		}
	}
	return orderedObject{
		{"type", "object"},
		{"title", title},
		{"properties", props},
		{"required", required},
	}
}

// Declared envelope field lists. Each mirrors the json tags (name + omitempty)
// of the matching pkg/eventbus struct, in struct-declaration order;
// eventbus_schema_test.go asserts the match.
var (
	chatMessageFields = []field{
		{"platform", strType(), false},
		{"username", strType(), true},
		{"user_id", strType(), false},
		{"text", strType(), true},
		{"message_id", strType(), false},
		{"moderator", boolType(), false},
		{"subscriber", boolType(), false},
		{"broadcaster", boolType(), false},
		{"badges", mapType(intType()), false},
		{"emotes", arrayType(refType("Emote")), false},
		{"reply", refType("ChatReply"), false},
		{"message_type", strType(), false},
		{"color", strType(), false},
		{"video_id", intType(), false},
		{"video_file", strType(), false},
		{"video_ts_sec", numType(), false},
		{"emitted_at", dateType(), true},
	}
	chatReplyFields = []field{
		{"parent_message_id", strType(), true},
		{"parent_username", strType(), false},
		{"parent_user_id", strType(), false},
		{"parent_text", strType(), false},
	}
	// Start/End index the message text in code points with an inclusive end —
	// Twitch's own convention, carried through so the console can slice its
	// (code-point-indexed) strings directly.
	emoteFields = []field{
		{"id", strType(), true},
		{"start", intType(), true},
		{"end", intType(), true},
	}
	chatDeletedFields = []field{
		{"platform", strType(), true},
		{"user_id", strType(), true},
		{"username", strType(), false},
		{"message_id", strType(), false},
		{"emitted_at", dateType(), true},
	}
	subscriberEventFields = []field{
		{"platform", strType(), false},
		{"kind", strType(), true},
		{"username", strType(), true},
		{"tier", strType(), false},
		{"months", intType(), false},
		{"streak", intType(), false},
		{"gift_count", intType(), false},
		{"gift_name", strType(), false},
		{"effect", strType(), false},
		{"is_anonymous", boolType(), false},
		{"message", strType(), false},
		{"followers", intType(), false},
		{"account_created_at", dateType(), false},
		{"broadcaster_type", strType(), false},
		{"avatar_url", strType(), false},
		{"miles", numType(), false},
		{"guesses", intType(), false},
		{"guesses_correct", intType(), false},
		{"emitted_at", dateType(), true},
	}
	viewerCountFields = []field{
		{"platform", strType(), false},
		{"count", intType(), true},
		{"emitted_at", dateType(), true},
	}
	videoChangedFields = []field{
		{"platform", strType(), false},
		{"file", strType(), true},
		{"state", strType(), true},
		{"flagged", boolType(), true},
		{"lat", numType(), true},
		{"lng", numType(), true},
		{"heading", numType(), false},
		{"speed_mps", numType(), false},
		{"emitted_at", dateType(), true},
	}
	authStatusFields = []field{
		{"platform", strType(), true},
		{"accounts", arrayType(refType("AuthAccount")), true},
		{"emitted_at", dateType(), true},
	}
	authAccountFields = []field{
		{"account", strType(), true},
		{"login_as", strType(), false},
		{"expires_at", dateType(), false},
		{"reason", strType(), false},
	}
	obsStreamFields = []field{
		{"platform", strType(), true},
		{"state", strType(), false},
		{"reachable", boolType(), true},
		{"emitted_at", dateType(), true},
	}
	egressStateFields = []field{
		{"platform", strType(), true},
		{"configured", boolType(), true},
		{"live", boolType(), true},
		{"title", strType(), false},
		{"detail", strType(), false},
		{"lifecycle", strType(), false},
		{"emitted_at", dateType(), true},
	}
	audioBedFields = []field{
		{"platform", strType(), true},
		{"bed", strType(), true},
		{"playing", strType(), true},
		{"station", strType(), true},
		{"voicing", strType(), true},
		{"playing_album", strType(), false},
		{"track", strType(), false},
		{"pending", refType("AudioBedSwitch"), false},
		{"emitted_at", dateType(), true},
	}
	audioBedSwitchFields = []field{
		{"bed", strType(), true},
		{"station", strType(), false},
		{"voicing", strType(), false},
		{"at", dateType(), true},
	}
	chatModeFields = []field{
		{"platform", strType(), true},
		{"slow_seconds", intType(), true},
		{"follower_minutes", intType(), false},
		{"subscribers_only", boolType(), true},
		{"emote_only", boolType(), true},
		{"unique_only", boolType(), true},
		{"emitted_at", dateType(), true},
	}
	chatHeldFields = []field{
		{"platform", strType(), true},
		{"held", arrayType(refType("HeldMessage")), true},
		{"emitted_at", dateType(), true},
	}
	heldMessageFields = []field{
		{"message_id", strType(), true},
		{"author", strType(), true},
		{"author_id", strType(), true},
		{"text", strType(), true},
		{"category", strType(), true},
		{"level", intType(), true},
		{"held_at", dateType(), true},
	}
	featureFlagsFields = []field{
		{"platform", strType(), true},
		{"flags", arrayType(refType("FeatureFlag")), true},
		{"emitted_at", dateType(), true},
	}
	featureFlagFields = []field{
		{"key", strType(), true},
		{"description", strType(), true},
		{"enabled", boolType(), true},
		{"enabled_for_usernames", arrayType(strType()), false},
		{"enabled_for_roles", arrayType(strType()), false},
		{"target_removal_date", dateType(), false},
	}
	youtubeBroadcastFields = []field{
		{"video_id", strType(), true},
		{"live", boolType(), true},
		{"privacy", strType(), true},
		{"emitted_at", dateType(), true},
	}
	// youtube's shape plus facebook's broadcast-object fields: privacy carries
	// facebook's two states ("public"/"unpublished") instead of youtube's
	// three, broadcast_id is the live-video object id (the Live Producer
	// dashboard key), and permalink_url the site-relative watch path — the
	// only link that resolves an unpublished broadcast.
	facebookBroadcastFields = []field{
		{"video_id", strType(), true},
		{"live", boolType(), true},
		{"privacy", strType(), true},
		{"broadcast_id", strType(), true},
		{"permalink_url", strType(), true},
		{"emitted_at", dateType(), true},
	}
)

// envelopeFields maps each declared schema title to its field list so the
// reflection test can cross-check against the real pkg/eventbus structs.
var envelopeFields = map[string][]field{
	"ChatMessage":       chatMessageFields,
	"ChatDeleted":       chatDeletedFields,
	"SubscriberEvent":   subscriberEventFields,
	"ViewerCount":       viewerCountFields,
	"VideoChanged":      videoChangedFields,
	"AuthStatus":        authStatusFields,
	"AuthAccount":       authAccountFields,
	"Emote":             emoteFields,
	"ChatReply":         chatReplyFields,
	"OBSStream":         obsStreamFields,
	"EgressState":       egressStateFields,
	"AudioBed":          audioBedFields,
	"AudioBedSwitch":    audioBedSwitchFields,
	"ChatMode":          chatModeFields,
	"ChatHeld":          chatHeldFields,
	"HeldMessage":       heldMessageFields,
	"FeatureFlags":      featureFlagsFields,
	"FeatureFlag":       featureFlagFields,
	"YoutubeBroadcast":  youtubeBroadcastFields,
	"FacebookBroadcast": facebookBroadcastFields,
}

// eventbusContract builds the full registry in stable on-disk order: the four
// observation subjects, then the shared $defs. Order within each subject is
// subject -> wildcard? -> transport -> stream? -> schema.
func eventbusContract() orderedObject {
	return orderedObject{
		{"_comment", eventbusComment},
		{"subject_pattern", subjectPattern},
		{"subjects", orderedObject{
			{"chat_message", orderedObject{
				{"subject", "tripbot.{env}.chat.message"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_CHAT"},
				{"schema", objectSchema("ChatMessage", chatMessageFields)},
			}},
			{"chat_deleted", orderedObject{
				{"subject", "tripbot.{env}.chat.deleted"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_CHAT"},
				{"schema", objectSchema("ChatDeleted", chatDeletedFields)},
			}},
			{"chat_subscriber", orderedObject{
				{"subject", "tripbot.{env}.chat.subscriber"},
				{"transport", "core"},
				{"schema", objectSchema("SubscriberEvent", subscriberEventFields)},
			}},
			{"viewers_count", orderedObject{
				{"subject", "tripbot.{env}.viewers.count"},
				{"transport", "core"},
				{"schema", objectSchema("ViewerCount", viewerCountFields)},
			}},
			{"video_changed", orderedObject{
				{"subject", "tripbot.{env}.video.changed"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_VIDEO"},
				{"schema", objectSchema("VideoChanged", videoChangedFields)},
			}},
			{"auth_status", orderedObject{
				{"subject", "tripbot.{env}.auth.status.{platform}"},
				{"wildcard", "tripbot.{env}.auth.status.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_AUTH"},
				{"schema", objectSchema("AuthStatus", authStatusFields)},
			}},
			{"obs_stream", orderedObject{
				{"subject", "tripbot.{env}.obs.stream.{platform}"},
				{"wildcard", "tripbot.{env}.obs.stream.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_OBS"},
				{"schema", objectSchema("OBSStream", obsStreamFields)},
			}},
			{"egress_state", orderedObject{
				{"subject", "tripbot.{env}.egress.state.{platform}"},
				{"wildcard", "tripbot.{env}.egress.state.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_EGRESS"},
				{"schema", objectSchema("EgressState", egressStateFields)},
			}},
			{"audio_bed", orderedObject{
				{"subject", "tripbot.{env}.audio.bed.{platform}"},
				{"wildcard", "tripbot.{env}.audio.bed.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_AUDIO"},
				{"schema", objectSchema("AudioBed", audioBedFields)},
			}},
			{"chat_mode", orderedObject{
				{"subject", "tripbot.{env}.chat.mode.{platform}"},
				{"wildcard", "tripbot.{env}.chat.mode.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_CHAT_MODE"},
				{"schema", objectSchema("ChatMode", chatModeFields)},
			}},
			{"chat_held", orderedObject{
				{"subject", "tripbot.{env}.chat.held.{platform}"},
				{"wildcard", "tripbot.{env}.chat.held.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_CHAT_HELD"},
				{"schema", objectSchema("ChatHeld", chatHeldFields)},
			}},
			{"flags_snapshot", orderedObject{
				{"subject", "tripbot.{env}.flags.snapshot.{platform}"},
				{"wildcard", "tripbot.{env}.flags.snapshot.*"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_FLAGS"},
				{"schema", objectSchema("FeatureFlags", featureFlagsFields)},
			}},
			{"youtube_broadcast", orderedObject{
				{"subject", "tripbot.{env}.youtube.broadcast"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_YOUTUBE"},
				{"schema", objectSchema("YoutubeBroadcast", youtubeBroadcastFields)},
			}},
			{"facebook_broadcast", orderedObject{
				{"subject", "tripbot.{env}.facebook.broadcast"},
				{"transport", "jetstream"},
				{"stream", "TRIPBOT_FACEBOOK"},
				{"schema", objectSchema("FacebookBroadcast", facebookBroadcastFields)},
			}},
		}},
		{"$defs", orderedObject{
			{"AuthAccount", objectSchema("AuthAccount", authAccountFields)},
			{"Emote", objectSchema("Emote", emoteFields)},
			{"ChatReply", objectSchema("ChatReply", chatReplyFields)},
			{"AudioBedSwitch", objectSchema("AudioBedSwitch", audioBedSwitchFields)},
			{"FeatureFlag", objectSchema("FeatureFlag", featureFlagFields)},
			{"HeldMessage", objectSchema("HeldMessage", heldMessageFields)},
		}},
	}
}

// MarshalEventbus renders eventbus.json: the registry as 2-space-indented JSON
// with stable key order + trailing newline (the bytes the generator writes and
// the golden test compares against).
func MarshalEventbus() ([]byte, error) {
	compact, err := eventbusContract().MarshalJSON()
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
