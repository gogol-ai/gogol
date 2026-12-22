//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// both runs shell and agent tasks with the same fake.
func (e *env) both(ex engine.Executor) *engine.Engine {
	return newEngine(e.store, map[string]engine.Executor{
		workflow.ExecutorShell: ex, workflow.ExecutorAgent: ex,
	}, e.stateDir, nil)
}

// journal records the start and end of each task's attempts in order.
type journal struct {
	mu  sync.Mutex
	log []string
}

func (j *journal) add(s string) { j.mu.Lock(); j.log = append(j.log, s); j.mu.Unlock() }

func (j *journal) index(s string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i, l := range j.log {
		if l == s {
			return i
		}
	}
	return -1
}

func (j *journal) before(t *testing.T, a, b string) {
	t.Helper()
	ia, ib := j.index(a), j.index(b)
	if ia < 0 || ib < 0 || ia >= ib {
		t.Errorf("%q must happen before %q; log = %v", a, b, j.log)
	}
}

// startDetail decodes the trigger-rule detail of a task's task.running
// events, in order.
type startDetail struct {
	Rule       string            `json:"trigger_rule"`
	Deps       map[string]string `json:"dependencies"`
	Cancelling bool              `json:"cancelling"`
}

func (e *env) starts(runID, task string) []startDetail {
	e.t.Helper()
	var out []startDetail
	for _, p := range e.events(runID, task, "task.running") {
		var d startDetail
		if err := json.Unmarshal([]byte(p), &d); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// Scenario "Cleanup is not blocked" and "Cleanup succeeds after a failure":
// the run stays failed (design D4), and the start records what it ran after.
func TestAllDoneRunsAfterFailedDependency(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "implement" {
			return fail()
		}
		return ok()
	})
	w := wf(t, 1, "id: implement", "id: test, depends_on: [implement]",
		"id: cleanup, depends_on: [implement], trigger_rule: all_done")
	id, res, err := run(t, e, ex, w)
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Failed, "test": runmodel.Blocked, "cleanup": runmodel.Succeeded})
	st := e.starts(id, "cleanup")
	if len(st) != 1 || st[0].Rule != "all_done" || st[0].Deps["implement"] != "failed" || st[0].Cancelling {
		t.Errorf("cleanup start = %+v", st)
	}
	// A task with the default rule records nothing new.
	if p := e.events(id, "implement", "task.running"); len(p) != 1 || strings.Contains(p[0], "trigger_rule") {
		t.Errorf("implement start = %v", p)
	}
}

// Scenario "Run after a blocked dependency".
func TestAllDoneRunsAfterBlockedDependency(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "prepare" {
			return fail()
		}
		return ok()
	})
	w := wf(t, 1, "id: prepare", "id: implement, depends_on: [prepare]",
		"id: report, depends_on: [implement], trigger_rule: all_done")
	id, res, _ := run(t, e, ex, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"prepare": runmodel.Failed, "implement": runmodel.Blocked, "report": runmodel.Succeeded})
	if st := e.starts(id, "report"); len(st) != 1 || st[0].Deps["implement"] != "blocked" {
		t.Errorf("report start = %+v", st)
	}
}

// Scenario "Run after a budget refusal".
func TestAllDoneRunsAfterBudgetRefusal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_agent_runs: 1", `
  - {id: first, `+capped+`}
  - {id: second, `+capped+`, depends_on: [first]}
  - {id: cleanup, executor: shell, command: "true", depends_on: [second], trigger_rule: all_done}
