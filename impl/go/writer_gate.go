package jed

import (
	"sync"
	"time"
)

// writerGate is a zero-value-ready mutex with a cancelable, bounded wait.
// Uncontended calls allocate nothing; contended callers share a notification
// channel. A canceled or timed-out waiter leaves no goroutine behind that could
// later acquire the gate.
type writerGate struct {
	mu      sync.Mutex
	held    bool
	changed chan struct{}
}

func (g *writerGate) Lock() { _ = g.lock(nil, 0) }

// lock takes the gate. The wait ends early when done closes, and after
// timeoutMs milliseconds (0: no deadline) it fails with 55P03 (locking.md §7.1).
func (g *writerGate) lock(done <-chan struct{}, timeoutMs uint64) error {
	var expired <-chan time.Time
	for {
		g.mu.Lock()
		if err := doneErr(done); err != nil {
			g.mu.Unlock()
			return err
		}
		if !g.held {
			g.held = true
			g.mu.Unlock()
			return nil
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		if timeoutMs > 0 && expired == nil {
			timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
			defer timer.Stop()
			expired = timer.C
		}
		select {
		case <-done:
			return doneErr(done)
		case <-expired:
			return newError(LockNotAvailable, "could not obtain the database writer lock")
		case <-changed:
		}
	}
}

func (g *writerGate) TryLock() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return false
	}
	g.held = true
	return true
}

func (g *writerGate) Unlock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.held {
		panic("jed: unlock of unlocked writer gate")
	}
	g.held = false
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}
