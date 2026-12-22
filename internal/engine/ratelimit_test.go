//go:build unix

package engine_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/clocktest"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Rate-limit waits, on a fake clock: hours pass in moments.

var t0 = time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)

const rlTask = "executor: agent, runner: fake, prompt: p.md"

// rlAgent is a fake agent: each call of a task gets the result plan gives
// it (n counts the task's calls from 1); it records when each call started
// on the fake clock and the iteration it belonged to.
type rlAgent struct {
	clock *clocktest.Clock
	plan  func(task string, n int, now time.Time) executor.Result
	mu    sync.Mutex
	calls map[string][]rlCall
}

type rlCall struct {
	at        time.Time
	iteration int
}

func newRLAgent(c *clocktest.Clock, plan func(task string, n int, now time.Time) executor.Result) *rlAgent {
	return &rlAgent{clock: c, plan: plan, calls: map[string][]rlCall{}}
}

func (a *rlAgent) exec() fakeExec {
	return func(_ context.Context, req executor.Request) executor.Result {
		now := a.clock.Now()
		a.mu.Lock()
		a.calls[req.TaskID] = append(a.calls[req.TaskID], rlCall{now, max(req.Iteration, 1)})
		n := len(a.calls[req.TaskID])
		a.mu.Unlock()
		return a.plan(req.TaskID, n, now)
	}
}

func (a *rlAgent) of(task string) []rlCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]rlCall(nil), a.calls[task]...)
}

// limited is a rate-limited reply with a reset d after now (none if d is 0).
func limited(now time.Time, d time.Duration) executor.Result {
	r := executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassRateLimited, Error: "API Error: 429"}
	if d != 0 {
		reset := now.Add(d)
		r.ResetAt = &reset
	}
	zero := 0.0
	r.Agent.CostUSD = &zero
	return r
}

func passed() executor.Result {
	return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
}

func transient() executor.Result {
	return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
}

// rlEngine is the verify engine on clock c.
func (e *env) rlEngine(c *clocktest.Clock, agent engine.Executor) *engine.Engine {
	eng := e.verifyEngine(agent)
	eng.SetClock(c)
	return eng
}

// rlRun runs the tasks w to their end while fast-forwarding the fake clock.
func (e *env) rlRun(t *testing.T, c *clocktest.Clock, a *rlAgent, w string) (string, engine.Result) {
	t.Helper()
	return e.rlRunWF(t, c, a, parseWF(t, w))
}

func (e *env) rlRunWF(t *testing.T, c *clocktest.Clock, a *rlAgent, w *workflow.Workflow) (string, engine.Result) {
	t.Helper()
	stop := make(chan struct{})
	go c.FastForward(stop)
	defer close(stop)
	id := engine.NewRunID(time.Now())
	res, err := e.rlEngine(c, a.exec()).Run(context.Background(), id, w, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return id, res
}

func (e *env) taskRecord(runID, task string) runmodel.TaskRecord {
	e.t.Helper()
	recs, err := e.db.TaskRuns(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.TaskID == task {
			return r
		}
	}
	e.t.Fatalf("no task %s", task)
	return runmodel.TaskRecord{}
}

// Waits until the reset plus 30s, without using an attempt; the next
// attempt starts then although max_attempts is 1.
func TestRateLimitWaitsForReset(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		if n == 1 {
			return limited(now, 2*time.Hour)
		}
		return passed()
	})
	id, res := e.rlRun(t, c, a, "  - {id: a, "+rlTask+", max_attempts: 1}\n")
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	calls := a.of("a")
	until := t0.Add(2*time.Hour + 30*time.Second)
	if len(calls) != 2 || !calls[1].at.Equal(until) {
		t.Fatalf("calls = %+v, want the second at %s", calls, until)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[0].ResetAt == nil || !atts[0].ResetAt.Equal(t0.Add(2*time.Hour)) ||
		atts[0].WaitUntil == nil || !atts[0].WaitUntil.Equal(until) || atts[0].ErrorClass != executor.ClassRateLimited || atts[1].Waited() {
		t.Fatalf("attempts = %+v", atts)
	}
	if rec := e.taskRecord(id, "a"); rec.RateLimitWaited != 2*time.Hour+30*time.Second {
		t.Errorf("waited = %s", rec.RateLimitWaited)
	}
	evs := e.events(id, "a", "task.retry_waiting")
	if len(evs) != 1 {
		t.Fatalf("events = %v", evs)
	}
	for _, want := range []string{`"reason":"rate_limit_reset"`, `"rate_limit_reset_at":"2026-12-11T16:00:00.000000000Z"`,
		`"wait_until":"2026-12-11T16:00:30.000000000Z"`, `"rate_limit_waited":7230`, `"max_rate_limit_wait":21600`, `"error_class":"rate_limited"`} {
		if !strings.Contains(evs[0], want) {
			t.Errorf("event %s lacks %s", evs[0], want)
		}
	}
}

