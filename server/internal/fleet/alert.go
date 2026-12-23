package fleet

import (
	"context"
	"sync"

	"raymontool/internal/ingest"
	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// alerter checks the SMART failure alert of remote disks, and delivers it, off
// the request path: a slow webhook must delay neither an agent's answer nor the
// removal of a system.
//
// note: at most one goroutine, owned by the alerter. It is started by add when
// there is work, exits when the queue is empty or ctx is cancelled, and is
// awaited by close. The queue is a set of disk IDs, so it never holds more
// entries than there are disks.
// why: one goroutine also means no two checks of a disk run at once, so a
// failure is delivered once, and a recovery that arrives during a delivery is
// applied after it.
type alerter struct {
	db *store.DB
	// note: ctx is cancelled by close; that aborts the delivery in flight.
	// why: shutdown must not wait out a hung receiver.
	ctx    context.Context
	cancel context.CancelFunc
	// note: Add only happens under mu while ctx is live, so it cannot race the
	// Wait in close.
	wg sync.WaitGroup

	// note: mu protects queued and running; held only for field access, never
	// during a delivery.
	mu      sync.Mutex
	queued  map[string]bool
	running bool
}

func newAlerter(db *store.DB) *alerter {
	ctx, cancel := context.WithCancel(context.Background())
	return &alerter{db: db, ctx: ctx, cancel: cancel, queued: map[string]bool{}}
}

// add queues disks for a check; after close it does nothing.
func (a *alerter) add(diskIDs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return
	}
	for _, id := range diskIDs {
		a.queued[id] = true
	}
	if !a.running && len(a.queued) > 0 {
		a.running = true
		a.wg.Go(a.drain)
	}
}

// next takes a queued disk; false ends the goroutine.
func (a *alerter) next() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() == nil {
		for id := range a.queued {
			delete(a.queued, id)
			return id, true
		}
	}
	a.running = false
	return "", false
}

func (a *alerter) drain() {
	for id, ok := a.next(); ok; id, ok = a.next() {
		if err := ingest.Alert(a.ctx, a.db, id); err != nil {
			lib.ReportError(a.ctx, "fleet: smart alert", err)
		}
	}
}

// close cancels and waits for the goroutine.
func (a *alerter) close() {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	// note: outside mu.
	// why: the goroutine takes mu in next before it exits.
	a.wg.Wait()
}
