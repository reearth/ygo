package websocket

import (
	"context"
	"sync"
	"sync/atomic"
)

// inFlight counts goroutines inside a section that Shutdown joins. zero is
// closed, and replaced, on each 1→0 transition so that every concurrent
// Shutdown wakes; a WaitGroup would race its Add against Wait.
type inFlight struct {
	n    atomic.Int64
	mu   sync.Mutex // never taken by enter; by leave only on a 1→0 transition
	zero chan struct{}
}

// newInFlight returns a counter whose wait blocks while the count is above
// zero.
func newInFlight() inFlight { return inFlight{zero: make(chan struct{})} }

func (f *inFlight) enter() { f.n.Add(1) }

// leave balances enter and releases every waiter when this was the last
// goroutine in flight.
func (f *inFlight) leave() {
	if f.n.Add(-1) != 0 {
		return
	}
	f.mu.Lock()
	ch := f.zero
	if ch == nil {
		f.mu.Unlock()
		return
	}
	f.zero = make(chan struct{})
	f.mu.Unlock()
	close(ch)
}

// wait blocks until the count is zero or ctx expires, reading the latch before
// the counter so that no 1→0 transition between the two is missed.
func (f *inFlight) wait(ctx context.Context) {
	for {
		f.mu.Lock()
		ch := f.zero
		f.mu.Unlock()
		if ch == nil || f.n.Load() == 0 {
			return
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
	}
}
