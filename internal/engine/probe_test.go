package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The done_if probe of an interrupted task.

const doneIf = "done_if: {command: probe}"

// probing is a fake shell executor that tells a task's command from its
// done_if probe (the command "probe"). A probe never reports a process.
type probing struct {
	task  func(context.Context, executor.Request) executor.Result
	probe func(context.Context, executor.Request) executor.Result
}

func (p probing) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	if req.Config[workflow.ConfigCommand] == "probe" {
		if req.Started != nil || req.Sandbox != nil {
			return executor.Result{}, errors.New("a probe was given a process callback or a sandbox")
		}
		return unstartedExec(p.probe).Execute(ctx, req)
	}
	return fakeExec(p.task).Execute(ctx, req)
}

func exit(n int) executor.Result {
	if n == 0 {
		return executor.Result{Outcome: executor.OutcomeSucceeded, ExitCode: &n}
	}
	return executor.Result{Outcome: executor.OutcomeFailed, ExitCode: &n}
}

// answers is a probe that gives the same exit status every time and counts
// its calls.
func answers(calls *atomic.Int32, status int) func(context.Context, executor.Request) executor.Result {
	return func(context.Context, executor.Request) executor.Result { calls.Add(1); return exit(status) }
}

// counting is a task command that succeeds and counts its runs per task.
type counting struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *counting) run(_ context.Context, r executor.Request) executor.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[r.TaskID]++
	return ok()
}

func (c *counting) of(task string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[task]
}

// hooked wraps the test store with a hook after each stored transition and
// a failure of RecordProbe.
type hooked struct {
	*flaky
	after      func(runmodel.Transition)
	failRecord atomic.Bool
}

func (h *hooked) Transition(ctx context.Context, t runmodel.Transition) (int64, error) {
	id, err := h.flaky.Transition(ctx, t)
	if err == nil && h.after != nil {
		h.after(t)
	}
	return id, err
}

func (h *hooked) RecordProbe(ctx context.Context, runID, taskID string, p runmodel.AttemptProbe, detail map[string]any, at time.Time) error {
	if h.failRecord.Load() {
		return errors.New("injected storage failure")
	}
	return h.flaky.RecordProbe(ctx, runID, taskID, p, detail, at)
}

func (e *env) hooked(ex engine.Executor, h *hooked) *engine.Engine {
	h.flaky = e.store
	return newEngine(h, map[string]engine.Executor{"shell": ex}, e.stateDir, nil)
}

func probeLogs(e *env, runID string) []string {
	m, _ := filepath.Glob(filepath.Join(e.stateDir, "runs", runID, "logs", "*.done-if.*"))
	return m
}

// Adoption. The interrupted task is adopted without
// another attempt, its attempt keeps the unknown outcome and gets no
// anchor, and its dependent runs after the probe was reported.
func TestProbeAdopts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, "+doneIf, "id: after, depends_on: [a]"), &ran)

	var calls atomic.Int32
	var cmds counting
	var order []string
	var mu sync.Mutex
	ex := probing{
		task: func(ctx context.Context, r executor.Request) executor.Result {
			mu.Lock()
			order = append(order, "run "+r.TaskID)
			mu.Unlock()
			return cmds.run(ctx, r)
		},
		probe: func(_ context.Context, r executor.Request) executor.Result {
			calls.Add(1)
			if r.TaskID != "a" || r.Attempt != 1 || r.NotesDir == "" || r.ArtifactDir != "" {
				t.Errorf("probe request: task %s attempt %d notes %q artifacts %q", r.TaskID, r.Attempt, r.NotesDir, r.ArtifactDir)
			}
			return exit(0)
		},
	}
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{OnProbe: func(p engine.ProbeOutcome) {
		mu.Lock()
		order = append(order, "probe "+p.Task+" "+p.Result)
		mu.Unlock()
	}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if calls.Load() != 1 || cmds.of("a") != 0 || cmds.of("after") != 1 {
		t.Errorf("probe ran %d times, a %d, after %d", calls.Load(), cmds.of("a"), cmds.of("after"))
	}
	if strings.Join(order, ", ") != "probe a done, run after" {
		t.Errorf("order: %v", order)
	}
	if len(res.Probes) != 1 || res.Probes[0] != (engine.ProbeOutcome{Task: "a", Attempt: 1, Result: runmodel.ProbeDone}) {
		t.Errorf("probes: %+v", res.Probes)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "after": runmodel.Succeeded})
	atts := e.attempts(id, "a")
	if len(atts) != 1 || atts[0].Outcome != executor.OutcomeUnknown || atts[0].TreeSHA256 != "" || atts[0].CommitSHA != "" {
		t.Fatalf("attempts: %+v", atts)
	}
	p := atts[0].Probe
	if p == nil || p.Result != runmodel.ProbeDone || p.ExitCode == nil || *p.ExitCode != 0 || p.Command != "probe" || len(p.ID) != 32 || p.RetryGranted {
		t.Fatalf("probe record: %+v", p)
	}
	ad := e.events(id, "a", runmodel.EventAdopted)
	if len(ad) != 1 || !strings.Contains(ad[0], `"reason":"done_if"`) || !strings.Contains(ad[0], `"id":"`+p.ID+`"`) ||
		!strings.Contains(ad[0], `"attempt":1`) || strings.Contains(ad[0], "tree_sha256") || strings.Contains(ad[0], "commit") {
		t.Errorf("task.adopted: %v", ad)
	}
	if n := len(e.events(id, "a", runmodel.EventProbed)); n != 0 {
		t.Errorf("%d task.probed events for an adoption", n)
	}
}

