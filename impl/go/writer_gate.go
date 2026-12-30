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
	// waiting counts the callers waiting in lock. idle, when a waitIdle waits on it, is closed once the
	// gate is neither held nor awaited (validated-cow.md §4.2 rule 3).
	waiting int
	idle    chan struct{}
}

func (g *writerGate) Lock() { _ = g.lock(nil, 0) }

// lock takes the gate. The wait ends early when done closes, and after
// timeoutMs milliseconds (0: no deadline) it fails with 55P03 (locking.md §7.1).
func (g *writerGate) lock(done <-chan struct{}, timeoutMs uint64) error {
	var expired <-chan time.Time
	queued := false
	for {
		g.mu.Lock()
		if err := doneErr(done); err != nil {
			if queued {
				g.leaveLocked()
			}
			g.mu.Unlock()
			return err
		}
		if !g.held {
			g.held = true
			if queued {
				g.waiting--
			}
			g.mu.Unlock()
			return nil
		}
		if !queued {
			queued = true
			g.waiting++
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
			g.mu.Lock()
			g.leaveLocked()
			g.mu.Unlock()
			return doneErr(done)
		case <-expired:
			g.mu.Lock()
			g.leaveLocked()
			g.mu.Unlock()
			return newError(LockNotAvailable, "could not obtain the database writer lock")
		case <-changed:
		}
	}
}

// leaveLocked ends a wait that did not take the gate. Caller holds g.mu.
func (g *writerGate) leaveLocked() {
	g.waiting--
	g.notifyIdleLocked()
}

// notifyIdleLocked wakes every waitIdle if the gate is neither held nor awaited. Caller holds g.mu.
func (g *writerGate) notifyIdleLocked() {
	if !g.held && g.waiting == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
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
	g.notifyIdleLocked()
}

// busy reports whether a caller holds or awaits the gate.
func (g *writerGate) busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held || g.waiting > 0
}

// waitIdle waits until nobody holds or awaits the gate, or deadline passes, or done closes
// (validated-cow.md §4.2 rule 3). It reports whether the gate is idle.
func (g *writerGate) waitIdle(deadline time.Time, done <-chan struct{}) bool {
	for {
		g.mu.Lock()
		if !g.held && g.waiting == 0 {
			g.mu.Unlock()
			return true
		}
		if g.idle == nil {
			g.idle = make(chan struct{})
		}
		idle := g.idle
		g.mu.Unlock()
		wait := time.Until(deadline)
		if wait <= 0 {
			return false
		}
		timer := time.NewTimer(wait)
		select {
		case <-idle:
			timer.Stop()
		case <-timer.C:
			return false
		case <-done:
			timer.Stop()
			return false
		}
	}
}
