package chatbot

import (
	"context"

	"github.com/adanalife/tripbot/pkg/events"
)

// noopEvents satisfies Events for tests that don't assert on the durable
// event trail; every write succeeds and is discarded.
type noopEvents struct{}

func (noopEvents) Follow(_ context.Context, _ string, _ events.Airing) error    { return nil }
func (noopEvents) Subscribe(_ context.Context, _ string, _ events.Airing) error { return nil }
func (noopEvents) Unsubscribe(_ context.Context, _ string) error                { return nil }
func (noopEvents) Raided(_ context.Context, _ events.Raid) error                { return nil }
func (noopEvents) Correction(_ context.Context, _ string, _ float64) error      { return nil }
func (noopEvents) GuessSubmitted(_ context.Context, _ events.GuessSubmission) error {
	return nil
}
func (noopEvents) Timewarp(_ context.Context, _ events.Warp) error { return nil }
func (noopEvents) CommandRefused(_ context.Context, _ events.CommandRefusal) error {
	return nil
}
func (noopEvents) CommandRan(_ context.Context, _ events.CommandRun) error {
	return nil
}
func (noopEvents) ChatLine(_ context.Context, _ events.ChatLine) error { return nil }
func (noopEvents) GuessRecord(_ context.Context, _, _ string) (int64, int64) {
	return 0, 0
}

// recordingEvents captures the event rows a run produced, so the emit sites
// can be asserted on without a database.
// recordedCorrection is one Correction call — the function takes loose args
// rather than a struct, so the recorder names them here.
type recordedCorrection struct {
	Username string
	Delta    float64
}

type recordingEvents struct {
	Follows []string
	// Airings is what each Follow and Subscribe was stamped with, in call order.
	Airings   []events.Airing
	Subs      []string
	Unsubs    []string
	Guesses   []events.GuessSubmission
	Timewarps []events.Warp

	Corrections []recordedCorrection

	Refusals []events.CommandRefusal
	Raids    []events.Raid
	Runs     []events.CommandRun
	Lines    []events.ChatLine

	// GuessTotal/GuessCorrect is what GuessRecord answers, for the commands
	// that read a viewer's history back rather than adding to it.
	GuessTotal   int64
	GuessCorrect int64
}

func (r *recordingEvents) ChatLine(_ context.Context, l events.ChatLine) error {
	r.Lines = append(r.Lines, l)
	return nil
}

func (r *recordingEvents) GuessRecord(_ context.Context, _, _ string) (int64, int64) {
	return r.GuessTotal, r.GuessCorrect
}

func (r *recordingEvents) Correction(_ context.Context, username string, delta float64) error {
	r.Corrections = append(r.Corrections, recordedCorrection{username, delta})
	return nil
}

func (r *recordingEvents) GuessSubmitted(_ context.Context, g events.GuessSubmission) error {
	r.Guesses = append(r.Guesses, g)
	return nil
}

func (r *recordingEvents) Timewarp(_ context.Context, w events.Warp) error {
	r.Timewarps = append(r.Timewarps, w)
	return nil
}

func (r *recordingEvents) Follow(_ context.Context, username string, airing events.Airing) error {
	r.Airings = append(r.Airings, airing)
	r.Follows = append(r.Follows, username)
	return nil
}

func (r *recordingEvents) Subscribe(_ context.Context, username string, airing events.Airing) error {
	r.Airings = append(r.Airings, airing)
	r.Subs = append(r.Subs, username)
	return nil
}

func (r *recordingEvents) Unsubscribe(_ context.Context, username string) error {
	r.Unsubs = append(r.Unsubs, username)
	return nil
}

func (r *recordingEvents) CommandRefused(_ context.Context, ref events.CommandRefusal) error {
	r.Refusals = append(r.Refusals, ref)
	return nil
}

func (r *recordingEvents) Raided(_ context.Context, raid events.Raid) error {
	r.Raids = append(r.Raids, raid)
	return nil
}

func (r *recordingEvents) CommandRan(_ context.Context, run events.CommandRun) error {
	r.Runs = append(r.Runs, run)
	return nil
}