// A reset not after the attempt's end, a task with max_rate_limit_wait 0s
// and a reply without a reset are retried like transient: counted, within
// max_attempts, after retry_delay.
func TestRateLimitWithoutUsableReset(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		reset time.Duration
		extra string
	}{
		"past reset":       {-time.Minute, ""},
		"no reset":         {0, ""},
		"waiting disabled": {time.Hour, ", max_rate_limit_wait: 0s"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			clock := clocktest.New(t0)
			a := newRLAgent(clock, func(_ string, _ int, now time.Time) executor.Result { return limited(now, c.reset) })
			id, res := e.rlRun(t, clock, a, "  - {id: a, "+rlTask+", max_attempts: 2, retry_delay: 1m"+c.extra+"}\n")
			if res.Status != runmodel.RunFailed {
				t.Fatalf("res = %+v", res)
			}
			calls := a.of("a")
			if len(calls) != 2 || calls[1].at.Sub(calls[0].at) != time.Minute {
				t.Fatalf("calls = %+v", calls)
			}
			for _, at := range e.attempts(id, "a") {
				if at.Waited() || at.ErrorClass != executor.ClassRateLimited {
					t.Errorf("attempt = %+v", at)
				}
			}
			if rec := e.taskRecord(id, "a"); rec.RateLimitWaited != 0 {
				t.Errorf("waited = %s", rec.RateLimitWaited)
			}
		})
	}
}

// A reset beyond max_rate_limit_wait fails the task at once, stating the
// reset and the cap; one spent by earlier waits does too.
func TestRateLimitBeyondCap(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(task string, n int, now time.Time) executor.Result {
		switch {
		case task == "far":
			return limited(now, 30*time.Hour)
		case n == 1:
			return limited(now, 5*time.Hour)
		}
		return limited(now, 2*time.Hour)
	})
	id, res := e.rlRun(t, c, a, "  - {id: far, "+rlTask+", max_attempts: 3}\n  - {id: spent, "+rlTask+", max_attempts: 3}\n")
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	if calls := a.of("far"); len(calls) != 1 {
		t.Fatalf("far calls = %+v", calls)
	}
	atts := e.attempts(id, "far")
	if len(atts) != 1 || atts[0].ResetAt == nil || !atts[0].ResetAt.Equal(t0.Add(30*time.Hour)) || atts[0].Waited() {
		t.Fatalf("far attempts = %+v", atts)
	}
	ev := e.lastEvent(id, "far", "task.failed")
	for _, want := range []string{`"error_class":"rate_limited"`, `"reason":"beyond_max_rate_limit_wait"`,
		`"rate_limit_reset_at":"2026-12-12T20:00:00.000000000Z"`, `"max_rate_limit_wait":21600`} {
		if !strings.Contains(ev, want) {
			t.Errorf("event %s lacks %s", ev, want)
		}
	}
	// spent: waited 5h0m30s, then a reset 2h away does not fit in 6h.
	calls := a.of("spent")
	if len(calls) != 2 || !calls[1].at.Equal(t0.Add(5*time.Hour+30*time.Second)) {
		t.Fatalf("spent calls = %+v", calls)
	}
	if rec := e.taskRecord(id, "spent"); rec.State != runmodel.Failed || rec.RateLimitWaited != 5*time.Hour+30*time.Second {
		t.Errorf("spent = %+v", rec)
	}
}

