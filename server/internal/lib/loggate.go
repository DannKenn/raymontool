package lib

import (
	"math"
	"sync"
	"time"
)

// maxGateKeys bounds the memory of one LogGate.
//
// note: once that many keys are held, unknown keys are refused.
// why: some keys (disk IDs) come from agents.
const maxGateKeys = 1024

// LogGate decides whether a repeating condition is worth another log line, so
// that a loop or a per-request path reports it once instead of flooding.
//
// note: it only decides; the caller logs, with its own logger and fields. The
// zero value is ready to use and safe for concurrent use.
// why: the callers log through different loggers with different fields.
type LogGate struct {
	// note: mu guards last; held only for the map access, never while logging.
	mu   sync.Mutex
	last map[string]time.Time // by key: when it was last let through
}

// First reports whether key was not let through since it was last cleared.
func (g *LogGate) First(key string) bool { return g.Every(key, math.MaxInt64) }

// Every reports whether key was not let through within the last interval.
func (g *LogGate) Every(key string, interval time.Duration) bool {
	now := time.Now()
	g.mu.Lock()
	// note: the only defer; releases mu.
	defer g.mu.Unlock()
	last, seen := g.last[key]
	if seen && now.Sub(last) < interval || !seen && len(g.last) >= maxGateKeys {
		return false
	}
	if g.last == nil {
		g.last = map[string]time.Time{}
	}
	g.last[key] = now
	return true
}

// Failed reports whether err is a new failure of key: First for a non-nil err,
// while a nil err clears key so that the next failure is reported again.
func (g *LogGate) Failed(key string, err error) bool {
	if err == nil {
		g.Clear(key)
		return false
	}
	return g.First(key)
}

// Clear forgets key: the condition is over.
func (g *LogGate) Clear(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.last, key)
}