// Probe that says not done changes nothing. The task
// waits for the operator as before, an independent task still runs, and a
// later resume whose probe passes adopts.
func TestProbeNotDoneWaitsForOperator(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, "+doneIf, "id: other", "id: after, depends_on: [a]"), &ran)

	var calls atomic.Int32
	var cmds counting
	eng := e.engine(probing{task: cmds.run, probe: answers(&calls, 1)})
	res, err := eng.Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 || res.Awaiting[0] != "a" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted, "other": runmodel.Succeeded, "after": runmodel.Pending})
	if cmds.of("a") != 0 || cmds.of("other") != 1 {
		t.Errorf("a ran %d times, other %d", cmds.of("a"), cmds.of("other"))
	}
	a := e.attempts(id, "a")[0]
	if a.Probe == nil || a.Probe.Result != runmodel.ProbeNotDone || *a.Probe.ExitCode != 1 || a.Probe.RetryGranted {
		t.Fatalf("probe record: %+v", a.Probe)
	}
	first := a.Probe.ID
	if pr := e.events(id, "a", runmodel.EventProbed); len(pr) != 1 || !strings.Contains(pr[0], `"result":"not_done"`) {
		t.Errorf("task.probed: %v", pr)
	}
	if len(res.Probes) != 1 || res.Probes[0].Result != runmodel.ProbeNotDone {
		t.Errorf("probes: %+v", res.Probes)
	}

	// The effect arrives; the next resume asks again and adopts.
	eng = e.engine(probing{task: cmds.run, probe: answers(&calls, 0)})
	res, err = eng.Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("second resume: res=%+v err=%v", res, err)
	}
	a = e.attempts(id, "a")[0]
	if calls.Load() != 2 || cmds.of("a") != 0 || cmds.of("after") != 1 || a.Probe.Result != runmodel.ProbeDone || a.Probe.ID == first {
		t.Errorf("probe ran %d times, a %d, after %d, record %+v", calls.Load(), cmds.of("a"), cmds.of("after"), a.Probe)
	}
}

// Automatic retry only after an answer of not done.
func TestProbeGrantsRetryOnlyAfterNotDone(t *testing.T) {
	t.Parallel()
	task := "id: a, retry_safe: true, max_attempts: 2, " + doneIf
	t.Run("not done", func(t *testing.T) {
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, task), &ran)
		var calls atomic.Int32
		var cmds counting
		res, err := e.engine(probing{task: cmds.run, probe: answers(&calls, 1)}).Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 1 || cmds.of("a") != 1 {
			t.Fatalf("res=%+v err=%v probes=%d runs=%d", res, err, calls.Load(), cmds.of("a"))
		}
		atts := e.attempts(id, "a")
		if len(atts) != 2 || atts[0].Probe == nil || !atts[0].Probe.RetryGranted || atts[1].Outcome != executor.OutcomeSucceeded {
			t.Fatalf("attempts: %+v", atts)
		}
		granted := false
		for _, p := range e.events(id, "a", "task.pending") {
			granted = granted || (strings.Contains(p, `"after_probe":"`+atts[0].Probe.ID+`"`) && strings.Contains(p, `"reason":"retry_safe"`))
		}
		if !granted {
			t.Errorf("no task.pending names the probe: %v", e.events(id, "a", "task.pending"))
		}
	})
	for name, probe := range map[string]executor.Result{
		"exit 127":  exit(127),
		"timed out": {Outcome: executor.OutcomeTimeout},
		"no start":  {Outcome: executor.OutcomeInfraError, Error: "cannot start"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var ran atomic.Int32
			id := crash(t, e, wf(t, 1, task), &ran)
			var cmds counting
			ex := probing{task: cmds.run, probe: func(context.Context, executor.Request) executor.Result { return probe }}
			res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
			if err != nil || res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 || cmds.of("a") != 0 {
				t.Fatalf("res=%+v err=%v runs=%d", res, err, cmds.of("a"))
			}
			a := e.attempts(id, "a")[0]
			if a.Probe == nil || a.Probe.Result != runmodel.ProbeUndetermined || a.Probe.Error == "" || a.Probe.RetryGranted {
				t.Fatalf("probe record: %+v", a.Probe)
			}
			if res.Probes[0].Reason != a.Probe.Error {
				t.Errorf("reported reason %q, stored %q", res.Probes[0].Reason, a.Probe.Error)
			}
			e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted})
		})
	}
}

// When the probe does not run.
func TestProbeDoesNotRun(t *testing.T) {
	t.Parallel()
	never := func(t *testing.T) func(context.Context, executor.Request) executor.Result {
		return func(context.Context, executor.Request) executor.Result {
			t.Error("the probe ran")
			return exit(0)
		}
	}
	t.Run("operator retries", func(t *testing.T) {
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a, "+doneIf), &ran)
		var cmds counting
		res, err := e.engine(probing{task: cmds.run, probe: never(t)}).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
		if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 1 || len(res.Probes) != 0 || len(probeLogs(e, id)) != 0 {
			t.Fatalf("res=%+v err=%v runs=%d", res, err, cmds.of("a"))
		}
	})
	t.Run("operator fails", func(t *testing.T) {
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a, "+doneIf), &ran)
		var cmds counting
		res, err := e.engine(probing{task: cmds.run, probe: never(t)}).Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
		if err != nil || res.Status != runmodel.RunFailed || cmds.of("a") != 0 {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("attempt never started", func(t *testing.T) {
		e := newEnv(t)
		w := wf(t, 1, "id: a, "+doneIf)
		ex := unstartedExec(func(context.Context, executor.Request) executor.Result {
			e.store.set(func(runmodel.Transition) bool { return true })
			return ok()
		})
		id, _, err := run(t, e, ex, w)
		if err == nil {
			t.Fatal("expected orchestration error")
		}
		e.store.set(nil)
		var cmds counting
		res, err := e.engine(probing{task: cmds.run, probe: never(t)}).Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 1 {
			t.Fatalf("res=%+v err=%v runs=%d", res, err, cmds.of("a"))
		}
		if atts := e.attempts(id, "a"); len(atts) != 2 || !atts[0].NotStarted || atts[0].Probe != nil {
			t.Fatalf("attempts: %+v", atts)
		}
	})
	t.Run("failed attempt retried", func(t *testing.T) {
		e := newEnv(t)
		var n atomic.Int32
		ex := probing{probe: never(t), task: func(context.Context, executor.Request) executor.Result {
			if n.Add(1) == 1 {
				return fail()
			}
			return ok()
		}}
		id, res, err := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 2, "+doneIf))
		if err != nil || res.Status != runmodel.RunSucceeded || n.Load() != 2 || len(probeLogs(e, id)) != 0 {
			t.Fatalf("res=%+v err=%v runs=%d", res, err, n.Load())
		}
	})
}

// Adopted task is settled on resume. A later resume neither
// probes nor runs it, and refuses --retry for it.
func TestAdoptedTaskIsSettled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, "+doneIf, "id: f, depends_on: [a]"), &ran)
	var calls atomic.Int32
	failing := true
	var cmds counting
	ex := probing{probe: answers(&calls, 0), task: func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID == "f" && failing {
			return fail()
		}
		return cmds.run(ctx, r)
	}}
	eng := e.engine(ex)
	if res, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("--retry of an adopted task: %v", err)
	}
	failing = false
	res, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"f"}})
	if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 1 || cmds.of("a") != 0 || len(res.Probes) != 0 {
		t.Fatalf("res=%+v err=%v probes=%d runs=%d", res, err, calls.Load(), cmds.of("a"))
	}
	if n := len(e.events(id, "a", runmodel.EventAdopted)); n != 1 {
		t.Errorf("%d task.adopted events", n)
	}
}

