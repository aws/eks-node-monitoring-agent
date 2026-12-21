// Package captureguard limits a resource to one capture at a time, shared
// across capture types that must not run concurrently.
package captureguard

import (
	"sync/atomic"
	"time"
)

// Guard allows only one caller at a time to hold it. The zero value is ready
// to use.
//
// Release must be called only by whoever actually won TryAcquire, and only
// after the guarded work has genuinely finished, even if the caller that was
// waiting on that work gave up first (for example on a timeout) and is not
// the one calling Release. Releasing early lets a second caller start while
// the first is still running, which is exactly what the guard exists to
// prevent.
//
// A Guard is safe for concurrent use.
type Guard struct {
	// One pointer, so a reader never sees one holder's name with another's start time.
	hold atomic.Pointer[Hold]
}

// Hold describes who holds a Guard and since when.
type Hold struct {
	Holder string
	Since  time.Time
}

// HeldFor is how long the hold has lasted so far.
func (h Hold) HeldFor() time.Duration {
	return time.Since(h.Since)
}

// TryAcquire reports whether holder claimed the guard. Only the winner
// should proceed; it must call Release when done.
func (g *Guard) TryAcquire(holder string) bool {
	return g.hold.CompareAndSwap(nil, &Hold{Holder: holder, Since: time.Now()})
}

// Release frees the guard for the next TryAcquire.
func (g *Guard) Release() {
	g.hold.Store(nil)
}

// Current returns the current hold, and false if the guard is free.
func (g *Guard) Current() (Hold, bool) {
	h := g.hold.Load()
	if h == nil {
		return Hold{}, false
	}
	return *h, true
}
