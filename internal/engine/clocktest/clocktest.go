// Package clocktest provides a fake engine.Clock for tests.
package clocktest

import (
	"sync"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
)

// Clock is an engine.Clock for tests. Its wall time and its elapsed
// time move together with Advance; Suspend moves only the wall time (a
// machine asleep, whose timers do not run) and Set steps the wall time (a
// clock change). Timers fire on elapsed time only, as real ones do.
type Clock struct {
	mu     sync.Mutex
	wall   time.Time
	mono   time.Duration
	timers []*fakeTimer
}

type fakeTimer struct {
	clock *Clock
	c     chan time.Time
	at    time.Duration
}

// New returns a clock whose wall time is now.
func New(now time.Time) *Clock { return &Clock{wall: now} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *Clock) NewTimer(d time.Duration) engine.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, c: make(chan time.Time, 1), at: c.mono + d}
	if d <= 0 {
		t.c <- c.wall
		return t
	}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }

func (t *fakeTimer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, x := range c.timers {
		if x == t {
			c.timers = append(c.timers[:i], c.timers[i+1:]...)
			return true
		}
	}
	return false
}

// Advance moves wall and elapsed time by d and fires the timers due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
	c.mono += d
	kept := c.timers[:0]
	for _, t := range c.timers {
		if t.at <= c.mono {
			t.c <- c.wall
			continue
		}
		kept = append(kept, t)
	}
	c.timers = kept
}

// AdvanceToNext advances to the earliest armed timer and fires it; it
// reports false when no timer is armed.
func (c *Clock) AdvanceToNext() bool {
	c.mu.Lock()
	if len(c.timers) == 0 {
		c.mu.Unlock()
		return false
	}
	next := c.timers[0].at
	for _, t := range c.timers {
		next = min(next, t.at)
	}
	d := next - c.mono
	c.mu.Unlock()
	c.Advance(d)
	return true
}

// Suspend moves the wall time by d without running timers.
func (c *Clock) Suspend(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
}

// Set steps the wall time to t without running timers.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = t
}

// Armed is the number of timers waiting to fire, and the longest of them
// from now in elapsed time.
func (c *Clock) Armed() (int, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var longest time.Duration
	for _, t := range c.timers {
		longest = max(longest, t.at-c.mono)
	}
	return len(c.timers), longest
}

// FastForward advances to each armed timer as soon as one is armed, until
// stop is closed: waits of hours pass in moments. It returns when stop is
// closed.
func (c *Clock) FastForward(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		if !c.AdvanceToNext() {
			time.Sleep(100 * time.Microsecond)
		}
	}
}