// A granted retry does not outlive its resume. The
// resume that granted the retry dies before the new attempt exists; the
// effect arrives; the next resume takes the grant back, asks again and
// adopts, so the command ran once.
func TestGrantLapsesAfterCrash(t *testing.T) {
	t.Parallel()
	task := "id: a, retry_safe: true, max_attempts: 2, " + doneIf
	crashAfterGrant := func(t *testing.T, e *env, cmds *counting, calls *atomic.Int32) string {
		t.Helper()
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, task), &ran)
		e.store.set(func(tr runmodel.Transition) bool { return tr.To == runmodel.Running })
		if _, err := e.engine(probing{task: cmds.run, probe: answers(calls, 1)}).Resume(context.Background(), id, engine.Decisions{}); err == nil {
			t.Fatal("expected the injected failure")
		}
		e.store.set(nil)
		e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Pending})
		if a := e.attempts(id, "a"); len(a) != 1 || !a[0].Probe.RetryGranted {
			t.Fatalf("attempts after the crash: %+v", a)
		}
		return id
	}
	t.Run("adopted by the next resume", func(t *testing.T) {
		e := newEnv(t)
		var cmds counting
		var calls atomic.Int32
		id := crashAfterGrant(t, e, &cmds, &calls)
		res, err := e.engine(probing{task: cmds.run, probe: answers(&calls, 0)}).Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 0 || calls.Load() != 2 {
			t.Fatalf("res=%+v err=%v runs=%d probes=%d", res, err, cmds.of("a"), calls.Load())
		}
		back := e.events(id, "a", "task.interrupted")
		if last := back[len(back)-1]; !strings.Contains(last, `"reason":"probed_retry_not_started"`) || !strings.Contains(last, `"probed_attempt":1`) {
			t.Errorf("task.interrupted: %v", back)
		}
		if a := e.attempts(id, "a"); len(a) != 1 || a[0].Probe.RetryGranted || a[0].Probe.Result != runmodel.ProbeDone {
			t.Fatalf("attempts: %+v", a)
		}
	})
	t.Run("still not done", func(t *testing.T) {
		e := newEnv(t)
		var cmds counting
		var calls atomic.Int32
		id := crashAfterGrant(t, e, &cmds, &calls)
		res, err := e.engine(probing{task: cmds.run, probe: answers(&calls, 1)}).Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 1 || calls.Load() != 2 {
			t.Fatalf("res=%+v err=%v runs=%d probes=%d", res, err, cmds.of("a"), calls.Load())
		}
	})
	for _, decision := range []string{"retry", "fail"} {
		t.Run("operator decides: "+decision, func(t *testing.T) {
			e := newEnv(t)
			var cmds counting
			var calls atomic.Int32
			id := crashAfterGrant(t, e, &cmds, &calls)
			d := engine.Decisions{Retry: []string{"a"}}
			want, runs := runmodel.RunSucceeded, 1
			if decision == "fail" {
				d, want, runs = engine.Decisions{Fail: []string{"a"}}, runmodel.RunFailed, 0
			}
			res, err := e.engine(probing{task: cmds.run, probe: answers(&calls, 0)}).Resume(context.Background(), id, d)
			if err != nil || res.Status != want || cmds.of("a") != runs || calls.Load() != 1 {
				t.Fatalf("res=%+v err=%v runs=%d probes=%d", res, err, cmds.of("a"), calls.Load())
			}
			if a := e.attempts(id, "a"); a[0].Probe.RetryGranted {
				t.Errorf("the decision left the grant on the record: %+v", a[0].Probe)
			}
		})
	}
}

// The retry's attempt was created and the orchestrator died before its
// process was recorded: the attempt ran nothing, so the attempt the probe
// is about is still the first one.
func TestGrantLapsesWhenRetryNeverStarted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   int // of the probe in the last resume
		runs     int
		attempts int
	}{{"adopted from attempt 1", 0, 0, 2}, {"still not done", 1, 1, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			var ran atomic.Int32
			id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2, "+doneIf), &ran)
			// Attempt 2 is launched and the orchestrator dies before the
			// program's process is recorded.
			dying := unstartedExec(func(_ context.Context, r executor.Request) executor.Result {
				if r.Config[workflow.ConfigCommand] == "probe" {
					return exit(1)
				}
				e.store.set(func(runmodel.Transition) bool { return true })
				return ok()
			})
			if _, err := e.engine(dying).Resume(context.Background(), id, engine.Decisions{}); err == nil {
				t.Fatal("expected the injected failure")
			}
			e.store.set(nil)
			e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})

			var cmds counting
			ex := probing{task: cmds.run, probe: func(_ context.Context, r executor.Request) executor.Result {
				if r.Attempt != 1 {
					t.Errorf("probe for attempt %d, want 1", r.Attempt)
				}
				return exit(tc.status)
			}}
			res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
			if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != tc.runs {
				t.Fatalf("res=%+v err=%v runs=%d", res, err, cmds.of("a"))
			}
			atts := e.attempts(id, "a")
			if len(atts) != tc.attempts || !atts[1].NotStarted || atts[1].Probe != nil || atts[0].Probe == nil {
				t.Fatalf("attempts: %+v", atts)
			}
			if got := runmodel.ProbedAttempt(atts[:2]); got == nil || got.N != 1 {
				t.Errorf("probed attempt: %+v", got)
			}
		})
	}
}