`)
	id, res, _ := e.runVerify(t, costing(0.5), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"first": runmodel.Succeeded, "second": runmodel.Failed, "cleanup": runmodel.Succeeded})
	if e.refusalOf(id, "second") == nil {
		t.Error("second was not refused by the budget")
	}
}

// Scenario "Wait for a retry": a transient failure is not settled.
func TestAllDoneWaitsForRetry(t *testing.T) {
	t.Parallel()
	for _, recovers := range []bool{true, false} {
		e := newEnv(t)
		var j journal
		var calls atomic.Int32
		ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
			j.add("start " + r.TaskID)
			defer j.add("end " + r.TaskID)
			if r.TaskID == "flaky" && (calls.Add(1) == 1 || !recovers) {
				return fail()
			}
			return ok()
		})
		w := wf(t, 2, "id: flaky, max_attempts: 2, retry_delay: 50ms",
			"id: cleanup, depends_on: [flaky], trigger_rule: all_done")
		id, _, err := run(t, e, ex, w)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(e.attempts(id, "flaky")); n != 2 {
			t.Fatalf("flaky attempts = %d", n)
		}
		want := "succeeded"
		if !recovers {
			want = "failed"
		}
		st := e.starts(id, "cleanup")
		if len(st) != 1 || st[0].Deps["flaky"] != want {
			t.Errorf("recovers=%v: cleanup start = %+v", recovers, st)
		}
		// cleanup started after the second attempt, not between the two.
		j.mu.Lock()
		last := -1
		for i, l := range j.log {
			if l == "end flaky" {
				last = i
			}
		}
		j.mu.Unlock()
		if ic := j.index("start cleanup"); ic < last {
			t.Errorf("recovers=%v: cleanup started before flaky settled: %v", recovers, j.log)
		}
	}
}

// Scenario "Wait for a person": the all_done task stays Pending and the run
// ends needs_human; it runs after the person's decision.
func TestAllDoneWaitsForPerson(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"human","reason":"look"}`}}
	})
	w := parseWF(t, `
  - {id: review, `+agentTask+`, verdict: required}
  - {id: cleanup, executor: shell, command: "true", depends_on: [review], trigger_rule: all_done}
`)
	id := engine.NewRunID(time.Now())
	res, err := e.both(ex).Run(context.Background(), id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.NeedsHuman, "cleanup": runmodel.Pending})
	res, err = e.both(ex).Resume(context.Background(), id, engine.Decisions{Reject: []string{"review"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("after reject: res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.Failed, "cleanup": runmodel.Succeeded})
}

// An interrupted dependency is not settled either: the all_done task waits
// for the operator's decision.
func TestAllDoneWaitsForInterrupted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	w := wf(t, 1, "id: a", "id: cleanup, depends_on: [a], trigger_rule: all_done")
	id := crash(t, e, w, &ran)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunInterrupted {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted, "cleanup": runmodel.Pending})
	if n := len(e.attempts(id, "cleanup")); n != 0 {
		t.Errorf("cleanup ran %d times", n)
	}
}

// Scenario "Cleanup fails after success".
func TestFailedCleanupFailsRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "cleanup" {
			return fail()
		}
		return ok()
	})
	id, res, _ := run(t, e, ex, wf(t, 1, "id: implement", "id: cleanup, depends_on: [implement], trigger_rule: all_done"))
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Succeeded, "cleanup": runmodel.Failed})
	if st := e.starts(id, "cleanup"); len(st) != 1 || st[0].Deps["implement"] != "succeeded" {
		t.Errorf("cleanup start = %+v", st)
	}
}

// Scenario "Cleanup after Ctrl-C": implement is stopped and cancelled, the
// finalizer runs to its end under a context the cancellation does not
// stop, and the run ends cancelled.
func TestFinalizerRunsAfterCancel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var j journal
	started := make(chan struct{})
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		j.add("start " + r.TaskID)
		defer j.add("end " + r.TaskID)
		switch r.TaskID {
		case "implement":
			close(started)
			<-ctx.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		case "teardown":
			select {
			case <-ctx.Done():
				return executor.Result{Outcome: executor.OutcomeCancelled, Error: "finalizer stopped"}
			case <-time.After(100 * time.Millisecond):
			}
		}
		return ok()
	})
	go func() { <-started; cancel() }()
	w := wf(t, 2, "id: setup", "id: implement, depends_on: [setup]", "id: test, depends_on: [implement]",
		"id: teardown, depends_on: [setup, implement], always_run: true")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"setup": runmodel.Succeeded, "implement": runmodel.Cancelled,
		"test": runmodel.Cancelled, "teardown": runmodel.Succeeded})
	j.before(t, "end implement", "start teardown")
	st := e.starts(id, "teardown")
	if len(st) != 1 || !st[0].Cancelling || st[0].Deps["implement"] != "cancelled" || st[0].Deps["setup"] != "succeeded" {
		t.Errorf("teardown start = %+v", st)
	}
	if n := len(e.attempts(id, "test")); n != 0 {
		t.Errorf("test ran %d times", n)
	}
}

// During a cancellation a finalizer starts only once every other attempt
// has stopped, even one it does not depend on.
func TestFinalizerWaitsForStoppingAttempts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var j journal
	var both sync.WaitGroup
	both.Add(2)
	go func() { both.Wait(); cancel() }()
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		j.add("start " + r.TaskID)
		defer j.add("end " + r.TaskID)
		switch r.TaskID {
		case "gate":
			both.Done()
			<-ctx.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		case "slow":
			both.Done()
			<-ctx.Done()
			time.Sleep(150 * time.Millisecond) // stopping takes a while
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		return ok()
	})
	w := wf(t, 3, "id: gate", "id: slow", "id: teardown, depends_on: [gate], always_run: true")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"teardown": runmodel.Succeeded})
	j.before(t, "end slow", "start teardown")
}

// A finalizer that fails transiently during a cancellation is retried
// within its own max_attempts and retry_delay.
func TestFinalizerRetriedDuringCancel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var tries atomic.Int32
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		switch r.TaskID {
		case "implement":
			cancel()
			<-ctx.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		case "teardown":
			if tries.Add(1) == 1 {
				return fail()
			}
		}
		return ok()
	})
	w := wf(t, 1, "id: implement", "id: teardown, depends_on: [implement], always_run: true, max_attempts: 2, retry_delay: 20ms")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Cancelled, "teardown": runmodel.Succeeded})
	if n := len(e.attempts(id, "teardown")); n != 2 {
		t.Errorf("teardown attempts = %d, want 2", n)
	}
}

