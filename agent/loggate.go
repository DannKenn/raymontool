package main

import "sync"

// logGate lets a lasting failure be logged once instead of on every round.
//
// note: it only decides; the caller logs. The zero value is ready to use and
// safe for concurrent use. Keys name things of this machine, so they need no
// bound.
// why: smartctl rounds and reports repeat every 30 seconds.
type logGate struct {
	// note: mu guards seen; held only for the map access, never while logging.
	mu   sync.Mutex
	seen map[string]bool
}

// first reports whether key was not seen since it was last cleared.
func (g *logGate) first(key string) bool {
	g.mu.Lock()
	// note: the only defer; releases mu.
	defer g.mu.Unlock()
	if g.seen[key] {
		return false
	}
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	g.seen[key] = true
	return true
}

// failed reports whether err is a new failure of key: first for a non-nil err,
// while a nil err clears key so that the next failure is reported again.
func (g *logGate) failed(key string, err error) bool {
	if err == nil {
		g.clear(key)
		return false
	}
	return g.first(key)
}

// clear forgets key: the condition is over.
func (g *logGate) clear(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.seen, key)
}