// crashBoth leaves tasks a and b Running: both commands started, and no
// result was stored.
func crashBoth(t *testing.T, e *env, a, b string) string {
	t.Helper()
	var started sync.WaitGroup
	started.Add(2)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result {
		started.Done()
		started.Wait()
		e.store.set(func(runmodel.Transition) bool { return true })
		return ok()
	})
	id, _, err := run(t, e, ex, wf(t, 2, a, b))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running, "b": runmodel.Running})
	return id
}

// Ctrl-C during the first of two probes stops it and starts no other; no
// retry is granted, also not to a finalizer; the next resume probes both.
func TestCancelDuringProbe(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := crashBoth(t, e, "id: a, retry_safe: true, max_attempts: 2, "+doneIf, "id: b, retry_safe: true, always_run: true, max_attempts: 2, "+doneIf)
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	var cmds counting
	ex := probing{task: cmds.run, probe: func(pctx context.Context, _ executor.Request) executor.Result {
		calls.Add(1)
		cancel()
		<-pctx.Done()
		return executor.Result{Outcome: executor.OutcomeCancelled}
	}}
	res, err := e.engine(ex).Resume(ctx, id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if calls.Load() != 1 || cmds.of("a") != 0 || cmds.of("b") != 0 {
		t.Errorf("probes %d, a ran %d, b ran %d", calls.Load(), cmds.of("a"), cmds.of("b"))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted, "b": runmodel.Interrupted})
	if a := e.attempts(id, "a")[0]; a.Probe == nil || a.Probe.Result != runmodel.ProbeUndetermined || a.Probe.Error != "cancelled" {
		t.Errorf("probe of a: %+v", a.Probe)
	}
	if b := e.attempts(id, "b")[0]; b.Probe != nil {
		t.Errorf("b was probed: %+v", b.Probe)
	}
	for _, typ := range []string{"task.pending", "task.cancelled"} {
		if evs := e.events(id, "a", typ); len(evs) != 0 {
			t.Errorf("%s after a cancelled probe: %v", typ, evs)
		}
	}

	calls.Store(0)
	res, err = e.engine(probing{task: cmds.run, probe: answers(&calls, 0)}).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 2 || cmds.of("a")+cmds.of("b") != 0 {
		t.Fatalf("next resume: res=%+v err=%v probes=%d", res, err, calls.Load())
	}
}

// The resume is cancelled after the grant was stored and before the
// scheduler starts: the granted task does not start, finalizer or not,
// while a finalizer without a grant still runs. The next resume takes the
// grant back and probes again.
func TestCancelledResumeDoesNotUseGrant(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, always_run: true, max_attempts: 2, "+doneIf, "id: fin, always_run: true"), &ran)
	ctx, cancel := context.WithCancel(context.Background())
	h := &hooked{after: func(tr runmodel.Transition) {
		if tr.Detail["after_probe"] != nil {
			cancel()
		}
	}}
	var calls atomic.Int32
	var cmds counting
	res, err := e.hooked(probing{task: cmds.run, probe: answers(&calls, 1)}, h).Resume(ctx, id, engine.Decisions{})
	if err != nil {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if cmds.of("a") != 0 || cmds.of("fin") != 1 {
		t.Errorf("a ran %d times, fin %d", cmds.of("a"), cmds.of("fin"))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "fin": runmodel.Succeeded})
	if c := e.events(id, "a", "task.cancelled"); len(c) != 1 || !strings.Contains(c[0], `"reason":"probe_grant_unused"`) {
		t.Errorf("task.cancelled: %v", c)
	}

	res, err = e.engine(probing{task: cmds.run, probe: answers(&calls, 0)}).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 0 || calls.Load() != 2 {
		t.Fatalf("next resume: res=%+v err=%v runs=%d probes=%d", res, err, cmds.of("a"), calls.Load())
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded})
}

// The same cancellation after an operator's --retry: what the operator
// ordered is not a grant, and the finalizer still runs.
func TestCancelledResumeRunsOperatorRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, always_run: true, "+doneIf), &ran)
	ctx, cancel := context.WithCancel(context.Background())
	h := &hooked{after: func(tr runmodel.Transition) {
		if tr.To == runmodel.Pending {
			cancel()
		}
	}}
	var cmds counting
	ex := probing{task: cmds.run, probe: func(context.Context, executor.Request) executor.Result {
		t.Error("the probe ran")
		return exit(0)
	}}
	if _, err := e.hooked(ex, h).Resume(ctx, id, engine.Decisions{Retry: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if cmds.of("a") != 1 {
		t.Errorf("a ran %d times, want 1", cmds.of("a"))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded})
}

// cancelAtStart is an executor whose task attempts cancel the resume
// before they report their process: the last moment at which the grant can
// be taken back.
type cancelAtStart struct {
	cancel  context.CancelFunc
	probe   int
	refused *atomic.Int32
	ran     *atomic.Int32
}

func (c cancelAtStart) Execute(_ context.Context, req executor.Request) (executor.Result, error) {
	now := time.Now()
	if req.Config[workflow.ConfigCommand] == "probe" {
		r := exit(c.probe)
		r.StartedAt, r.FinishedAt = now, now
		return r, nil
	}
	c.cancel()
	if err := req.Started(executor.Process{PGID: 1}); err != nil {
		c.refused.Add(1)
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error(), NotStarted: true, StartedAt: now, FinishedAt: now}, nil
	}
	c.ran.Add(1)
	return executor.Result{Outcome: executor.OutcomeSucceeded, StartedAt: now, FinishedAt: now}, nil
}