// Waits keep the iteration and do not use max_attempts: wait, transient,
// success ends Succeeded with three attempts, two counted.
func TestRateLimitWaitIsNotAnAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		switch n {
		case 1:
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail"}`}}
		case 2:
			return limited(now, time.Hour)
		case 3:
			return transient()
		}
		return passed()
	})
	id, res := e.rlRun(t, c, a, "  - {id: a, "+rlTask+", max_attempts: 2, max_iterations: 2, checks: [{name: ok, command: \"true\"}]}\n")
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	calls := a.of("a")
	if len(calls) != 4 || calls[1].iteration != 2 || calls[2].iteration != 2 || calls[3].iteration != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 4 || !atts[1].Waited() || atts[2].Waited() {
		t.Fatalf("attempts = %+v", atts)
	}
}

// With max_parallel 1, an independent shell task runs to its end during
// the wait; a dependent one waits for the task.
func TestOtherTasksRunDuringWait(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		if n == 1 {
			return limited(now, 2*time.Hour)
		}
		return passed()
	})
	id, res := e.rlRun(t, c, a, `  - {id: a, `+rlTask+`}
  - {id: b, executor: shell, command: "true"}
  - {id: c, executor: shell, command: "true", depends_on: [a]}
`)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	until := t0.Add(2*time.Hour + 30*time.Second)
	b, cc := e.attempts(id, "b"), e.attempts(id, "c")
	if len(b) != 1 || b[0].FinishedAt.After(until) || len(cc) != 1 || cc[0].StartedAt.Before(until) {
		t.Fatalf("b = %+v, c = %+v", b, cc)
	}
}

