package video

import (
	"testing"

	"github.com/adanalife/tripbot/pkg/database/testdb"
)

// The console's own marks carry an empty username and platform, so an empty
// username must match nothing rather than every mark the console ever set.
func TestRemoveViewerMarks_AnEmptyUsernameTakesNothing(t *testing.T) {
	db := testdb.New(t)
	for _, q := range []string{
		`INSERT INTO videos (id, slug, corpus) VALUES (5, '2018_0514_224801_012', 's1')`,
		`INSERT INTO video_moments (video_id, kind, source_ts_sec, note, username, platform) VALUES
		 (5, 'star', 1, '', '', ''), (5, 'trim', 2, '', 'ada', 'twitch')`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	n, err := RemoveViewerMarks(t.Context(), "", "")
	if err != nil || n != 0 {
		t.Fatalf("RemoveViewerMarks with no username = %d, %v, want 0, nil", n, err)
	}
	var left int64
	if err := db.Raw(`SELECT count(*) FROM video_moments`).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 2 {
		t.Errorf("%d marks left, want both", left)
	}
}
