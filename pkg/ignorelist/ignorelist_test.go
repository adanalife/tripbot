package ignorelist

import (
	"context"
	"errors"
	"slices"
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

// The console's ignore action has to bite on the list the chatbot is already
// holding: the bot loads the table once at boot.
func TestAddAppliesWithoutAReload(t *testing.T) {
	l := New(testdb.New(t), "youtube")
	if _, err := l.Add(t.Context(), "UC1", "Spammer", "", 0); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if !l.Ignored("UC1", "") {
		t.Error("an added ignore doesn't apply until the next Load")
	}
}

// Re-adding a viewer replaces the reason and the expiry in both directions:
// a timed ignore made permanent, and a permanent one given an end.
func TestReAddReplacesReasonAndExpiry(t *testing.T) {
	db := testdb.New(t)
	ctx := t.Context()
	l := New(db, "youtube")
	reload := func() *List {
		t.Helper()
		fresh := New(db, "youtube")
		if err := fresh.Load(ctx); err != nil {
			t.Fatalf("Load: %v", err)
		}
		return fresh
	}

	if _, err := l.Add(ctx, "UC1", "Spammer", "first", time.Hour); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := l.Add(ctx, "UC1", "Spammer", "second", 0); err != nil {
		t.Fatalf("re-Add: %v", err)
	}
	if e := reload().Entries(); len(e) != 1 || e[0].Reason != "second" || e[0].ExpiresAt != nil {
		t.Errorf("after making it permanent: %+v, want one row, reason second, no expiry", e)
	}

	if _, err := l.Add(ctx, "UC1", "Spammer", "third", time.Hour); err != nil {
		t.Fatalf("re-Add: %v", err)
	}
	if e := reload().Entries(); len(e) != 1 || e[0].Reason != "third" || e[0].ExpiresAt == nil {
		t.Errorf("after giving it an end: %+v, want one row, reason third, an expiry", e)
	}
}

// The same key can be ignored on two platforms; lifting one leaves the other.
func TestRemoveIsScopedToItsPlatform(t *testing.T) {
	db := testdb.New(t)
	ctx := t.Context()
	yt, tw := New(db, "youtube"), New(db, "twitch")
	for _, l := range []*List{yt, tw} {
		if _, err := l.Add(ctx, "", "Spammer", "", 0); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	if err := yt.Remove(ctx, "name:spammer"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	fresh := New(db, "twitch")
	if err := fresh.Load(ctx); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !fresh.Ignored("", "Spammer") {
		t.Error("lifting the youtube ignore deleted the twitch row")
	}
}

func TestAddRefusesAViewerWithNoIDOrName(t *testing.T) {
	db := testdb.New(t)
	l := New(db, "youtube")
	if _, err := l.Add(t.Context(), " ", " ", "flood", 0); err == nil {
		t.Error("Add with no id and no name returned nil, want an error")
	}
	var rows int64
	if err := db.Model(&Entry{}).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 0 || len(l.Entries()) != 0 {
		t.Errorf("a refused Add still wrote: %d rows, %+v in memory", rows, l.Entries())
	}
}

// A write that fails leaves the in-memory list as it was, so the bot and the
// table can't disagree about who is ignored.
func TestAFailedWriteLeavesTheListAsItWas(t *testing.T) {
	l := New(testdb.New(t), "youtube")
	if _, err := l.Add(t.Context(), "UC1", "Spammer", "", 0); err != nil {
		t.Fatalf("Add: %v", err)
	}
	dead, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := l.Add(dead, "UC2", "Other", "", 0); err == nil {
		t.Error("Add on a dead context returned nil, want the write error")
	}
	if l.Ignored("UC2", "") {
		t.Error("an Add whose write failed still ignores the viewer")
	}
	if err := l.Remove(dead, "UC1"); err == nil {
		t.Error("Remove on a dead context returned nil, want the write error")
	}
	if !l.Ignored("UC1", "") {
		t.Error("a Remove whose write failed still lifted the ignore")
	}
	if err := l.Load(dead); err == nil {
		t.Error("Load on a dead context returned nil, want the read error")
	}
	if !l.Ignored("UC1", "") {
		t.Error("a Load that failed emptied the list")
	}
}

func TestEntriesAreNewestFirst(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	l := New(nil, "twitch")
	l.now = func() time.Time { return now }
	for i, k := range []string{"b", "c", "a"} {
		l.entries[k] = Entry{UserKey: k, CreatedAt: now.Add(time.Duration(i) * time.Minute)}
	}
	var got []string
	for _, e := range l.Entries() {
		got = append(got, e.UserKey)
	}
	if want := []string{"a", "c", "b"}; !slices.Equal(got, want) {
		t.Errorf("Entries() order = %v, want %v", got, want)
	}
}

// retry stops at the first load that succeeds, and at a dead context.
func TestRetryStopsOnSuccessOrADeadContext(t *testing.T) {
	calls := 0
	retry(t.Context(), time.Millisecond, func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("db down")
		}
		return nil
	})
	if calls != 3 {
		t.Errorf("load ran %d times, want 3: two failures and the success", calls)
	}

	dead, cancel := context.WithCancel(t.Context())
	cancel()
	retry(dead, time.Hour, func(context.Context) error {
		t.Error("load ran on a dead context")
		return nil
	})
}
