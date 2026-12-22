package engine

import "time"

// Clock is the engine's source of time: every time the engine
// stamps on a record and every wait it schedules for a run comes from it,
// so tests can move time without sleeping.
//
// What is neither recorded nor a wait of the run reads the operating
// system's time, not the clock: a duration measured for the log, which
// needs the monotonic reading RealClock strips; the retry of a run lock
// another process holds for an instant (package rundir); and the
// notifier's pacing (package notify), which waits for the journal. A test
// clock that stands still must stop none of them.
type Clock interface {
	// Now returns the current wall-clock time.
	Now() time.Time
	// NewTimer returns a timer that fires once d has passed; d <= 0 fires
	// at once.
	NewTimer(d time.Duration) Timer
}

// Timer is a single-shot timer of a Clock.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// RealClock is the operating system's clock. Now carries no monotonic
// reading, so not-before times compare as wall-clock times whether they
// were computed in this process or read from the store: a machine that was
// suspended, or a clock that was set, is seen at the next check.
type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now().Round(0) }

func (RealClock) NewTimer(d time.Duration) Timer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }
func (r realTimer) Stop() bool          { return r.t.Stop() }

// maxTimerWait bounds how long the coordinator sleeps before it looks at
// the wall clock again while a task waits for a retry: a timer measures
// elapsed time, which may stop while the machine sleeps or ignore a clock
// change, so a long wait is re-checked at least this often.
const maxTimerWait = time.Minute
