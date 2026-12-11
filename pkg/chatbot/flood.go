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

// channelBudget is how many non-mod commands the budget switch admits per
// channelBudgetWindow on one platform instance.
// shortcut: fixed threshold, make it a runtime setting when one proves wrong
const (
	channelBudget       = 30
	channelBudgetWindow = time.Minute
)

// floodGuard is the state behind the rate-limiting emergency switches. It
// lives on the App, so each platform instance limits its own chat.
type floodGuard struct {
	mu sync.Mutex
	// lastCmd is when each viewer last got a command through. Entries older
	// than userCooldown are swept at most once per cooldown, which bounds the
	// map by the viewers active in the last two windows.
	lastCmd   map[string]time.Time
	lastSweep time.Time
	// admitted holds when each command inside the current budget window was
	// admitted, oldest first; never more than channelBudget entries.
	admitted []time.Time
}

// admitCommand reports whether a non-mod's command may run under the
// emergency switches that are on. A refused command is dropped silently.
func (a *App) admitCommand(ctx context.Context, username string, now time.Time) bool {
	if a.emergency(ctx, userCooldownFlagKey) && !a.flood.cooledDown(username, now) {
		return false
	}
	if a.emergency(ctx, commandBudgetFlagKey) && !a.flood.withinBudget(now) {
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

// withinBudget stamps now and reports true while fewer than channelBudget
// commands were admitted in the last channelBudgetWindow.
func (f *floodGuard) withinBudget(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := 0
	for i < len(f.admitted) && now.Sub(f.admitted[i]) >= channelBudgetWindow {
		i++
	}
	f.admitted = f.admitted[i:]
	if len(f.admitted) >= channelBudget {
		return false
	}
	f.admitted = append(f.admitted, now)
	return true
}
