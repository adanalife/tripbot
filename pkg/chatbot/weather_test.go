package chatbot

import (
	"context"
	"strings"
	"testing"
	"time"
)

// noopWeather is the default Weather in newTestApp: every lookup returns an
// empty description and no error, so command tests don't make HTTP calls.
type noopWeather struct{}

func (noopWeather) Historical(_ context.Context, _ time.Time, _, _ float64) (string, error) {
	return "", nil
}

func (noopWeather) Elevation(_ context.Context, _, _ float64) (float64, error) {
	return 0, nil
}

// recordingWeather captures the Historical call and returns a staged result,
// so tests can assert what !weather looked up and stage a description.
type recordingWeather struct {
	Result string
	Meters float64
	Err    error

	Calls []string
}

func (r *recordingWeather) Historical(_ context.Context, when time.Time, lat, lng float64) (string, error) {
	r.Calls = append(r.Calls, when.Format("2006-01-02"))
	return r.Result, r.Err
}

func (r *recordingWeather) Elevation(_ context.Context, _, _ float64) (float64, error) {
	return r.Meters, r.Err
}

func TestElevationCmd_SaysFeetAndMeters(t *testing.T) {
	app := newTestApp(newTestVideo("Colorado", 39.7392, -104.9903, time.Date(2018, 3, 7, 15, 0, 0, 0, time.UTC)))
	chat := &recordingChat{}
	app.Chat = chat
	app.Weather = &recordingWeather{Meters: 1599}

	app.elevationCmd(context.Background(), newTestUser("viewer1"), nil)

	if want := "We're 5246 feet (1599 m) above sea level."; len(chat.Says) != 1 || chat.Says[0] != want {
		t.Errorf("got %v, want [%q]", chat.Says, want)
	}
}

func TestElevationCmd_LookupErrorApologizes(t *testing.T) {
	app := newTestApp(newTestVideo("Colorado", 39.7392, -104.9903, time.Date(2018, 3, 7, 15, 0, 0, 0, time.UTC)))
	chat := &recordingChat{}
	app.Chat = chat
	app.Weather = &recordingWeather{Meters: 1599, Err: context.DeadlineExceeded}

	app.elevationCmd(context.Background(), newTestUser("viewer1"), nil)

	if len(chat.Says) != 1 || strings.Contains(chat.Says[0], "feet") {
		t.Errorf("expected one apology and no number, got %v", chat.Says)
	}
}

// A failed lookup leaves the overlay alone: it would only show the same feed
// the lookup couldn't reach.
func TestWeatherCmd_LookupErrorShowsNoOverlay(t *testing.T) {
	app := newTestApp(newTestVideo("Wyoming", 43.0, -108.0, time.Date(2018, 3, 7, 15, 0, 0, 0, time.UTC)))
	overlay := &recordingOnscreens{}
	app.Onscreens = overlay
	app.Weather = &recordingWeather{Err: context.DeadlineExceeded}

	app.weatherCmd(context.Background(), newTestUser("viewer1"), nil)

	if len(overlay.Calls) != 0 {
		t.Errorf("expected no overlay on a failed lookup, got %v", overlay.Calls)
	}
}

func TestWeatherCmd_SaysConditionsWithoutDate(t *testing.T) {
	app := newTestApp(newTestVideo("Wyoming", 43.0, -108.0, time.Date(2018, 3, 7, 15, 0, 0, 0, time.UTC)))
	chat := &recordingChat{}
	app.Chat = chat
	overlay := &recordingOnscreens{}
	app.Onscreens = overlay
	app.Weather = &recordingWeather{Result: "Clear sky, 58°F"}

	app.weatherCmd(context.Background(), newTestUser("viewer1"), nil)

	if len(overlay.Calls) != 1 || overlay.Calls[0] != "ShowWeather()" {
		t.Errorf("expected the weather overlay to show, got %v", overlay.Calls)
	}

	if len(chat.Says) != 1 {
		t.Fatalf("expected exactly one chat message, got %d: %v", len(chat.Says), chat.Says)
	}
	if chat.Says[0] != "Clear sky, 58°F" {
		t.Errorf("unexpected message %q", chat.Says[0])
	}
	if strings.Contains(chat.Says[0], "2018") || strings.Contains(chat.Says[0], "Mar") {
		t.Errorf("message should not contain the filmed date, got %q", chat.Says[0])
	}
}