// The resume is cancelled after the granted attempt was launched and
// before its process is recorded: the callback refuses, the program is not
// released, and the attempt does not count. A finalizer without a grant
// starts all the same.
func TestGrantRefusedAtStart(t *testing.T) {
	t.Parallel()
	for _, alwaysRun := range []bool{false, true} {
		name := "task"
		opts := ""
		if alwaysRun {
			name, opts = "finalizer", "always_run: true, "
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var crashed atomic.Int32
			id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2, "+opts+doneIf), &crashed)
			ctx, cancel := context.WithCancel(context.Background())
			var refused, ran atomic.Int32
			res, err := e.engine(cancelAtStart{cancel: cancel, probe: 1, refused: &refused, ran: &ran}).Resume(ctx, id, engine.Decisions{})
			if err != nil {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			if refused.Load() != 1 || ran.Load() != 0 {
				t.Fatalf("refused %d, ran %d", refused.Load(), ran.Load())
			}
			e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled})
			atts := e.attempts(id, "a")
			if len(atts) != 2 || atts[1].PGID != 0 || !atts[1].NotStarted {
				t.Fatalf("attempts: %+v", atts)
			}
			if c := e.events(id, "a", "task.cancelled"); len(c) != 1 || !strings.Contains(c[0], `"reason":"probe_grant_unused"`) {
				t.Errorf("task.cancelled: %v", c)
			}

			// The next resume asks about attempt 1 again; still not done,
			// the task runs once, within the limit raised for the attempt
			// that ran nothing.
			var cmds counting
			ex := probing{task: cmds.run, probe: func(_ context.Context, r executor.Request) executor.Result {
				if r.Attempt != 1 {
					t.Errorf("probe for attempt %d, want 1", r.Attempt)
				}
				return exit(1)
			}}
			res, err = e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
			if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 1 {
				t.Fatalf("next resume: res=%+v err=%v runs=%d", res, err, cmds.of("a"))
			}
		})
	}
	t.Run("finalizer without a grant", func(t *testing.T) {
		e := newEnv(t)
		var crashed atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, always_run: true, max_attempts: 2"), &crashed)
		ctx, cancel := context.WithCancel(context.Background())
		var refused, ran atomic.Int32
		if _, err := e.engine(cancelAtStart{cancel: cancel, refused: &refused, ran: &ran}).Resume(ctx, id, engine.Decisions{}); err != nil {
			t.Fatal(err)
		}
		if refused.Load() != 0 || ran.Load() != 1 {
			t.Fatalf("refused %d, ran %d", refused.Load(), ran.Load())
		}
	})
}

// A retry that started and was interrupted is probed for its own attempt:
// whether its program ran is not known.
func TestInterruptedRetryIsProbedForItsAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 3, "+doneIf), &ran)
	// Attempt 2 starts (its process is recorded) and the orchestrator dies.
	dying := probing{probe: func(context.Context, executor.Request) executor.Result { return exit(1) },
		task: func(context.Context, executor.Request) executor.Result {
			e.store.set(func(runmodel.Transition) bool { return true })
			return ok()
		}}
	if _, err := e.engine(dying).Resume(context.Background(), id, engine.Decisions{}); err == nil {
		t.Fatal("expected the injected failure")
	}
	e.store.set(nil)
	var cmds counting
	ex := probing{task: cmds.run, probe: func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt != 2 {
			t.Errorf("probe for attempt %d, want 2", r.Attempt)
		}
		return exit(0)
	}}
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if atts := e.attempts(id, "a"); len(atts) != 2 || atts[1].Probe == nil || atts[1].Probe.Result != runmodel.ProbeDone {
		t.Fatalf("attempts: %+v", atts)
	}
}

// A resume that dies between the probe and the storing of its result
// leaves nothing behind: the next one probes again and adopts once.
func TestProbeCrashSafety(t *testing.T) {
	t.Parallel()
	t.Run("before the adoption", func(t *testing.T) {
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a, "+doneIf), &ran)
		var calls atomic.Int32
		eng := e.engine(probing{task: (&counting{}).run, probe: answers(&calls, 0)})
		e.store.set(func(tr runmodel.Transition) bool { return tr.Event == runmodel.EventAdopted })
		if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err == nil {
			t.Fatal("expected the injected failure")
		}
		e.store.set(nil)
		e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted})
		if a := e.attempts(id, "a")[0]; a.Probe != nil {
			t.Fatalf("a probe record without its event: %+v", a.Probe)
		}
		res, err := eng.Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 2 {
			t.Fatalf("res=%+v err=%v probes=%d", res, err, calls.Load())
		}
		if n := len(e.events(id, "a", runmodel.EventAdopted)); n != 1 {
			t.Errorf("%d task.adopted events", n)
		}
		if n := len(probeLogs(e, id)); n != 0 {
			// The fake writes no files; two starts would name four.
			t.Errorf("%d probe log files", n)
		}
	})
	t.Run("before the record", func(t *testing.T) {
		e := newEnv(t)
		var ran atomic.Int32
		id := crash(t, e, wf(t, 1, "id: a, "+doneIf), &ran)
		var calls atomic.Int32
		h := &hooked{}
		h.failRecord.Store(true)
		eng := e.hooked(probing{task: (&counting{}).run, probe: answers(&calls, 1)}, h)
		if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err == nil {
			t.Fatal("expected the injected failure")
		}
		h.failRecord.Store(false)
		res, err := eng.Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunInterrupted || calls.Load() != 2 || len(e.events(id, "a", runmodel.EventProbed)) != 1 {
			t.Fatalf("res=%+v err=%v probes=%d", res, err, calls.Load())
		}
	})
}

// leftRunning leaves task a Interrupted with a live process group that a
// --fail resume, cut short, let through. verified records the group's
// start time, so that it can be killed.
func leftRunning(t *testing.T, e *env, task string, verified bool) (id string, pgid int) {
	t.Helper()
	pgid = liveGroup(t)
	start := ""
	if verified {
		if start = proc.StartTime(pgid); start == "" {
			t.Skip("ps not available")
		}
	}
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		_ = r.Started(executor.Process{PGID: pgid, StartTime: start})
		e.store.set(func(runmodel.Transition) bool { return true })
		return ok()
	})
	id, _, err := run(t, e, ex, wf(t, 1, task))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(func(tr runmodel.Transition) bool { return tr.To == runmodel.Failed })
	if _, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}}); err == nil {
		t.Fatal("expected the injected failure")
	}
	e.store.set(nil)
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted})
	if a := e.attempts(id, "a")[0]; !a.LeftRunning {
		t.Fatalf("attempt not marked as left running: %+v", a)
	}
	return id, pgid
}

