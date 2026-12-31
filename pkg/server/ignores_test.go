package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/ignorelist"
	"github.com/gorilla/mux"
)

// fakeIgnores is an IgnoreStore seam recording what the handlers asked for.
type fakeIgnores struct {
	adds    []string
	removes []string
	d       time.Duration
}

func (f *fakeIgnores) Entries() []ignorelist.Entry {
	return []ignorelist.Entry{{UserKey: "UC1", Username: "Spammer"}}
}

func (f *fakeIgnores) Add(_ context.Context, userID, username, _ string, d time.Duration) (ignorelist.Entry, error) {
	f.adds = append(f.adds, ignorelist.Key(userID, username))
	f.d = d
	return ignorelist.Entry{UserKey: ignorelist.Key(userID, username), Username: username}, nil
}

func (f *fakeIgnores) Remove(_ context.Context, key string) error {
	f.removes = append(f.removes, key)
	return nil
}

func ignoresRouter(s *Server) *mux.Router {
	r := mux.NewRouter()
	r.Handle("/api/chat/ignores", http.HandlerFunc(s.ignoresHandler)).Methods("GET")
	r.Handle("/api/chat/ignores", http.HandlerFunc(s.ignoreAddHandler)).Methods("POST")
	r.Handle("/api/chat/ignores/{user_key:.+}", http.HandlerFunc(s.ignoreRemoveHandler)).Methods("DELETE")
	return r
}

func serveIgnores(s *Server, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	ignoresRouter(s).ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestIgnoresHandlers_UnavailableBeforeTheListLoads(t *testing.T) {
	s := New(testConf)
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		if rec := serveIgnores(s, m, "/api/chat/ignores", `{}`); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d, want 503", m, rec.Code)
		}
	}
}

func TestIgnoresHandlers_ListAddRemove(t *testing.T) {
	f := &fakeIgnores{}
	s := New(testConf)
	s.SetIgnores(f)

	if rec := serveIgnores(s, http.MethodGet, "/api/chat/ignores", ""); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"user_key":"UC1"`) {
		t.Errorf("GET = %d %s", rec.Code, rec.Body)
	}
	rec := serveIgnores(s, http.MethodPost, "/api/chat/ignores",
		`{"username":"Bob","reason":"flood","duration_s":600}`)
	if rec.Code != 200 || len(f.adds) != 1 || f.adds[0] != "name:bob" || f.d != 10*time.Minute {
		t.Errorf("POST = %d %s, adds=%v d=%v", rec.Code, rec.Body, f.adds, f.d)
	}
	if rec := serveIgnores(s, http.MethodDelete, "/api/chat/ignores/name:bob", ""); rec.Code != 200 ||
		len(f.removes) != 1 || f.removes[0] != "name:bob" {
		t.Errorf("DELETE = %d, removes=%v", rec.Code, f.removes)
	}
	// a display name with a slash in it, escaped the way the console sends it
	if rec := serveIgnores(s, http.MethodDelete, "/api/chat/ignores/name%3Aa%2Fb", ""); rec.Code != 200 ||
		len(f.removes) != 2 || f.removes[1] != "name:a/b" {
		t.Errorf("DELETE of a key with a slash = %d, removes=%v", rec.Code, f.removes)
	}
}

func TestIgnoreAddHandler_RefusesABodyWithNoOneOrADurationOutOfRange(t *testing.T) {
	f := &fakeIgnores{}
	s := New(testConf)
	s.SetIgnores(f)
	for _, body := range []string{`{}`, `{"username":"  "}`, `{"user_id":"1","duration_s":-5}`, `{"user_id":"1","duration_s":31536001}`, `{"user_id":"1","duration_s":9300000000}`, `nope`} {
		if rec := serveIgnores(s, http.MethodPost, "/api/chat/ignores", body); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", body, rec.Code)
		}
	}
	if len(f.adds) != 0 {
		t.Errorf("a refused body still wrote: %v", f.adds)
	}
}

// failingIgnores is an IgnoreStore whose writes fail, as when postgres is down.
type failingIgnores struct{ fakeIgnores }

func (failingIgnores) Add(context.Context, string, string, string, time.Duration) (ignorelist.Entry, error) {
	return ignorelist.Entry{}, errors.New("db down")
}

func (failingIgnores) Remove(context.Context, string) error { return errors.New("db down") }

// A write the store refused must not answer ok: the console would show a
// viewer as ignored (or lifted) while the bot goes on as before.
func TestIgnoresHandlers_AFailedWriteIsA500(t *testing.T) {
	s := New(testConf)
	s.SetIgnores(&failingIgnores{})
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/chat/ignores", `{"username":"Bob"}`},
		{http.MethodDelete, "/api/chat/ignores/name:bob", ""},
	} {
		rec := serveIgnores(s, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Errorf("%s = %d %s, want a 500 with no ok", tc.method, rec.Code, rec.Body)
		}
	}
}
