package beds

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadStations(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := write("ok.json", `[{"id":"a","name":"A","url":"https://radio.example/a"},{"id":"b","url":"http://radio.example/b"}]`)
	got, err := readStations(ok)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "a" || got[1].Name != "b" {
		t.Errorf("got %+v; want both stations in file order, a nameless one named by id", got)
	}

	for name, body := range map[string]string{
		"empty.json":   `[]`,
		"blank.json":   ``,
		"invalid.json": `{"id":"a"}`,
		"dupe.json":    `[{"id":"a","url":"https://x.example/a"},{"id":"a","url":"https://x.example/b"}]`,
		"noid.json":    `[{"url":"https://x.example/a"}]`,
		"badurl.json":  `[{"id":"a","url":"ftp://x.example/a"}]`,
	} {
		if _, err := readStations(write(name, body)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := readStations(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file: want an error")
	}
}

// With no station list the radio bed refuses cleanly and the other beds still
// switch — a missing mount must not take the bed store down with it.
func TestNoStations_RadioRefusesOtherBedsWork(t *testing.T) {
	Stations = nil
	t.Cleanup(func() { Stations = testStations })
	LoadStations(filepath.Join(t.TempDir(), "missing.json"))

	o := &fakeOBS{}
	s := NewStore(o, CarHum, t.TempDir(), "twitch")
	if err := s.Set(context.Background(), Radio); !errors.Is(err, errNoStation) {
		t.Fatalf("Set(radio) err = %v; want errNoStation", err)
	}
	if o.network {
		t.Fatal("a refused radio switch reached OBS")
	}
	if err := s.Set(context.Background(), CarHum); err != nil {
		t.Fatalf("Set(carhum) with no stations: %v", err)
	}
	if err := s.SwapToRadio(context.Background()); !errors.Is(err, errNoStation) {
		t.Fatalf("SwapToRadio err = %v; want errNoStation", err)
	}
}

// A private station is listed, flag and all, but nothing that picks the
// stream's bed can land on it — the default skips it too.
func TestPrivateStation_ListedButNotSelectable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "stations.json")
	body := `[{"id":"home","url":"https://radio.example/home","private":true},{"id":"lofi","url":"https://radio.example/lofi"}]`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Stations = testStations })
	LoadStations(p)

	if len(Stations) != 2 || !Stations[0].Private || Stations[1].Private {
		t.Fatalf("Stations = %+v; want both, the first flagged private", Stations)
	}
	if got := DefaultStation(); got != "lofi" {
		t.Errorf("DefaultStation() = %q; want the first non-private, lofi", got)
	}
	if SelectableStation("home") || !SelectableStation("lofi") {
		t.Error("SelectableStation: want home refused and lofi accepted")
	}

	o := &fakeOBS{}
	s := NewStore(o, CarHum, t.TempDir(), "twitch")
	if err := s.SetStation(context.Background(), "home"); err == nil {
		t.Fatal("SetStation(private): want an error")
	}
	if o.network {
		t.Fatal("a refused private station reached OBS")
	}
	// A remembered private station (read back off OBS) is never re-selected:
	// choosing the radio tunes the default instead.
	s.station = "home"
	if err := s.Set(context.Background(), Radio); err != nil {
		t.Fatal(err)
	}
	if o.url != "https://radio.example/lofi" || s.Station() != "lofi" {
		t.Errorf("Set(radio) from a private station tuned %q (%q); want lofi", o.url, s.Station())
	}
}

// The list follows its file: a rewrite (the kubelet refreshing the mounted
// Secret, or a list that only became valid after startup) is read on the next
// lookup, and a rewrite that doesn't parse keeps the list already loaded.
func TestStationList_FollowsTheFile(t *testing.T) {
	t.Cleanup(func() { Stations = testStations; stationsSrc.path = "" })
	p := filepath.Join(t.TempDir(), "stations.json")
	write := func(body string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		// Same-second rewrites would stat alike on a coarse filesystem.
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(-time.Hour)

	write(`{"not": "a list"}`, base) // the v1 shape the 2026-10-21 bot parsed
	LoadStations(p)
	if len(StationList()) != 0 {
		t.Fatalf("an object parses as no stations, got %+v", Stations)
	}

	write(`[{"id":"lofi","name":"Lo-Fi","url":"https://radio.example/lofi"}]`, base.Add(time.Minute))
	if got := StationList(); len(got) != 1 || got[0].ID != "lofi" {
		t.Fatalf("after the rewrite StationList = %+v, want lofi", got)
	}
	if DefaultStation() != "lofi" {
		t.Errorf("DefaultStation = %q, want lofi", DefaultStation())
	}

	write(`[{"id":"lofi","name":"Lo-Fi","url":"https://radio.example/lofi"},{"id":"jazz","name":"Jazz","url":"https://radio.example/jazz"}]`, base.Add(2*time.Minute))
	if got := StationList(); len(got) != 2 || !SelectableStation("jazz") {
		t.Fatalf("after the second rewrite StationList = %+v, want lofi + jazz", got)
	}

	write(`not json`, base.Add(3*time.Minute))
	if got := StationList(); len(got) != 2 {
		t.Fatalf("a corrupt rewrite should keep the last list, got %+v", got)
	}
}

// Restarting the bot and OBS together boots OBS on the album, which names no
// station, so the tuned one has to come back from what was saved.
func TestWithStation_SurvivesARestartOntoTheAlbum(t *testing.T) {
	ctx := context.Background()
	dir := shareDir(t, 2)
	var saved string
	saves := 0
	save := func(_ context.Context, station string) error {
		saved = station
		saves++
		return nil
	}
	boot := &fakeOBS{settings: map[string]any{
		"is_local_file": true,
		"local_file":    filepath.Join(dir, "fifty-horizons", "a track.mp3"),
	}}

	// A default nobody chose isn't saved, so it can still change.
	s := NewStore(boot, Radio, dir, "twitch").WithStation("", save)
	s.Detect(ctx)
	if saves != 0 {
		t.Fatalf("booting on the default saved %q", saved)
	}
	if err := s.SetStation(ctx, "lofi"); err != nil {
		t.Fatal(err)
	}

	s = NewStore(boot, Radio, dir, "twitch").WithStation(saved, save)
	s.Detect(ctx)
	if err := s.SwapToRadio(ctx); err != nil {
		t.Fatal(err)
	}
	if boot.url != "https://radio.example/lofi" {
		t.Fatalf("after the restart the radio tuned %q; want lofi", boot.url)
	}

	// A station OBS reports beats the saved one, and is saved once in its place.
	saves = 0
	live := &fakeOBS{settings: map[string]any{"is_local_file": false, "input": "https://radio.example/jazz.mp3"}}
	s = NewStore(live, Radio, dir, "twitch").WithStation(saved, save)
	s.Detect(ctx)
	s.Detect(ctx)
	if s.Station() != "jazz" || saved != "jazz" || saves != 1 {
		t.Fatalf("station %q, saved %q in %d saves; want jazz saved once", s.Station(), saved, saves)
	}

	// A saved station that left the list falls back to the default.
	if s = NewStore(boot, Radio, dir, "twitch").WithStation("gone", save); s.Station() != DefaultStation() {
		t.Fatalf("station = %q; want the default", s.Station())
	}
}
