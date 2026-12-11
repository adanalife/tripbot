package chatbot

import (
	"context"
	"sync"
	"time"
)

// userCooldown is the gap the user-cooldown switch enforces between one
// viewer's commands.
// shortcut: fixed threshold, make it a runtime setting when one proves wrong
const userCooldown = 10 * time.Second

// floodGuard is the state behind the rate-limiting emergency switches. It
// lives on the App, so each platform instance limits its own chat.
type floodGuard struct {
	mu sync.Mutex
	// lastCmd is when each viewer last got a command through. Entries older
	// than userCooldown are swept at most once per cooldown, which bounds the
	// map by the viewers active in the last two windows.
	lastCmd   map[string]time.Time
	lastSweep time.Time
}

// admitCommand reports whether a non-mod's command may run under the
// emergency switches that are on. A refused command is dropped silently.
func (a *App) admitCommand(ctx context.Context, username string, now time.Time) bool {
	if a.emergency(ctx, userCooldownFlagKey) && !a.flood.cooledDown(username, now) {
		return false
	}
	return true
}

// cooledDown stamps username and reports true when their last admitted
// command is at least userCooldown old.
func (f *floodGuard) cooledDown(username string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now.Sub(f.lastSweep) >= userCooldown {
		for u, t := range f.lastCmd {
			if now.Sub(t) >= userCooldown {
				delete(f.lastCmd, u)
			}
		}
		f.lastSweep = now
	}
	if last, ok := f.lastCmd[username]; ok && now.Sub(last) < userCooldown {
		return false
	}
	if f.lastCmd == nil {
		f.lastCmd = map[string]time.Time{}
	}
	f.lastCmd[username] = now
	return true
}