// wait polls until cond holds.
func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitingRL starts w and returns once task a waits with a timer armed.
func (e *env) waitingRL(t *testing.T, ctx context.Context, c *clocktest.Clock, a *rlAgent, w string) (string, <-chan engine.Result) {
	t.Helper()
	id := engine.NewRunID(time.Now())
	done := make(chan engine.Result, 1)
	eng := e.rlEngine(c, a.exec())
	dir := t.TempDir()
	go func() {
		res, err := eng.Run(ctx, id, parseWF(t, w), dir)
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	wait(t, "the wait", func() bool {
		n, _ := c.Armed()
		recs, _ := e.db.TaskRuns(context.Background(), id)
		return n > 0 && len(recs) > 0 && recs[0].State == runmodel.RetryWaiting
	})
	return id, done
}

// The coordinator sleeps at most a minute at a time and compares the wall
// clock: a suspended machine retries within a minute of waking, a clock set
// back retries when the wall clock reaches the stored time.
func TestWallClockWait(t *testing.T) {
	t.Parallel()
	plan := func(_ string, n int, now time.Time) executor.Result {
		if n == 1 {
			return limited(now, 2*time.Hour)
		}
		return passed()
	}
	until := t0.Add(2*time.Hour + 30*time.Second)

	t.Run("suspended", func(t *testing.T) {
		e := newEnv(t)
		c := clocktest.New(t0)
		a := newRLAgent(c, plan)
		_, done := e.waitingRL(t, context.Background(), c, a, "  - {id: a, "+rlTask+"}\n")
		if _, longest := c.Armed(); longest > time.Minute {
			t.Fatalf("timer armed for %s", longest)
		}
		c.Suspend(3 * time.Hour) // asleep from 14:00 to 17:00
		woke := c.Now()
		c.AdvanceToNext()
		if res := <-done; res.Status != runmodel.RunSucceeded {
			t.Fatalf("res = %+v", res)
		}
		if calls := a.of("a"); len(calls) != 2 || calls[1].at.Sub(woke) > time.Minute {
			t.Fatalf("calls = %+v, woke at %s", calls, woke)
		}
	})
	t.Run("set back", func(t *testing.T) {
		e := newEnv(t)
		c := clocktest.New(t0)
		a := newRLAgent(c, plan)
		_, done := e.waitingRL(t, context.Background(), c, a, "  - {id: a, "+rlTask+"}\n")
		c.Set(c.Now().Add(-10 * time.Minute))
		stop := make(chan struct{})
		go c.FastForward(stop)
		res := <-done
		close(stop)
		if res.Status != runmodel.RunSucceeded {
			t.Fatalf("res = %+v", res)
		}
		if calls := a.of("a"); len(calls) != 2 || !calls[1].at.Equal(until) {
			t.Fatalf("calls = %+v, want the second at %s", calls, until)
		}
	})
}

// Cancelling a run cancels a task waiting for a reset at once; a finalizer
// that hits a rate limit during the cancellation fails instead of waiting.
func TestCancelDuringRateLimitWait(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, _ int, now time.Time) executor.Result { return limited(now, time.Hour) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	id, done := e.waitingRL(t, ctx, c, a, `  - {id: a, `+rlTask+`}
  - {id: fin, `+rlTask+`, depends_on: [a], trigger_rule: all_done, always_run: true, max_attempts: 3}
`)
	cancel()
	res := <-done
	if res.Status != runmodel.RunCancelled {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "fin": runmodel.Failed})
	if calls := a.of("a"); len(calls) != 1 {
		t.Errorf("a calls = %+v", calls)
	}
	if calls := a.of("fin"); len(calls) != 1 || calls[0].at.Sub(t0) > time.Minute {
		t.Errorf("fin calls = %+v", calls)
	}
	ev := e.lastEvent(id, "fin", "task.failed")
	if !strings.Contains(ev, `"reason":"cancelling"`) || !strings.Contains(ev, `"error_class":"rate_limited"`) {
		t.Errorf("fin event = %s", ev)
	}
}

// A waited attempt is not an agent run: with max_agent_runs 2, a third
// attempt starts after a waited one and a counted one; the refused attempt
// reported 0 and adds nothing to spent.
func TestRateLimitBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		switch n {
		case 1:
			return limited(now, time.Hour)
		case 2:
			r := transient()
			r.Agent.CostUSD = f64(0.25)
			return r
		}
		r := passed()
		r.Agent.CostUSD = f64(0.5)
		return r
	})
	w := budgetWF(t, ", max_agent_runs: 2, max_spend_usd: 10", "  - {id: a, "+capped+", max_attempts: 2}\n")
	id, res := e.rlRunWF(t, c, a, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, refusal %+v", res, e.refusalOf(id, "a"))
	}
	if atts := e.attempts(id, "a"); len(atts) != 3 || !atts[0].Waited() {
		t.Fatalf("attempts = %+v", atts)
	}
	// Recovered from the stored attempts, as a resume derives it.
	b, err := engine.LoadBudget(context.Background(), e.db, id, w)
	if err != nil {
		t.Fatal(err)
	}
	if b.AgentRuns() != 2 || b.Spent() != 0.75 || b.Unknown() {
		t.Errorf("budget = runs %d spent %v unknown %v", b.AgentRuns(), b.Spent(), b.Unknown())
	}
}

