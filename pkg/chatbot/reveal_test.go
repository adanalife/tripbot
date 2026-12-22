package chatbot

import (
	"testing"

	"github.com/adanalife/tripbot/pkg/video"
)

// A reveal on a clip with no state (a !location where neither the playhead
// nor the clip names one) must not erase the reveal before it: a guess at
// the state that was named still leaned on it.
func TestNoteReveal_AnUnnamedStateKeepsTheLastReveal(t *testing.T) {
	app := newTestApp(video.Video{})
	app.noteReveal(newTestUser("alice"), "state", "Utah")
	app.noteReveal(newTestUser("bob"), "location", "")

	r := app.revealFor("Utah")
	if r == nil || r.By != "alice" || r.Command != "state" {
		t.Fatalf("revealFor(Utah) = %+v, want alice's !state reveal", r)
	}
	if app.revealFor("") != nil {
		t.Error("an unnamed state matched a reveal")
	}
}
