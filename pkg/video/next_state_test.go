package video

import (
	"context"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/database/testdb"
)

// Utah (100 s of track) → Utah (no track) → flagged Utah → stateless → Idaho:
// the flagged clip never airs, the other three do, the trackless ones at three
// minutes each.
func TestNextState_SumsTheClipsBeforeTheLine(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()

	chain := []Video{
		{Slug: "2018_0514_224801_001", State: "Utah"},
		{Slug: "2018_0514_224801_002", State: "Utah"},
		{Slug: "2018_0514_224801_003", State: "Utah", Flagged: true},
		{Slug: "2018_0514_224801_004"},
		{Slug: "2018_0514_224801_005", State: "Idaho"},
		{Slug: "2018_0514_224801_006", State: "Montana"},
	}
	for i := range chain {
		chain[i] = insertVideo(t, db, chain[i])
	}
	for i := 0; i < len(chain)-1; i++ {
		if err := chain[i].SetNextVid(ctx, chain[i+1]); err != nil {
			t.Fatalf("link the chain: %v", err)
		}
	}
	if err := db.Exec(`INSERT INTO video_coords (video_id, ts_sec, source_ts_sec, lat, lng, source)
		VALUES (?, 100, 100, 40, -110, 'ocr')`, chain[0].ID).Error; err != nil {
		t.Fatalf("insert coord: %v", err)
	}

	state, until, ok := chain[0].NextState(ctx)
	if !ok || state != "Idaho" || until != 460*time.Second {
		t.Errorf("NextState = %q in %v, %v; want Idaho in 7m40s", state, until, ok)
	}

	// The last clip has nothing after it, so there is no line ahead.
	if state, _, ok := chain[5].NextState(ctx); ok {
		t.Errorf("end of the chain answered %q, want no next state", state)
	}
}
