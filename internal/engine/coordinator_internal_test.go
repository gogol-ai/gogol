package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// fakeCoordStore is the store of a coordinator under test. It implements only
// what the rounds below may call; any other call panics on the nil Store,
// so a test also pins down what a round touches.
type fakeCoordStore struct {
	Store

	mu          sync.Mutex
	transitions []runmodel.Transition
	statuses    []runmodel.RunStatus
	open        []runmodel.AttemptRecord
	events      []runmodel.EventRecord
	eventReads  int
}

func (s *fakeCoordStore) Transition(_ context.Context, t runmodel.Transition) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transitions = append(s.transitions, t)
	return int64(len(s.transitions)), nil
}

func (s *fakeCoordStore) SetRunStatus(_ context.Context, _ string, status runmodel.RunStatus, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = append(s.statuses, status)
	return nil
}

func (s *fakeCoordStore) OpenAttempts(context.Context, string) ([]runmodel.AttemptRecord, error) {
	return s.open, nil
}

func (s *fakeCoordStore) Events(context.Context, string) ([]runmodel.EventRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventReads++
	return s.events, nil
}

// moves lists the stored transitions as "task:from>to".
func (s *fakeCoordStore) moves() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var m []string
	for _, t := range s.transitions {
		m = append(m, t.TaskID+":"+string(t.From)+">"+string(t.To))
	}
	return m
}

// coordClock is a clock that never moves; it records the timers asked of
// it, and fire wakes them.
type coordClock struct {
	now   time.Time
	waits []time.Duration
	fire  chan time.Time
}

func (c *coordClock) Now() time.Time { return c.now }

func (c *coordClock) NewTimer(d time.Duration) Timer {
	c.waits = append(c.waits, d)
	return coordTimer{c.fire}
}

type coordTimer struct{ c chan time.Time }

func (t coordTimer) C() <-chan time.Time { return t.c }
func (t coordTimer) Stop() bool          { return true }

type coordFixture struct {
	c      *coordinator
	st     *fakeCoordStore
	clk    *coordClock
	cancel context.CancelFunc
}

// newCoord builds a coordinator for the tasks y, without lanes, with every
// task in the state states gives it, Pending otherwise. It is built by hand,
// not by newCoordinator, so that a test sets exactly the state it is about.
func newCoord(t *testing.T, y string, states map[string]runmodel.TaskState) *coordFixture {
	t.Helper()
	wf := budgetWF(t, y)
	st := &fakeCoordStore{}
	clk := &coordClock{now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), fire: make(chan time.Time, 1)}
	e := New(st, Executors{}, t.TempDir(), nil, localCollaborators())
	e.SetClock(clk)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &coordinator{
		runParts: e.runParts(), store: e.store, repo: e.repo, runners: e.runners, meters: &e.metersMade,
		ctx: ctx, pctx: context.WithoutCancel(ctx), runID: "r", workDir: t.TempDir(), wf: wf,
		info:       map[string]*taskInfo{},
		lc:         &laneCoord{gate: make(chan chan struct{})},
		grants:     probeGrants{awaitsProbe: map[string]bool{}},
		spend:      runSpend{settingUp: map[string]int{}},
		results:    make(chan workerResult, len(wf.Tasks)),
		prepared:   make(chan setupDone, len(wf.Tasks)),
		integrated: make(chan integrationResult, 1),
	}
	c.runCtx, c.stopRun = context.WithCancel(ctx)
	c.finCtx, c.stopFinalizers = context.WithCancel(context.WithoutCancel(ctx))
	t.Cleanup(c.stopWorkers)
	for _, task := range wf.Tasks {
		s, ok := states[task.ID]
		if !ok {
			s = runmodel.Pending
		}
		c.info[task.ID] = &taskInfo{state: s}
	}
	return &coordFixture{c: c, st: st, clk: clk, cancel: cancel}
}

func (f *coordFixture) state(t *testing.T, id string) runmodel.TaskState {
	t.Helper()
	return f.c.info[id].state
}

func sameMoves(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("transitions = %v, want %v", got, want)
	}
}

