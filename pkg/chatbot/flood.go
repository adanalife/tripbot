package chatbot

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// userCooldown is the gap the user-cooldown switch enforces between one
// viewer's commands.
// shortcut: fixed threshold, make it a runtime setting when one proves wrong
const userCooldown = 10 * time.Second

// How many non-mod commands one platform instance admits per
// channelBudgetWindow. standingBudget always applies; it sits several times
// over the busiest minute prod has seen, so only a flood reaches it.
// channelBudget is the tighter cap the budget switch puts in its place.
// shortcut: fixed thresholds, make them runtime settings when one proves wrong
const (
	standingBudget      = 60
	channelBudget       = 30
	channelBudgetWindow = time.Minute
)

// slowDownMsg is what chat hears, once per window, when the standing budget
// starts dropping commands.
const slowDownMsg = "Whoa, that's a lot of commands at once! Give me a minute to catch up."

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
	// admitted, oldest first; never more than standingBudget entries.
	admitted []time.Time
	// lastNotice is when chat was last told the standing budget is full.
	lastNotice time.Time
}

// admitCommand reports whether a non-mod's command may run under the standing
// budget and the emergency switches that are on. A refused command is dropped
// with no reply and no event row; the standing budget alone tells chat, once
// per window, since nobody chose to turn it on.
func (a *App) admitCommand(ctx context.Context, username string, now time.Time) bool {
	if a.emergency(ctx, userCooldownFlagKey) && !a.flood.cooledDown(username, now) {
		return false
	}
	if a.emergency(ctx, commandBudgetFlagKey) {
		return a.flood.withinBudget(now, channelBudget)
	}
	if a.flood.withinBudget(now, standingBudget) {
		return true
	}
	if a.flood.noticeDue(now) {
		slog.WarnContext(ctx, "command flood: standing budget full, dropping viewer commands",
			"budget", standingBudget, "window", channelBudgetWindow)
		a.sayBackground(slowDownMsg)
	}
	return false
}

// noticeDue reports true, and stamps now, when no notice went out in the last
// channelBudgetWindow.
func (f *floodGuard) noticeDue(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.lastNotice.IsZero() && now.Sub(f.lastNotice) < channelBudgetWindow {
		return false
	}
	f.lastNotice = now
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

// withinBudget stamps now and reports true while fewer than limit commands
// were admitted in the last channelBudgetWindow.
func (f *floodGuard) withinBudget(now time.Time, limit int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := 0
	for i < len(f.admitted) && now.Sub(f.admitted[i]) >= channelBudgetWindow {
		i++
	}
	f.admitted = f.admitted[i:]
	if len(f.admitted) >= limit {
		return false
	}
	f.admitted = append(f.admitted, now)
	return true
}
