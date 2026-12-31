package chatbot

import (
	"context"
	"fmt"
	"time"
)

// noopOnscreens satisfies Onscreens for tests that don't care about the
// overlay surface — it just swallows every call.
type noopOnscreens struct{}

func (noopOnscreens) ShowLeaderboard(_ context.Context, _ string, _ [][]string) error { return nil }
func (noopOnscreens) HideMiddleText(_ context.Context) error                          { return nil }
func (noopOnscreens) ShowMiddleText(_ context.Context, _ string) error                { return nil }
func (noopOnscreens) ShowTimewarp(_ context.Context, _ string, _ bool) error          { return nil }
func (noopOnscreens) MarkTimewarp(_ context.Context, _ string) error                  { return nil }
func (noopOnscreens) ShowReply(_ context.Context, _, _ string) error                  { return nil }
func (noopOnscreens) ShowWeather(_ context.Context) error                             { return nil }
func (noopOnscreens) ShowStateflag(_ context.Context, _ string) error                 { return nil }
func (noopOnscreens) SetRotatorVar(_ context.Context, _, _ string, _ time.Duration) error {
	return nil
}

// recordingOnscreens captures every call made to it so tests can assert
// the chatbot invoked the expected overlay method with the expected args.
// All call records are appended in order to Calls.
type recordingOnscreens struct {
	Calls []string
	// NoBackground is the last ShowTimewarp call's background choice, kept off
	// Calls so the call-sequence assertions stay readable.
	NoBackground bool
}

func (r *recordingOnscreens) ShowLeaderboard(_ context.Context, title string, lb [][]string) error {
	r.Calls = append(r.Calls, fmt.Sprintf("ShowLeaderboard(%q, %d rows)", title, len(lb)))
	return nil
}
func (r *recordingOnscreens) HideMiddleText(_ context.Context) error {
	r.Calls = append(r.Calls, "HideMiddleText()")
	return nil
}
func (r *recordingOnscreens) ShowMiddleText(_ context.Context, msg string) error {
	r.Calls = append(r.Calls, fmt.Sprintf("ShowMiddleText(%q)", msg))
	return nil
}
func (r *recordingOnscreens) ShowTimewarp(_ context.Context, username string, noBackground bool) error {
	r.Calls = append(r.Calls, fmt.Sprintf("ShowTimewarp(%q)", username))
	r.NoBackground = noBackground
	return nil
}
func (r *recordingOnscreens) MarkTimewarp(_ context.Context, direction string) error {
	r.Calls = append(r.Calls, fmt.Sprintf("MarkTimewarp(%q)", direction))
	return nil
}
func (r *recordingOnscreens) ShowReply(_ context.Context, username, msg string) error {
	r.Calls = append(r.Calls, fmt.Sprintf("ShowReply(%q, %q)", username, msg))
	return nil
}
func (r *recordingOnscreens) ShowWeather(_ context.Context) error {
	r.Calls = append(r.Calls, "ShowWeather()")
	return nil
}
func (r *recordingOnscreens) ShowStateflag(_ context.Context, state string) error {
	r.Calls = append(r.Calls, fmt.Sprintf("ShowStateflag(%q)", state))
	return nil
}
func (r *recordingOnscreens) SetRotatorVar(_ context.Context, name, value string, _ time.Duration) error {
	r.Calls = append(r.Calls, fmt.Sprintf("SetRotatorVar(%q, %q)", name, value))
	return nil
}