// returnsWithin reports whether fn returns within d.
func returnsWithin(d time.Duration, fn func()) bool {
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// A cancellation cancels what has not started except the finalizers, which
// keep their own context; nothing starts while an attempt of another task
// is still being stopped, and the orchestration does not end while a
// finalizer runs.
func TestCoordinatorCancelKeepsFinalizers(t *testing.T) {
	t.Parallel()
	f := newCoord(t, `
  - {id: build, executor: shell, command: x}
  - {id: deploy, executor: shell, command: x, depends_on: [build]}
  - {id: retried, executor: shell, command: x}
  - {id: cleanup, executor: shell, command: x, always_run: true, depends_on: [build]}
  - {id: granted, executor: shell, command: x, always_run: true, depends_on: [build]}
`, map[string]runmodel.TaskState{"build": runmodel.Running, "retried": runmodel.RetryWaiting})
	c := f.c
	c.running = 1
	c.grants.granted = map[string]bool{"granted": true}
	f.cancel()

	c.sweep()
	if !c.cancelled {
		t.Fatal("the cancellation is not seen")
	}
	sameMoves(t, f.st.moves(), "deploy:pending>cancelled", "retried:retry_waiting>cancelled", "granted:pending>cancelled")
	if r := f.st.transitions[2].Detail["reason"]; r != reasonGrantUnused {
		t.Errorf("granted finalizer cancelled for %v", r)
	}
	if f.state(t, "cleanup") != runmodel.Pending {
		t.Errorf("finalizer is %s", f.state(t, "cleanup"))
	}
	if c.runCtx.Err() == nil || c.finCtx.Err() != nil {
		t.Errorf("run context err %v, finalizer context err %v", c.runCtx.Err(), c.finCtx.Err())
	}
	if !c.stopping() {
		t.Fatal("build is still being stopped")
	}
	if heldBack, refused := c.schedule(); heldBack || refused || c.running != 1 {
		t.Errorf("schedule while stopping: heldBack %v, refused %v, running %d", heldBack, refused, c.running)
	}
	if c.over() {
		t.Error("over while an attempt runs")
	}

	// build has stopped; the finalizer runs.
	c.info["build"].state, c.info["cleanup"].state = runmodel.Cancelled, runmodel.Running
	if c.stopping() {
		t.Error("a running finalizer counts as being stopped")
	}
	if c.over() {
		t.Error("over while a finalizer runs")
	}
	before := len(f.st.transitions)
	c.sweep()
	if len(f.st.transitions) != before {
		t.Errorf("a second sweep moved %v", f.st.moves()[before:])
	}
}

// Once nothing runs, a finalizer that did not start is cancelled, unless a
// retry is still due, which keeps the orchestration going.
func TestCoordinatorOverCancelsUnstartedFinalizers(t *testing.T) {
	t.Parallel()
	y := `
  - {id: a, executor: shell, command: x}
  - {id: cleanup, executor: shell, command: x, always_run: true, depends_on: [a]}
  - {id: again, executor: shell, command: x, always_run: true}
`
	f := newCoord(t, y, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "again": runmodel.RetryWaiting})
	f.c.cancelled = true
	if f.c.over() {
		t.Error("over with a finalizer's retry due")
	}
	sameMoves(t, f.st.moves())

	f = newCoord(t, y, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "again": runmodel.Succeeded})
	f.c.cancelled = true
	if !f.c.over() {
		t.Error("not over with nothing running and no retry due")
	}
	sameMoves(t, f.st.moves(), "cleanup:pending>cancelled")

	// Without a cancellation a pending task is not cancelled here.
	f = newCoord(t, y, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "again": runmodel.Succeeded})
	if !f.c.over() || len(f.st.transitions) != 0 {
		t.Errorf("uncancelled: transitions %v", f.st.moves())
	}
}

// A fatal error ends the orchestration only once the integration in flight
// has returned; meanwhile nothing starts, the cancellation does not wake
// the loop, and the run's status is not stored.
func TestCoordinatorFatalWaitsForIntegration(t *testing.T) {
	t.Parallel()
	f := newCoord(t, `
  - {id: a, executor: shell, command: x}
  - {id: b, executor: shell, command: x, depends_on: [a]}
`, nil)
	c := f.c
	boom := errors.New("boom")
	c.lc.integrating = "lane"
	c.abort(boom)
	if c.runCtx.Err() == nil || c.finCtx.Err() == nil {
		t.Error("abort left a worker context running")
	}

	if heldBack, refused := c.schedule(); heldBack || refused || c.running != 0 {
		t.Errorf("schedule after a fatal error: heldBack %v, refused %v, running %d", heldBack, refused, c.running)
	}
	c.startIntegration()
	if c.lc.integrating != "lane" {
		t.Errorf("integrating %q", c.lc.integrating)
	}
	if c.over() {
		t.Fatal("over while an integration runs")
	}

	f.cancel()
	waited := make(chan struct{})
	go func() { c.wait(false); close(waited) }()
	select {
	case <-waited:
		t.Fatal("the cancellation woke a loop that waits for its integration")
	case <-time.After(50 * time.Millisecond):
	}
	// The integration fails too: the first error stays the run's.
	c.integrated <- integrationResult{task: "lane", err: errors.New("second")}
	<-waited
	if c.lc.integrating != "" || !errors.Is(c.fatal, boom) {
		t.Fatalf("after the integration: integrating %q, fatal %v", c.lc.integrating, c.fatal)
	}
	if !c.over() {
		t.Fatal("not over once the integration returned")
	}
	if _, err := c.end(); !errors.Is(err, boom) {
		t.Errorf("end = %v", err)
	}
	if len(f.st.statuses) != 0 || len(f.st.transitions) != 0 {
		t.Errorf("stored statuses %v, transitions %v", f.st.statuses, f.st.moves())
	}
}

