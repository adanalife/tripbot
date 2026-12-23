package weather

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// serveElevation points elevationURL at an httptest server answering every
// request with status and body. Rebinding a package var, so not safe for
// t.Parallel.
func serveElevation(t *testing.T, status int, body string) *string {
	t.Helper()
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	orig := elevationURL
	elevationURL = srv.URL
	t.Cleanup(func() { elevationURL = orig })
	return &query
}

func TestElevation_ReadsTheFirstSample(t *testing.T) {
	query := serveElevation(t, http.StatusOK, `{"elevation":[1599.0]}`)

	got, err := Archive{}.Elevation(context.Background(), 39.7392, -104.9903)
	if err != nil {
		t.Fatalf("Elevation: %v", err)
	}
	if got != 1599 {
		t.Errorf("got %v m, want 1599", got)
	}
	if want := "latitude=39.7392&longitude=-104.9903"; *query != want {
		t.Errorf("asked %q, want %q", *query, want)
	}
}

func TestElevation_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"bad status":     {http.StatusBadGateway, ``},
		"empty samples":  {http.StatusOK, `{"elevation":[]}`},
		"malformed JSON": {http.StatusOK, `{`},
	} {
		t.Run(name, func(t *testing.T) {
			serveElevation(t, tc.status, tc.body)
			if got, err := (Archive{}).Elevation(context.Background(), 39.5, -105.0); err == nil {
				t.Errorf("expected an error, got %v m", got)
			}
		})
	}
}
