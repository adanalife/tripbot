package ignorelist

import (
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/database/testdb"
)

func TestKeyPrefersIDOverName(t *testing.T) {
	for _, tc := range []struct{ id, name, want string }{
		{"123", "Alice", "123"},
		{"", " Alice ", "name:alice"},
		{" ", "", ""},
	} {
		if got := Key(tc.id, tc.name); got != tc.want {
			t.Errorf("Key(%q, %q) = %q, want %q", tc.id, tc.name, got, tc.want)
		}
	}
}

// An id-keyed ignore survives a rename, and a name-keyed one still catches
// the same viewer once their platform reports an id.
func TestIgnoredMatchesByIDOrName(t *testing.T) {
	l := New(nil, "youtube")
	l.entries["123"] = Entry{UserKey: "123"}
	l.entries["name:bob"] = Entry{UserKey: "name:bob"}

	for _, tc := range []struct {
		id, name string
		want     bool
	}{
		{"123", "renamed", true},
		{"999", "Bob", true},
		{"", "BOB", true},
		{"999", "carol", false},
		{"", "", false},
	} {
		if got := l.Ignored(tc.id, tc.name); got != tc.want {
			t.Errorf("Ignored(%q, %q) = %v, want %v", tc.id, tc.name, got, tc.want)
		}
	}
}

func TestExpiredIgnoreLapses(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Second), now.Add(time.Minute)
	l := New(nil, "twitch")
	l.now = func() time.Time { return now }
	l.entries["1"] = Entry{UserKey: "1", ExpiresAt: &past}
	l.entries["2"] = Entry{UserKey: "2", ExpiresAt: &future}

	if l.Ignored("1", "") {
		t.Error("an ignore past its expiry still applies")
	}
	if !l.Ignored("2", "") {
		t.Error("an unexpired ignore doesn't apply")
	}
	if got := l.Entries(); len(got) != 1 || got[0].UserKey != "2" {
		t.Errorf("Entries() = %+v, want only the unexpired one", got)
	}
}

// The round trip through chat_ignores: what Add writes, a fresh List loads,
// scoped to its own platform; Remove lifts it in both places.
func TestAddLoadRemoveRoundTrips(t *testing.T) {
	db := testdb.New(t)
	ctx := t.Context()
	yt := New(db, "youtube")
	if _, err := yt.Add(ctx, "UC1", "Spammer", " flood ", 0); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := yt.Add(ctx, "", "Brief", "", time.Hour); err != nil {
		t.Fatalf("Add with expiry: %v", err)
	}

	fresh := New(db, "youtube")
	if err := fresh.Load(ctx); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !fresh.Ignored("UC1", "") || !fresh.Ignored("", "brief") {
		t.Errorf("Load missed a row: %+v", fresh.Entries())
	}
	if e := fresh.Entries(); len(e) != 2 || fresh.entries["UC1"].Reason != "flood" {
		t.Errorf("Entries() = %+v, want two, reason trimmed", e)
	}
	other := New(db, "twitch")
	if err := other.Load(ctx); err != nil {
		t.Fatalf("Load twitch: %v", err)
	}
	if other.Ignored("UC1", "Spammer") {
		t.Error("a youtube ignore leaked onto twitch")
	}

	if err := yt.Remove(ctx, "UC1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if yt.Ignored("UC1", "") {
		t.Error("Remove left the ignore in memory")
	}
	if err := fresh.Load(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if fresh.Ignored("UC1", "") {
		t.Error("Remove left the row in the table")
	}
}