// A finalizer already running when the run is cancelled is not stopped.
func TestRunningFinalizerSurvivesCancel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var both sync.WaitGroup
	both.Add(2)
	go func() { both.Wait(); cancel() }()
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		both.Done()
		if r.TaskID == "watch" {
			time.Sleep(100 * time.Millisecond)
			if ctx.Err() != nil {
				return executor.Result{Outcome: executor.OutcomeCancelled}
			}
			return ok()
		}
		<-ctx.Done()
		return executor.Result{Outcome: executor.OutcomeCancelled}
	})
	w := wf(t, 2, "id: work", "id: watch, always_run: true")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"work": runmodel.Cancelled, "watch": runmodel.Succeeded})
}

// Scenario "Finalizer waiting on a person": its dependency cannot settle
// before the run ends, so the finalizer is cancelled without running.
func TestFinalizerWaitingOnPersonCancelled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var id string
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		switch r.TaskID {
		case "review":
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"human"}`}}
		case "slow":
			// Cancel once review waits for a person.
			for e.states(id)["review"] != runmodel.NeedsHuman {
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			<-ctx.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		return ok()
	})
	w := parseWF(t, `
  - {id: review, `+agentTask+`}
  - {id: slow, executor: shell, command: x}
  - {id: teardown, executor: shell, command: x, depends_on: [review], always_run: true}
`)
	id = engine.NewRunID(time.Now())
	res, err := e.both(ex).Run(ctx, id, w, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// needs_human outranks cancelled (finalStatus), as before.
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res=%+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.NeedsHuman, "slow": runmodel.Cancelled, "teardown": runmodel.Cancelled})
	if n := len(e.attempts(id, "teardown")); n != 0 {
		t.Errorf("teardown ran %d times", n)
	}
	if evs := e.events(id, "teardown", "task.cancelled"); len(evs) != 1 || !strings.Contains(evs[0], "dependency_awaits_operator") {
		t.Errorf("teardown events = %v", evs)
	}
}

// Scenario "Retry before the cleanup ran": the cleanup waits for the new
// attempt of the interrupted task to settle.
func TestResumeRetryBeforeCleanupRan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	w := wf(t, 1, "id: a", "id: cleanup, depends_on: [a], trigger_rule: all_done")
	id := crash(t, e, w, &ran)
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running, "cleanup": runmodel.Pending})
	var j journal
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		j.add("start " + r.TaskID)
		defer j.add("end " + r.TaskID)
		if r.TaskID == "a" {
			return fail()
		}
		return ok()
	})
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "cleanup": runmodel.Succeeded})
	j.before(t, "end a", "start cleanup")
}

// Scenario "Retry after the cleanup ran": the cleanup is not run again
// (design D5).
func TestResumeRetryAfterCleanupRan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var fixed atomic.Bool
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "implement" && !fixed.Load() {
			return fail()
		}
		return ok()
	})
	w := wf(t, 1, "id: implement", "id: cleanup, depends_on: [implement], trigger_rule: all_done",
		"id: after, depends_on: [implement]")
	id, res, _ := run(t, e, ex, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Failed, "cleanup": runmodel.Succeeded, "after": runmodel.Blocked})
	fixed.Store(true)
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Retry: []string{"implement"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Succeeded, "cleanup": runmodel.Succeeded, "after": runmodel.Succeeded})
	if n := len(e.attempts(id, "cleanup")); n != 1 {
		t.Errorf("cleanup ran %d times, want 1", n)
	}
	if n := len(e.attempts(id, "implement")); n != 2 {
		t.Errorf("implement attempts = %d, want 2", n)
	}
}

// Scenario "Finalizer already ran": resuming a cancelled run runs the
// cancelled tasks again, and not the finalizer.
func TestResumeCancelledRunDoesNotRepeatFinalizer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelled atomic.Bool
	ex := fakeExec(func(c context.Context, r executor.Request) executor.Result {
		if r.TaskID == "implement" && !cancelled.Load() {
			cancelled.Store(true)
			cancel()
			<-c.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		return ok()
	})
	w := wf(t, 1, "id: implement", "id: test, depends_on: [implement]",
		"id: teardown, depends_on: [implement], always_run: true")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Cancelled, "test": runmodel.Cancelled, "teardown": runmodel.Succeeded})
	res, err = e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Succeeded, "test": runmodel.Succeeded, "teardown": runmodel.Succeeded})
	if n := len(e.attempts(id, "teardown")); n != 1 {
		t.Errorf("teardown ran %d times, want 1", n)
	}
}

// Scenario "Older binary": a binary that does not know the fields decodes
// the snapshot without them, which is the default rule; the cleanup is
// then blocked, so it does less than the workflow allows, never more.
// Simulated by dropping the fields as such a decoder does.
func TestWithoutTriggerRuleCleanupIsBlocked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "implement" {
			return fail()
		}
		return ok()
	})
	w := wf(t, 1, "id: implement", "id: cleanup, depends_on: [implement], always_run: true")
	for i := range w.Tasks {
		w.Tasks[i].TriggerRule, w.Tasks[i].AlwaysRun = "", false
	}
	id, res, _ := run(t, e, ex, w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"implement": runmodel.Failed, "cleanup": runmodel.Blocked})
}