// An integration's error, with no fatal error yet, becomes the fatal error
// and stops the workers.
func TestCoordinatorIntegrationErrorAborts(t *testing.T) {
	t.Parallel()
	f := newCoord(t, "  - {id: a, executor: shell, command: x}\n", nil)
	c := f.c
	c.lc.integrating, c.lc.intentHeld = "lane", true
	bad := errors.New("merge")
	c.integrated <- integrationResult{task: "lane", err: bad}
	c.wait(false)
	if !errors.Is(c.fatal, bad) || c.lc.integrating != "" || c.lc.intentHeld {
		t.Errorf("fatal %v, integrating %q, intentHeld %v", c.fatal, c.lc.integrating, c.lc.intentHeld)
	}
	if c.runCtx.Err() == nil || c.finCtx.Err() == nil {
		t.Error("workers not stopped")
	}
}

// A task the budget has no room for waits while a lane is in its setup,
// whose reservation may come back, and is refused once none is.
func TestCoordinatorBudgetWaitsForLaneSetup(t *testing.T) {
	t.Parallel()
	f := newCoord(t, `
  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 2}
  - {id: b, executor: shell, command: x, depends_on: [a]}
`, nil)
	c := f.c
	c.spend.limits = BudgetLimits{SpendUSD: 1}
	c.spend.settingUp["lane"] = 2

	heldBack, refused := c.schedule()
	if !heldBack || refused || f.state(t, "a") != runmodel.Pending || len(f.st.transitions) != 0 {
		t.Fatalf("during the setup: heldBack %v, refused %v, a %s, transitions %v", heldBack, refused, f.state(t, "a"), f.st.moves())
	}

	// A word from an earlier attempt of the lane does not end the setup.
	c.prepared <- setupDone{"lane", 1}
	c.wait(heldBack)
	if _, ok := c.spend.settingUp["lane"]; !ok {
		t.Fatal("a stale setupDone ended the setup")
	}
	c.prepared <- setupDone{"lane", 2}
	c.wait(heldBack)
	if len(c.spend.settingUp) != 0 {
		t.Fatalf("settingUp = %v", c.spend.settingUp)
	}
	if len(f.clk.waits) != 0 {
		t.Errorf("timers %v", f.clk.waits)
	}

	heldBack, refused = c.schedule()
	if heldBack || !refused || f.state(t, "a") != runmodel.Failed {
		t.Fatalf("after the setup: heldBack %v, refused %v, a %s", heldBack, refused, f.state(t, "a"))
	}
	sameMoves(t, f.st.moves(), "a:pending>failed")
	if r := f.st.transitions[0].Task.Refusal; r == nil || r.Kind != runmodel.RefusedSpend {
		t.Errorf("refusal %+v", r)
	}
	// The refusal's dependents are blocked by the next sweep.
	c.sweep()
	if f.state(t, "b") != runmodel.Blocked {
		t.Errorf("b is %s", f.state(t, "b"))
	}
}

