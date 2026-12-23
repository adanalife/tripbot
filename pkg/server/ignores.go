package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/ignorelist"
	"github.com/gorilla/mux"
)

// IgnoreStore is the bot's ignore list as the console edits it; the production
// value is the same ignorelist.List the chatbot checks each message against.
type IgnoreStore interface {
	Entries() []ignorelist.Entry
	Add(ctx context.Context, userID, username, reason string, d time.Duration) (ignorelist.Entry, error)
	Remove(ctx context.Context, userKey string) error
}

// SetIgnores installs the ignore list. Called once the DB is reachable, after
// Start, so it takes lateMu; until then the endpoints answer 503.
func (s *Server) SetIgnores(st IgnoreStore) {
	s.lateMu.Lock()
	defer s.lateMu.Unlock()
	s.ignores = st
}

func (s *Server) ignoreStore() IgnoreStore {
	s.lateMu.RLock()
	defer s.lateMu.RUnlock()
	return s.ignores
}

// ignoresHandler serves GET /api/chat/ignores: this instance's platform's live
// ignore list, newest first.
func (s *Server) ignoresHandler(w http.ResponseWriter, r *http.Request) {
	st := s.ignoreStore()
	if st == nil {
		http.Error(w, "ignore list unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": true, "platform": s.cfg.Platform, "ignores": st.Entries(),
	})
}

// ignoreAddHandler serves POST /api/chat/ignores with {"user_id", "username",
// "reason", "duration_s"}: ignore a viewer on this instance's platform, for
// duration_s seconds or, at 0, until lifted. Needs a user id or a username.
func (s *Server) ignoreAddHandler(w http.ResponseWriter, r *http.Request) {
	st := s.ignoreStore()
	if st == nil {
		http.Error(w, "ignore list unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		UserID    string `json:"user_id"`
		Username  string `json:"username"`
		Reason    string `json:"reason"`
		DurationS int64  `json:"duration_s"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		ignorelist.Key(body.UserID, body.Username) == "" || body.DurationS < 0 || body.DurationS > maxIgnoreS {
		http.Error(w, `body must name a user_id or username, with 0 <= duration_s <= one year`, http.StatusBadRequest)
		return
	}
	e, err := st.Add(r.Context(), body.UserID, body.Username, body.Reason,
		time.Duration(body.DurationS)*time.Second)
	if err != nil {
		slog.ErrorContext(r.Context(), "chat ignore write failed", "err", err, "username", body.Username)
		http.Error(w, "couldn't save the ignore", http.StatusInternalServerError)
		return
	}
	slog.InfoContext(r.Context(), "chat ignore added via console",
		"username", e.Username, "user_key", e.UserKey, "duration_s", body.DurationS)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "platform": s.cfg.Platform, "ignore": e})
}

// maxIgnoreS bounds a timed ignore at a year, well short of where
// duration_s * time.Second overflows into a negative time.Duration.
const maxIgnoreS = 365 * 24 * 60 * 60

// ignoreRemoveHandler serves DELETE /api/chat/ignores/{user_key}: lift an
// ignore. Lifting one that isn't there still answers ok.
func (s *Server) ignoreRemoveHandler(w http.ResponseWriter, r *http.Request) {
	st := s.ignoreStore()
	if st == nil {
		http.Error(w, "ignore list unavailable", http.StatusServiceUnavailable)
		return
	}
	key := strings.TrimSpace(mux.Vars(r)["user_key"])
	if err := st.Remove(r.Context(), key); err != nil {
		slog.ErrorContext(r.Context(), "chat ignore delete failed", "err", err, "user_key", key)
		http.Error(w, "couldn't lift the ignore", http.StatusInternalServerError)
		return
	}
	slog.InfoContext(r.Context(), "chat ignore lifted via console", "user_key", key)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "platform": s.cfg.Platform, "user_key": key})
}