// The attempt a probe is about must have no process left: the stored flag
// says its processes were left running once, not that they still are.
func TestProbeAndProcessesLeftRunning(t *testing.T) {
	t.Parallel()
	t.Run("group has ended", func(t *testing.T) {
		e := newEnv(t)
		id, pgid := leftRunning(t, e, "id: a, "+doneIf, false)
		killAndWait(pgid)
		var calls atomic.Int32
		res, err := e.engine(probing{task: (&counting{}).run, probe: answers(&calls, 0)}).Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 1 {
			t.Fatalf("res=%+v err=%v probes=%d", res, err, calls.Load())
		}
	})
	t.Run("alive, killed on request", func(t *testing.T) {
		e := newEnv(t)
		id, pgid := leftRunning(t, e, "id: a, "+doneIf, true)
		var calls atomic.Int32
		ex := probing{task: (&counting{}).run, probe: func(context.Context, executor.Request) executor.Result {
			calls.Add(1)
			if proc.GroupAlive(pgid) {
				t.Error("the probe ran next to the attempt's processes")
			}
			return exit(0)
		}}
		res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{KillOrphans: true})
		if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 1 {
			t.Fatalf("res=%+v err=%v probes=%d", res, err, calls.Load())
		}
		if ad := e.events(id, "a", runmodel.EventAdopted); len(ad) != 1 || !strings.Contains(ad[0], "orphan_killed_pgid") {
			t.Errorf("task.adopted: %v", ad)
		}
	})
	t.Run("alive, task would not run again", func(t *testing.T) {
		e := newEnv(t)
		id, pgid := leftRunning(t, e, "id: a, "+doneIf, true)
		var skipped []engine.ProbeOutcome
		ex := probing{task: (&counting{}).run, probe: func(context.Context, executor.Request) executor.Result {
			t.Error("the probe ran next to the attempt's processes")
			return exit(0)
		}}
		res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{OnProbe: func(p engine.ProbeOutcome) { skipped = append(skipped, p) }})
		if err != nil || res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		if !proc.GroupAlive(pgid) {
			t.Error("the group was killed without --kill-orphans")
		}
		p := e.attempts(id, "a")[0].Probe
		if p == nil || p.Result != runmodel.ProbeUndetermined || p.Error != engine.ProbeSkippedLive || p.StdoutPath != "" || p.ExitCode != nil || len(p.ID) != 32 {
			t.Fatalf("probe record: %+v", p)
		}
		if len(skipped) != 1 || !skipped[0].Skipped || skipped[0].Reason != engine.ProbeSkippedLive {
			t.Errorf("reported: %+v", skipped)
		}
		if len(e.events(id, "a", runmodel.EventProbed)) != 1 || len(probeLogs(e, id)) != 0 {
			t.Errorf("events %v, logs %v", e.events(id, "a", runmodel.EventProbed), probeLogs(e, id))
		}
	})
	t.Run("alive, task would run again", func(t *testing.T) {
		e := newEnv(t)
		id, pgid := leftRunning(t, e, "id: a, retry_safe: true, max_attempts: 2, "+doneIf, false)
		ex := probing{task: (&counting{}).run, probe: func(context.Context, executor.Request) executor.Result {
			t.Error("the probe ran")
			return exit(1)
		}}
		_, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
		var oe *engine.OrphanError
		if !errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].PGID != pgid {
			t.Fatalf("err = %v, want the left group reported", err)
		}
	})
}

// The probe as a real command (design D5): the exit status mapping, the
// attempt's environment, its own log files for every start.
func TestProbeRealCommands(t *testing.T) {
	t.Parallel()
	real := func(e *env) *engine.Engine {
		return newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, e.stateDir, nil)
	}
	crashed := func(t *testing.T, e *env, doneIf string) string {
		t.Helper()
		var ran atomic.Int32
		return crash(t, e, wf(t, 1, "id: a, "+doneIf), &ran)
	}
	for _, tc := range []struct {
		name, doneIf, result, reason string
	}{
		{"exit 0", `done_if: {command: "echo out; echo err >&2"}`, runmodel.ProbeDone, ""},
		{"exit 1", `done_if: {command: "exit 1"}`, runmodel.ProbeNotDone, ""},
		{"exit 2", `done_if: {command: "exit 2"}`, runmodel.ProbeUndetermined, "exit 2"},
		{"not executable", `done_if: {command: "touch f && ./f"}`, runmodel.ProbeUndetermined, "exit 126"},
		{"missing program", `done_if: {command: "no-such-program-here"}`, runmodel.ProbeUndetermined, "exit 127"},
		{"killed", `done_if: {command: "kill -9 $$"}`, runmodel.ProbeUndetermined, "killed by signal"},
		{"timeout", `done_if: {command: "sleep 30", timeout: 1s}`, runmodel.ProbeUndetermined, "timed out"},
		{"attempt's environment", `done_if: {command: "test \"$GOGOL_ATTEMPT\" = 1 && test \"$GOGOL_ITERATION\" = 1 && test -d \"$GOGOL_ARTIFACT_DIR\" && test \"$GOGOL_TASK_ID\" = a"}`, runmodel.ProbeDone, ""},
		{"restricted env", `env: [], done_if: {command: "test -z \"$HOME\" && test -n \"$GOGOL_ATTEMPT\""}`, runmodel.ProbeDone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			id := crashed(t, e, tc.doneIf)
			res, err := real(e).Resume(context.Background(), id, engine.Decisions{})
			if err != nil {
				t.Fatal(err)
			}
			p := e.attempts(id, "a")[0].Probe
			if p == nil || p.Result != tc.result || p.Error != tc.reason {
				out, _ := os.ReadFile(filepath.Join(e.stateDir, p.StderrPath))
				t.Fatalf("probe record: %+v (res %+v)\n%s", p, res, out)
			}
			if want := filepath.Join("runs", id, "logs", "a.1.done-if."+p.ID+".stdout.log"); p.StdoutPath != want {
				t.Errorf("stdout path %q, want %q", p.StdoutPath, want)
			}
			if tc.name == "exit 0" {
				out, _ := os.ReadFile(filepath.Join(e.stateDir, p.StdoutPath))
				errOut, _ := os.ReadFile(filepath.Join(e.stateDir, p.StderrPath))
				if string(out) != "out\n" || string(errOut) != "err\n" {
					t.Errorf("logs: %q %q", out, errOut)
				}
			}
		})
	}
	// The resume is cancelled once the probe's command has started, not
	// after a fixed delay: under load the resume may not reach the probe
	// in time, and a resume cancelled before it probes records no probe.
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		started := filepath.Join(t.TempDir(), "probe-started")
		id := crashed(t, e, `done_if: {command: "touch `+started+`; sleep 30"}`)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			defer cancel()
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(started); err == nil {
					return
				}
			}
		}()
		start := time.Now()
		if _, err := real(e).Resume(ctx, id, engine.Decisions{}); err != nil {
			t.Fatal(err)
		}
		p := e.attempts(id, "a")[0].Probe
		if p == nil || p.Result != runmodel.ProbeUndetermined || p.Error != "cancelled" || time.Since(start) > 20*time.Second {
			t.Fatalf("probe record: %+v after %s", p, time.Since(start))
		}
	})
	t.Run("every start has its own files", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		id := crashed(t, e, `done_if: {command: "date +%s%N; echo $$; exit 1"}`)
		if _, err := real(e).Resume(context.Background(), id, engine.Decisions{}); err != nil {
			t.Fatal(err)
		}
		first := e.attempts(id, "a")[0].Probe
		before, err := os.ReadFile(filepath.Join(e.stateDir, first.StdoutPath))
		if err != nil || len(before) == 0 {
			t.Fatalf("first probe's output: %q %v", before, err)
		}
		if _, err := real(e).Resume(context.Background(), id, engine.Decisions{}); err != nil {
			t.Fatal(err)
		}
		second := e.attempts(id, "a")[0].Probe
		after, _ := os.ReadFile(filepath.Join(e.stateDir, first.StdoutPath))
		if second.ID == first.ID || second.StdoutPath == first.StdoutPath || string(after) != string(before) {
			t.Fatalf("first %+v, second %+v", first, second)
		}
		if n := len(probeLogs(e, id)); n != 4 {
			t.Errorf("%d probe log files, want 4", n)
		}
		if n := len(e.events(id, "a", runmodel.EventProbed)); n != 2 {
			t.Errorf("%d task.probed events, want 2", n)
		}
	})
}

