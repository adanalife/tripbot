package bedprefs

import (
	"testing"

	"github.com/adanalife/tripbot/pkg/database/testdb"
)

func TestStationRoundTripsPerPlatform(t *testing.T) {
	s := New(testdb.New(t))
	if got, err := s.Station(t.Context(), "twitch"); err != nil || got != "" {
		t.Fatalf("Station before any save = %q, err %v; want none", got, err)
	}
	for _, save := range [][2]string{{"twitch", "lofi"}, {"youtube", "adanalife"}, {"twitch", "texas-toast"}} {
		if err := s.SaveStation(t.Context(), save[0], save[1]); err != nil {
			t.Fatalf("SaveStation(%v): %v", save, err)
		}
	}
	for platform, want := range map[string]string{"twitch": "texas-toast", "youtube": "adanalife"} {
		if got, err := s.Station(t.Context(), platform); err != nil || got != want {
			t.Errorf("Station(%s) = %q, err %v; want %q", platform, got, err, want)
		}
	}
}
