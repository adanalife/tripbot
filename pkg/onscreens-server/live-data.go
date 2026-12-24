package onscreensServer

import (
	"sync"
	"time"

	rot "github.com/adanalife/tripbot/pkg/rotator"
)

// locationDataTTL bounds how long received clip data stays eligible for the
// rotators. tripbot republishes on a ~60s timer, so a value older than this means
// tripbot stopped publishing (the bot crashed, NATS is down) — every $variable
// then reads as unset, and the lines using them drop out of the rotation rather
// than describing footage that has since moved on.
const locationDataTTL = 5 * time.Minute

// liveLocation caches the most recent clip data pushed from tripbot over
// location.update. The rotators resolve their $variables from it. Package scope
// because the rotator loops are package-level; access is mutex-guarded.
var liveLocation = &locationStore{}

type locationStore struct {
	mu        sync.RWMutex
	vars      rot.Vars
	updatedAt time.Time
}

// set caches the latest clip data with the time it arrived.
func (s *locationStore) set(vars rot.Vars, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vars, s.updatedAt = vars, now
}

// snapshot returns the cached variables when they're still fresh (within
// locationDataTTL of now), or nil when there's nothing recent — which resolves
// every $variable to unset.
func (s *locationStore) snapshot(now time.Time) rot.Vars {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.updatedAt.IsZero() || now.Sub(s.updatedAt) > locationDataTTL {
		return nil
	}
	return s.vars
}

// liveVars caches the named values pushed over rotator.var — the $variables
// that describe something other than the playing clip. Each carries its own
// expiry, because each producer knows how fast its answer goes stale.
var liveVars = &varStore{}

type varStore struct {
	mu   sync.Mutex
	vals map[string]timedValue
}

type timedValue struct {
	value   string
	expires time.Time
}

// set caches value under name until now+ttl. An empty value or a ttl that isn't
// positive drops the name instead: there is nothing to show, or no time to show
// it for.
func (s *varStore) set(name, value string, ttl time.Duration, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value == "" || ttl <= 0 {
		delete(s.vals, name)
		return
	}
	if s.vals == nil {
		s.vals = map[string]timedValue{}
	}
	s.vals[name] = timedValue{value, now.Add(ttl)}
}

// rotatorVars is everything a rotator line can substitute right now: the fresh
// clip data plus every named value that hasn't expired. A copy, so the caller
// can't reach either store.
func rotatorVars(now time.Time) rot.Vars {
	out := rot.Vars{}
	for k, v := range liveLocation.snapshot(now) {
		out[k] = v
	}
	liveVars.mu.Lock()
	defer liveVars.mu.Unlock()
	for name, tv := range liveVars.vals {
		if now.Before(tv.expires) {
			out[name] = tv.value
		}
	}
	return out
}