// Adoption is not an anchored decision.
func TestAdoptionIsNotAnAnchor(t *testing.T) {
	t.Parallel()
	ev := func(seq int64, task, typ, payload string) runmodel.EventRecord {
		return runmodel.EventRecord{Seq: seq, TaskID: task, Type: typ, Payload: payload}
	}
	atts := map[string][]runmodel.AttemptRecord{
		"build":   {{N: 1, TreeSHA256: "t1"}},
		"publish": {{N: 1, Outcome: executor.OutcomeUnknown}},
	}
	adopted := ev(3, "publish", runmodel.EventAdopted, `{"attempt":1,"reason":"done_if"}`)
	t.Run("after a success", func(t *testing.T) {
		fa := runmodel.FinalAnchorOf([]runmodel.EventRecord{ev(1, "build", "task.succeeded", `{"attempt":1}`),
			ev(2, "publish", "task.interrupted", `{"attempt":1,"outcome":"unknown"}`), adopted}, atts)
		if fa == nil || fa.Task != "build" || fa.Tree != "t1" {
			t.Fatalf("final anchor: %+v", fa)
		}
	})
	t.Run("only adoptions", func(t *testing.T) {
		if fa := runmodel.FinalAnchorOf([]runmodel.EventRecord{adopted}, atts); fa != nil {
			t.Fatalf("final anchor: %+v", fa)
		}
	})
	for _, a := range runmodel.AnchorEvents([]runmodel.EventRecord{adopted}) {
		t.Errorf("an adoption is listed as an anchoring decision: %+v", a)
	}
}

// startThenCancel is an executor whose task attempts record their process
// and then find the resume cancelled before the program is released, as
// the start gate reports it: cancelled, and not started.
type startThenCancel struct {
	cancel context.CancelFunc
	probe  int
}

func (c startThenCancel) Execute(_ context.Context, req executor.Request) (executor.Result, error) {
	now := time.Now()
	if req.Config[workflow.ConfigCommand] == "probe" {
		r := exit(c.probe)
		r.StartedAt, r.FinishedAt = now, now
		return r, nil
	}
	if err := req.Started(executor.Process{PGID: 1}); err != nil {
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error(), NotStarted: true, StartedAt: now, FinishedAt: now}, nil
	}
	c.cancel()
	return executor.Result{Outcome: executor.OutcomeCancelled, NotStarted: true, StartedAt: now, FinishedAt: now}, nil
}

// The resume is cancelled after the process of the granted attempt was
// recorded and before the program was released: the attempt is cancelled
// and not started, so the attempt the probe is about is still the first,
// and the next resume asks about it again and adopts.
func TestGrantUnusedAfterProcessRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var crashed atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2, "+doneIf), &crashed)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := e.engine(startThenCancel{cancel: cancel, probe: 1}).Resume(ctx, id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled})
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[1].Outcome != executor.OutcomeCancelled || !atts[1].NotStarted || atts[1].PGID == 0 {
		t.Fatalf("attempts: %+v", atts)
	}
	if got := runmodel.ProbedAttempt(atts); got == nil || got.N != 1 {
		t.Fatalf("probed attempt: %+v", got)
	}
	var cmds counting
	ex := probing{task: cmds.run, probe: func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt != 1 {
			t.Errorf("probe for attempt %d, want 1", r.Attempt)
		}
		return exit(0)
	}}
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 0 {
		t.Fatalf("next resume: res=%+v err=%v runs=%d", res, err, cmds.of("a"))
	}
}

// A probe that outlives its timeout is stopped with its whole group.
func TestProbeTimeoutStopsItsGroup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, `id: a, done_if: {command: "echo $$ > `+pidFile+`; sleep 60 & wait", timeout: 1s}`), &ran)
	eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, e.stateDir, nil)
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if p := e.attempts(id, "a")[0].Probe; p == nil || p.Error != "timed out" {
		t.Fatalf("probe record: %+v", p)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pgid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pgid == 0 || proc.GroupAlive(pgid) {
		t.Errorf("the probe's group %d is still alive", pgid)
	}
}

// onRecord is a store that runs a hook while an attempt's process is being
// recorded: after the engine's first check and before the release.
type onRecord struct {
	*flaky
	hook func()
}

func (o *onRecord) SetAttemptProcess(ctx context.Context, attemptID int64, pgid int, start, marker string) error {
	o.hook()
	return o.flaky.SetAttemptProcess(ctx, attemptID, pgid, start, marker)
}

