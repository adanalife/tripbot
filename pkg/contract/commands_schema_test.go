package contract

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	obse "github.com/adanalife/tripbot/pkg/obs-events"
	oe "github.com/adanalife/tripbot/pkg/onscreens-events"
	pe "github.com/adanalife/tripbot/pkg/playout-events"
)

// TestCommandsSchemaMatchesStructs reflects over the real wire-package
// command envelope structs and asserts the declared field lists (name +
// required) match field-for-field, in promoted order. Unlike the eventbus
// structs these embed a shared Envelope, so the walk flattens anonymous struct
// fields — the embedded Envelope's emitted_at is promoted to the front, exactly
// as it lands on the wire. A rename, added/removed field, or changed omitempty
// that isn't mirrored in commands.go fails here, so commands.json (and the
// Python types generated from it) can't silently drift from the wire format.
//
// Reflection lives in this test, not in commands.go, so pkg/contract never
// imports a wire package (package-boundary discipline).
func TestCommandsSchemaMatchesStructs(t *testing.T) {
	// A list, not a map: the bare-envelope Command schema stands for one struct
	// in each wire package.
	structs := []struct {
		title string
		typ   reflect.Type
	}{
		{"MiddleShow", reflect.TypeOf(oe.MiddleShow{})},
		{"TimewarpShow", reflect.TypeOf(oe.TimewarpShow{})},
		{"LeaderboardShow", reflect.TypeOf(oe.LeaderboardShow{})},
		{"GaugeShow", reflect.TypeOf(oe.GaugeShow{})},
		{"ReplyShow", reflect.TypeOf(oe.ReplyShow{})},
		{"LocationData", reflect.TypeOf(oe.LocationData{})},
		{"RotatorConfig", reflect.TypeOf(oe.RotatorConfig{})},
		{"Command", reflect.TypeOf(oe.Command{})},
		{"Command", reflect.TypeOf(pe.Command{})},
		{"Command", reflect.TypeOf(obse.Refresh{})},
		{"PlayoutSkip", reflect.TypeOf(pe.Skip{})},
		{"PlayoutBack", reflect.TypeOf(pe.Back{})},
		{"PlayoutSeek", reflect.TypeOf(pe.Seek{})},
		{"PlayFile", reflect.TypeOf(pe.PlayFile{})},
		{"PlayFileAt", reflect.TypeOf(pe.PlayFileAt{})},
		{"LastPlayed", reflect.TypeOf(pe.LastPlayed{})},
	}

	for _, s := range structs {
		title, typ := s.title, s.typ
		declared, ok := commandEnvelopeFields[title]
		if !ok {
			t.Errorf("%s: no declared field list in commandEnvelopeFields", title)
			continue
		}

		fromStruct := flattenJSONFields(typ)
		if len(fromStruct) != len(declared) {
			t.Errorf("%s: struct has %d json fields, declared schema has %d",
				title, len(fromStruct), len(declared))
			continue
		}
		for i := range fromStruct {
			if fromStruct[i].name != declared[i].Name {
				t.Errorf("%s field %d: struct json name %q != declared %q",
					title, i, fromStruct[i].name, declared[i].Name)
			}
			if fromStruct[i].required != declared[i].Required {
				t.Errorf("%s field %q: struct required=%v != declared required=%v",
					title, fromStruct[i].name, fromStruct[i].required, declared[i].Required)
			}
		}
	}
}

// TestCommandSubjectsMatchWirePackages renders each playout and obs subject
// constructor with the template's own placeholders and asserts it spells the
// declared subject, so the string tripbot publishes to and the one playout
// generates its subscriptions from cannot part ways.
func TestCommandSubjectsMatchWirePackages(t *testing.T) {
	raw, err := MarshalCommands()
	if err != nil {
		t.Fatalf("MarshalCommands: %v", err)
	}
	var contract struct {
		Subjects map[string]struct {
			Subject  string `json:"subject"`
			Wildcard string `json:"wildcard"`
			Stream   string `json:"stream"`
		} `json:"subjects"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	const env, platform = "{env}", "{platform}"
	subjects := map[string]string{
		"playout_play_random": pe.PlayRandomSubject(env, platform),
		"playout_play_file":   pe.PlayFileSubject(env, platform),
		"playout_play_at":     pe.PlayFileAtSubject(env, platform),
		"playout_skip":        pe.SkipSubject(env, platform),
		"playout_back":        pe.BackSubject(env, platform),
		"playout_seek":        pe.SeekSubject(env, platform),
		"playout_lastplayed":  pe.LastPlayedSubject(env, platform),
		"obs_refresh":         obse.RefreshSubject(env, platform),
	}
	for key, want := range subjects {
		if got := contract.Subjects[key].Subject; got != want {
			t.Errorf("%s: contract declares %q, the wire package builds %q", key, got, want)
		}
	}

	last := contract.Subjects["playout_lastplayed"]
	if want := pe.LastPlayedWildcard(env); last.Wildcard != want {
		t.Errorf("playout_lastplayed wildcard: contract declares %q, the wire package builds %q", last.Wildcard, want)
	}
	if last.Stream != pe.LastPlayedStream {
		t.Errorf("playout_lastplayed stream: contract declares %q, the wire package names %q", last.Stream, pe.LastPlayedStream)
	}
}

type jsonField struct {
	name     string
	required bool
}

// flattenJSONFields walks a struct's json-tagged fields in promotion order,
// recursing into anonymous embedded structs (so the embedded Envelope's
// emitted_at appears where Go promotes it — at the front). Mirrors how
// encoding/json flattens the embedded envelope onto the wire.
func flattenJSONFields(typ reflect.Type) []jsonField {
	var out []jsonField
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct && f.Tag.Get("json") == "" {
			out = append(out, flattenJSONFields(f.Type)...)
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		required := true
		for _, p := range parts[1:] {
			if p == "omitempty" {
				required = false
			}
		}
		out = append(out, jsonField{name: parts[0], required: required})
	}
	return out
}