// A pending rollback holds the run's tree: no retry starts, even a due one,
// and the orchestration ends with retries waiting, for a resume.
func TestCoordinatorPendingRollbackHoldsRetries(t *testing.T) {
	t.Parallel()
	y := `
  - {id: a, executor: shell, command: x}
  - {id: b, executor: shell, command: x}
`
	for _, hold := range []struct {
		name string
		set  func(c *coordinator)
	}{
		{"pending rollback", func(c *coordinator) { c.treeHeld = "a" }},
		// An intent whose move failed stays open.
		{"stuck intent", func(c *coordinator) {
			c.lc.on, c.stuck = true, true
			c.lc.lanes = map[string]runmodel.LaneRecord{"lane": {State: runmodel.LaneIntended}}
		}},
	} {
		t.Run(hold.name, func(t *testing.T) {
			f := newCoord(t, y, map[string]runmodel.TaskState{"a": runmodel.Interrupted, "b": runmodel.RetryWaiting})
			c := f.c
			c.info["b"].next = f.clk.now.Add(-time.Second) // due
			hold.set(c)
			c.sweep()
			if heldBack, refused := c.schedule(); heldBack || refused || c.running != 0 {
				t.Errorf("schedule: heldBack %v, refused %v, running %d", heldBack, refused, c.running)
			}
			if !c.over() {
				t.Error("not over")
			}
			if f.state(t, "b") != runmodel.RetryWaiting || len(f.st.transitions) != 0 {
				t.Errorf("b %s, transitions %v", f.state(t, "b"), f.st.moves())
			}
		})
	}

	// Without the hold, a retry not yet due keeps the orchestration going
	// and the loop waits for it on a timer, in steps of at most
	// maxTimerWait.
	f := newCoord(t, y, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.RetryWaiting})
	c := f.c
	c.info["b"].next = f.clk.now.Add(time.Hour)
	if heldBack, _ := c.schedule(); heldBack || c.running != 0 {
		t.Fatal("a retry not due started")
	}
	if c.over() {
		t.Fatal("over with a retry waiting")
	}
	f.clk.fire <- f.clk.now
	c.wait(false)
	if len(f.clk.waits) != 1 || f.clk.waits[0] != maxTimerWait {
		t.Errorf("timers %v", f.clk.waits)
	}
	// A held-back round sets no timer: a result, not the clock, wakes it.
	if !returnsWithin(time.Second, func() {
		go f.cancel()
		c.wait(true)
	}) {
		t.Fatal("the cancellation did not wake the loop")
	}
	if len(f.clk.waits) != 1 {
		t.Errorf("a held-back round set a timer: %v", f.clk.waits)
	}
}

// The attempts a dead orchestrator left judged are checked before the
// first round: a judgement the journal did not record ends the
// orchestration before anything moves or the run's status is stored.
func TestCoordinatorRecoveryRefusesUnrecordedJudgement(t *testing.T) {
	t.Parallel()
	y := `
  - {id: a, executor: shell, command: x}
  - {id: b, executor: shell, command: x, depends_on: [a]}
`
	open := []runmodel.AttemptRecord{{ID: 7, TaskID: "a", N: 1, Judgement: `{"version":1}`}}
	for _, tc := range []struct {
		name   string
		events []runmodel.EventRecord
		want   string
	}{
		{"no task.judged", nil, "the journal has no task.judged"},
		{"another attempt judged", []runmodel.EventRecord{{TaskID: "a", Type: runmodel.EventJudged, Payload: `{"attempt":2,"record_sha256":"x"}`}}, "the journal has no task.judged"},
		{"another judgement", []runmodel.EventRecord{{TaskID: "a", Type: runmodel.EventJudged, Payload: `{"attempt":1,"record_sha256":"beef"}`}}, "is not the one task.judged recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoord(t, y, map[string]runmodel.TaskState{"a": runmodel.Running})
			f.st.open, f.st.events = open, tc.events
			_, err := f.c.drive()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("drive = %v, want %q", err, tc.want)
			}
			if len(f.st.transitions) != 0 || len(f.st.statuses) != 0 || f.state(t, "a") != runmodel.Running {
				t.Errorf("transitions %v, statuses %v, a %s", f.st.moves(), f.st.statuses, f.state(t, "a"))
			}
		})
	}
}

// Only a running task's open attempt is recovered: a judged attempt of a
// task that has moved on is left alone, and the run ends as its tasks say.
func TestCoordinatorRecoveryOnlyRunningTasks(t *testing.T) {
	t.Parallel()
	f := newCoord(t, `
  - {id: a, executor: shell, command: x}
  - {id: b, executor: shell, command: x, depends_on: [a]}
`, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Succeeded})
	f.st.open = []runmodel.AttemptRecord{
		{ID: 7, TaskID: "a", N: 1, Judgement: `{"version":1}`},
		{ID: 8, TaskID: "gone", N: 1, Judgement: `{"version":1}`},
	}
	res, err := f.c.drive()
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("drive = %+v, %v", res, err)
	}
	if f.st.eventReads != 0 {
		t.Error("the journal was read for attempts nobody recovers")
	}
	if len(f.st.statuses) != 1 || f.st.statuses[0] != runmodel.RunSucceeded {
		t.Errorf("statuses %v", f.st.statuses)
	}
}