// realTask runs a task's command for real (it creates the file ran) and
// answers the probe itself.
type realTask struct {
	ran   string
	probe int
}

func (r realTask) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	if req.Config[workflow.ConfigCommand] == "probe" {
		now := time.Now()
		res := exit(r.probe)
		res.StartedAt, res.FinishedAt = now, now
		return res, nil
	}
	req.Config = map[string]string{workflow.ConfigCommand: "touch " + r.ran}
	return (&shell.Executor{}).Execute(ctx, req)
}

// The resume is cancelled while the process of a granted finalizer's
// attempt is being recorded. The finalizer's own context does not see the
// cancellation, so only the check before the release keeps its program
// from running: the grant is not used after the resume was cancelled.
func TestGrantRefusedBeforeRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var crashed atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, always_run: true, max_attempts: 2, "+doneIf), &crashed)
	ran := filepath.Join(t.TempDir(), "ran")
	ctx, cancel := context.WithCancel(context.Background())
	st := &onRecord{flaky: e.store, hook: cancel}
	eng := newEngine(st, map[string]engine.Executor{"shell": realTask{ran: ran, probe: 1}}, e.stateDir, nil)
	if _, err := eng.Resume(ctx, id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the program ran after the resume was cancelled")
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled})
	atts := e.attempts(id, "a")
	if len(atts) != 2 || !atts[1].NotStarted || atts[1].PGID == 0 {
		t.Fatalf("attempts: %+v", atts)
	}
	if c := e.events(id, "a", "task.cancelled"); len(c) != 1 || !strings.Contains(c[0], `"reason":"probe_grant_unused"`) {
		t.Errorf("task.cancelled: %v", c)
	}
	// The next resume asks about attempt 1 again; still not done, the task
	// runs, within the limit raised for the attempt that ran nothing.
	eng = newEngine(e.store, map[string]engine.Executor{"shell": realTask{ran: ran, probe: 1}}, e.stateDir, nil)
	res, err := eng.Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("next resume: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Error("the task did not run after the next probe answered not done")
	}
}

// An attempt on a grant that was cancelled before the release does not
// use up one of the task's attempts, whether or not the coordinator had
// seen the cancellation when the result arrived: a next answer of not done
// still permits the retry.
func TestUnstartedGrantDoesNotCount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var crashed atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2, "+doneIf), &crashed)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := e.engine(startThenCancel{cancel: cancel, probe: 1}).Resume(ctx, id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled})
	if c := e.events(id, "a", "task.cancelled"); len(c) != 1 || !strings.Contains(c[0], `"reason":"probe_grant_unused"`) || !strings.Contains(c[0], `"max_attempts":3`) {
		t.Fatalf("task.cancelled: %v", c)
	}
	var cmds counting
	var calls atomic.Int32
	res, err := e.engine(probing{task: cmds.run, probe: answers(&calls, 1)}).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 1 {
		t.Fatalf("next resume: res=%+v err=%v runs=%d", res, err, cmds.of("a"))
	}
}

// An attempt on a grant that could not be started (a start error, no
// cancellation) did not use the grant either: the task does not fail, and
// the next resume probes it again before anything runs.
func TestGrantUnusedAfterStartError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var crashed atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2, "+doneIf, "id: after, depends_on: [a]"), &crashed)
	noStart := unstartedExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.Config[workflow.ConfigCommand] == "probe" {
			return exit(1)
		}
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: "create stdout log: no space", NotStarted: true}
	})
	res, err := e.engine(noStart).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status == runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled})
	if c := e.events(id, "a", "task.cancelled"); len(c) != 1 || !strings.Contains(c[0], `"reason":"probe_grant_unused"`) {
		t.Fatalf("task.cancelled: %v", c)
	}
	if a := e.attempts(id, "a"); len(a) != 2 || !a[1].NotStarted || a[1].Error != "create stdout log: no space" || !a[0].Probe.RetryGranted {
		t.Fatalf("attempts: %+v", a)
	}
	// The effect is there after all: the next resume adopts, and the
	// dependent runs.
	var cmds counting
	var calls atomic.Int32
	res, err = e.engine(probing{task: cmds.run, probe: answers(&calls, 0)}).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || calls.Load() != 1 || cmds.of("a") != 0 || cmds.of("after") != 1 {
		t.Fatalf("next resume: res=%+v err=%v probes=%d a=%d after=%d", res, err, calls.Load(), cmds.of("a"), cmds.of("after"))
	}
	back := e.events(id, "a", "task.interrupted")
	if last := back[len(back)-1]; !strings.Contains(last, `"reason":"probed_retry_not_started"`) {
		t.Errorf("task.interrupted: %v", back)
	}
}

// A granted retry that could not be started leaves its task waiting for
// the next resume's probe, and the scheduler treats it so: a dependent is
// not blocked, and a task with trigger rule all_done further down does not
// run early, as it would if the dependent had settled as Blocked.
func TestUnusedGrantDoesNotSettleDependents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var crashed atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2, "+doneIf,
		"id: deploy, depends_on: [a]",
		"id: cleanup, depends_on: [deploy], trigger_rule: all_done"), &crashed)
	var ran counting
	noStart := unstartedExec(func(ctx context.Context, r executor.Request) executor.Result {
		switch {
		case r.Config[workflow.ConfigCommand] == "probe":
			return exit(1)
		case r.TaskID == "a":
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: "create stdout log: no space", NotStarted: true}
		}
		return ran.run(ctx, r)
	})
	if _, err := e.engine(noStart).Resume(context.Background(), id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "deploy": runmodel.Pending, "cleanup": runmodel.Pending})
	if ran.of("cleanup") != 0 || ran.of("deploy") != 0 {
		t.Fatalf("ran early: deploy=%d cleanup=%d", ran.of("deploy"), ran.of("cleanup"))
	}
	// The next resume probes a again, runs it, and then the rest in order.
	var cmds counting
	var calls atomic.Int32
	res, err := e.engine(probing{task: cmds.run, probe: answers(&calls, 1)}).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || cmds.of("a") != 1 || cmds.of("deploy") != 1 || cmds.of("cleanup") != 1 {
		t.Fatalf("next resume: res=%+v err=%v a=%d deploy=%d cleanup=%d", res, err, cmds.of("a"), cmds.of("deploy"), cmds.of("cleanup"))
	}
}