// A wait survives the orchestrator's death: a resume keeps the stored
// not-before time, starts at once when it has passed, and charges the
// scheduled wait only.
func TestRateLimitWaitSurvivesResume(t *testing.T) {
	t.Parallel()
	until := t0.Add(2*time.Hour + 30*time.Second)
	for name, c := range map[string]struct {
		resumeAt, want time.Time
	}{
		"before the reset": {t0.Add(time.Hour), until},
		"after the reset":  {t0.Add(6 * time.Hour), t0.Add(6 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			clock := clocktest.New(t0)
			a := newRLAgent(clock, func(_ string, n int, now time.Time) executor.Result {
				if n == 1 {
					return limited(now, 2*time.Hour)
				}
				return passed()
			})
			// b runs during a's wait; storing its result fails, as if the
			// orchestrator died then.
			var crashed sync.Once
			shellEx := fakeExec(func(context.Context, executor.Request) executor.Result {
				crashed.Do(func() { e.store.set(func(runmodel.Transition) bool { return true }) })
				return ok()
			})
			w := budgetWF(t, "", "  - {id: a, "+rlTask+"}\n  - {id: b, executor: shell, command: x, retry_safe: true, max_attempts: 2}\n")
			w.MaxParallel = 1
			eng := func(c *clocktest.Clock) *engine.Engine {
				x := newEngine(e.store, map[string]engine.Executor{"shell": shellEx, "agent": a.exec()}, e.stateDir, nil)
				x.SetClock(c)
				return x
			}
			id := engine.NewRunID(time.Now())
			dir := t.TempDir()
			stop := make(chan struct{})
			go clock.FastForward(stop)
			if _, err := eng(clock).Run(context.Background(), id, w, dir); err == nil {
				t.Fatal("expected an orchestration error")
			}
			close(stop)
			e.store.set(nil)
			e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.RetryWaiting, "b": runmodel.Running})

			clock2 := clocktest.New(c.resumeAt)
			a.clock = clock2
			stop2 := make(chan struct{})
			go clock2.FastForward(stop2)
			defer close(stop2)
			res, err := eng(clock2).Resume(context.Background(), id, engine.Decisions{})
			if err != nil || res.Status != runmodel.RunSucceeded {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if calls := a.of("a"); len(calls) != 2 || !calls[1].at.Equal(c.want) {
				t.Fatalf("calls = %+v, want the second at %s", calls, c.want)
			}
			if rec := e.taskRecord(id, "a"); rec.RateLimitWaited != 2*time.Hour+30*time.Second {
				t.Errorf("waited = %s", rec.RateLimitWaited)
			}
		})
	}
}

// An operator's retry restarts the cumulative wait, and its single granted
// attempt is not used by a wait: the attempt after the wait still runs
// under it, and its failure ends the task.
func TestOperatorRetryAndRateLimitWait(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		switch n {
		case 1:
			return limited(now, 5*time.Hour)
		case 2:
			return limited(now, 3*time.Hour) // 5h0m30s + 3h0m30s > 6h
		case 3:
			return limited(now, 3*time.Hour) // after the retry: fits again
		}
		return transient()
	})
	w := parseWF(t, "  - {id: a, "+rlTask+", max_attempts: 3}\n")
	id, res := e.rlRunWF(t, c, a, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	if rec := e.taskRecord(id, "a"); rec.RateLimitWaited != 5*time.Hour+30*time.Second {
		t.Fatalf("waited = %s", rec.RateLimitWaited)
	}
	stop := make(chan struct{})
	go c.FastForward(stop)
	defer close(stop)
	res, err := e.rlEngine(c, a.exec()).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	rec := e.taskRecord(id, "a")
	// One counted attempt before the retry (the first waited): limit 1+1.
	if rec.MaxAttempts == nil || *rec.MaxAttempts != 2 || rec.RateLimitWaited != 3*time.Hour+30*time.Second {
		t.Fatalf("task = %+v (limit %v)", rec, rec.MaxAttempts)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 4 || !atts[2].Waited() || atts[3].ErrorClass != executor.ClassTransient {
		t.Fatalf("attempts = %+v", atts)
	}
}
