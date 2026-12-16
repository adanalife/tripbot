package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adanalife/tripbot/pkg/database/testdb"
)

// A revert whose delete failed must not answer ok with zero removed: that
// reads on the console's user card as "this viewer had no marks".
func TestRevertReports_AFailedDeleteIsA500(t *testing.T) {
	testdb.New(t)
	dead, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/footage/reports/revert",
		strings.NewReader(`{"username":"ada","platform":"twitch"}`)).WithContext(dead)
	rec := httptest.NewRecorder()
	revertReportsHandler(rec, req)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Errorf("revert on a dead connection = %d %s, want a 500 with no ok", rec.Code, rec.Body)
	}
}
