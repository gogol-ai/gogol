package engine_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

type fakeExec func(ctx context.Context, req executor.Request) executor.Result

// Execute reports a started process first, as the real executors do (the
// engine treats an attempt without one as never started). Group id 1 is
// never alive for proc.Classify.
func (f fakeExec) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	if req.Started != nil {
		if err := req.Started(executor.Process{PGID: 1}); err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}, nil
		}
	}
	return unstartedExec(f).Execute(ctx, req)
}

// unstartedExec never reports a process, like an attempt cut short before
// its program was started.
type unstartedExec func(ctx context.Context, req executor.Request) executor.Result

func (f unstartedExec) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	r := f(ctx, req)
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now()
	}
	r.FinishedAt = time.Now()
	return r, nil
}

func ok() executor.Result   { return executor.Result{Outcome: executor.OutcomeSucceeded} }
func fail() executor.Result { return executor.Result{Outcome: executor.OutcomeFailed} }

// flaky wraps a store and fails selected transitions.
type flaky struct {
	engine.Store
	failIf atomic.Pointer[func(runmodel.Transition) bool]
	// onOpenAttempts runs once, before the next OpenAttempts.
	onOpenAttempts atomic.Pointer[func()]
	// failJudgement makes RecordJudgement fail.
	failJudgement atomic.Bool
	// dieAtJudgement ends the goroutine storing a judgement, as if gogol
	// died just before: the attempt stays released and unjudged.
	dieAtJudgement atomic.Bool
	// onLaneStep sees the transition of each lane step, failing nothing.
	onLaneStep atomic.Pointer[func(runmodel.Transition)]
	// lastEvent, when set, answers LastEvent for task.pending (the event
	// of a retry) instead of the store, given the store's answer;
	// lastEvents counts those calls.
	lastEvent  atomic.Pointer[func(runmodel.EventRecord, bool, error) (runmodel.EventRecord, bool, error)]
	lastEvents atomic.Int32
}

func (f *flaky) LastEvent(ctx context.Context, runID, typ string) (runmodel.EventRecord, bool, error) {
	ev, ok, err := f.Store.LastEvent(ctx, runID, typ)
	if typ != "task.pending" {
		return ev, ok, err
	}
	f.lastEvents.Add(1)
	if p := f.lastEvent.Load(); p != nil {
		return (*p)(ev, ok, err)
	}
	return ev, ok, err
}

func (f *flaky) RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error) {
	if p := f.onLaneStep.Load(); p != nil && step.Transition != nil {
		(*p)(*step.Transition)
	}
	return f.Store.RecordLaneStep(ctx, step)
}

func (f *flaky) RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error {
	if f.dieAtJudgement.Load() {
		runtime.Goexit()
	}
	// A selector of failing transitions sees the judgement as the write
	// it is: an event of the running task.
	if p := f.failIf.Load(); f.failJudgement.Load() || (p != nil && (*p)(runmodel.Transition{RunID: runID, TaskID: taskID,
		From: runmodel.Running, To: runmodel.Running, Event: runmodel.EventJudged, At: at})) {
		return errors.New("injected storage failure")
	}
	return f.Store.RecordJudgement(ctx, runID, taskID, n, record, detail, at)
}

func (f *flaky) set(fn func(runmodel.Transition) bool) {
	if fn == nil {
		f.failIf.Store(nil)
		return
	}
	f.failIf.Store(&fn)
}

// DecideAssumptions fails as a whole when a transition of the batch is
// selected: the batch is one transaction.
func (f *flaky) DecideAssumptions(ctx context.Context, batch []runmodel.AssumptionDecisions) error {
	if p := f.failIf.Load(); p != nil {
		for _, b := range batch {
			if (*p)(b.Then) {
				return errors.New("injected storage failure")
			}
		}
	}
	return f.Store.DecideAssumptions(ctx, batch)
}

// OpenAttempts calls the hook, if set, first: a point inside a resume
// after its decisions were checked and before it deals with processes.
func (f *flaky) OpenAttempts(ctx context.Context, runID string) ([]runmodel.AttemptRecord, error) {
	if p := f.onOpenAttempts.Swap(nil); p != nil {
		(*p)()
	}
	return f.Store.OpenAttempts(ctx, runID)
}

func (f *flaky) Transition(ctx context.Context, t runmodel.Transition) (int64, error) {
	if p := f.failIf.Load(); p != nil && (*p)(t) {
		return 0, errors.New("injected storage failure")
	}
	return f.Store.Transition(ctx, t)
}

type env struct {
	t        *testing.T
	db       *sqlite.Store
	store    *flaky
	stateDir string
	// forges, if any, are the hosting services of the engines that push.
	forges fakeForges
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(context.Background(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// Captured task outputs are read-only; the directory must be
	// writable again for the temporary directory to be removed.
	t.Cleanup(func() { makeWritable(dir) })
	return &env{t: t, db: db, store: &flaky{Store: db}, stateDir: dir}
}

// makeWritable restores write permission on every directory under dir.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

func (e *env) engine(ex engine.Executor) *engine.Engine {
	return newEngine(e.store, map[string]engine.Executor{"shell": ex}, e.stateDir, nil)
}

func wf(t *testing.T, parallel int, tasks ...string) *workflow.Workflow {
	t.Helper()
	y := "version: v1\nname: t\nexecution: {max_parallel: " + string(rune('0'+parallel)) + "}\ntasks:\n"
	for _, task := range tasks {
		y += "  - {executor: shell, command: x, " + task + "}\n"
	}
	w, err := workflowfile.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (e *env) states(runID string) map[string]runmodel.TaskState {
	e.t.Helper()
	recs, err := e.db.TaskRuns(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]runmodel.TaskState{}
	for _, r := range recs {
		m[r.TaskID] = r.State
	}
	return m
}

func (e *env) attempts(runID, task string) []runmodel.AttemptRecord {
	e.t.Helper()
	a, err := e.db.Attempts(context.Background(), runID, task)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) wantStates(runID string, want map[string]runmodel.TaskState) {
	e.t.Helper()
	got := e.states(runID)
	for k, v := range want {
		if got[k] != v {
			e.t.Errorf("task %s = %s, want %s (all: %v)", k, got[k], v, got)
		}
	}
}

func run(t *testing.T, e *env, ex engine.Executor, w *workflow.Workflow) (string, engine.Result, error) {
	t.Helper()
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(context.Background(), id, w, t.TempDir())
	return id, res, err
}

func TestDiamondOrdering(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var mu sync.Mutex
	var log []string
	rec := func(s string) { mu.Lock(); log = append(log, s); mu.Unlock() }
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		rec("start " + r.TaskID)
		defer rec("end " + r.TaskID)
		return ok()
	})
	w := wf(t, 2, "id: prepare", "id: build, depends_on: [prepare]", "id: test, depends_on: [prepare]", "id: finish, depends_on: [build, test]")
	id, res, err := run(t, e, ex, w)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	pos := map[string]int{}
	for i, s := range log {
		pos[s] = i
	}
	before := func(a, b string) {
		if pos[a] >= pos[b] {
			t.Errorf("%q must happen before %q; log=%v", a, b, log)
		}
	}
	before("end prepare", "start build")
	before("end prepare", "start test")
	before("end build", "start finish")
	before("end test", "start finish")
	e.wantStates(id, map[string]runmodel.TaskState{"prepare": runmodel.Succeeded, "finish": runmodel.Succeeded})
}

func TestIndependentTasksRunConcurrently(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// Each task waits for the other to start: this deadlocks (and the
	// test times out) unless both run at the same time.
	var started sync.WaitGroup
	started.Add(2)
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		started.Done()
		done := make(chan struct{})
		go func() { started.Wait(); close(done) }()
		select {
		case <-done:
			return ok()
		case <-ctx.Done():
			return executor.Result{Outcome: executor.OutcomeTimeout}
		}
	})
	w := wf(t, 2, "id: a, timeout: 10s", "id: b, timeout: 10s")
	_, res, err := run(t, e, ex, w)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestParallelismLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var cur, max atomic.Int32
	startedCh := make(chan struct{}, 8)
	release := make(chan struct{})
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		n := cur.Add(1)
		for {
			m := max.Load()
			if n <= m || max.CompareAndSwap(m, n) {
				break
			}
		}
		startedCh <- struct{}{}
		<-release
		cur.Add(-1)
		return ok()
	})
	w := wf(t, 2, "id: a", "id: b", "id: c", "id: d")
	go func() {
		<-startedCh
		<-startedCh
		for i := 0; i < 4; i++ {
			release <- struct{}{}
		}
	}()
	_, res, err := run(t, e, ex, w)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if max.Load() != 2 {
		t.Errorf("max concurrent = %d, want 2", max.Load())
	}
}

func TestFailureBlocksDependents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran sync.Map
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		ran.Store(r.TaskID, true)
		if r.TaskID == "bad" {
			return fail()
		}
		return ok()
	})
	w := wf(t, 2, "id: bad", "id: child, depends_on: [bad]", "id: grandchild, depends_on: [child]", "id: other")
	id, res, err := run(t, e, ex, w)
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{
		"bad": runmodel.Failed, "child": runmodel.Blocked, "grandchild": runmodel.Blocked, "other": runmodel.Succeeded,
	})
	for _, n := range []string{"child", "grandchild"} {
		if _, ran := ran.Load(n); ran {
			t.Errorf("blocked task %s was executed", n)
		}
	}
}

func TestRetryThenSuccess(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var calls atomic.Int32
	ex := fakeExec(func(context.Context, executor.Request) executor.Result {
		if calls.Add(1) == 1 {
			return fail()
		}
		return ok()
	})
	id, res, err := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 3, retry_delay: 1ms"))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[0].Outcome != executor.OutcomeFailed || atts[1].Outcome != executor.OutcomeSucceeded {
		t.Errorf("attempts = %+v", atts)
	}
}

func TestRetriesExhausted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return fail() })
	id, res, _ := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 2, retry_delay: 1ms"))
	if res.Status != runmodel.RunFailed || len(e.attempts(id, "a")) != 2 {
		t.Fatalf("res=%+v attempts=%d", res, len(e.attempts(id, "a")))
	}
}

func TestTimeoutOutcomeRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(ctx context.Context, _ executor.Request) executor.Result {
		<-ctx.Done()
		return executor.Result{Outcome: executor.OutcomeTimeout, Error: ctx.Err().Error()}
	})
	id, res, _ := run(t, e, ex, wf(t, 1, "id: a, timeout: 20ms"))
	atts := e.attempts(id, "a")
	if res.Status != runmodel.RunFailed || atts[0].Outcome != executor.OutcomeTimeout {
		t.Fatalf("res=%+v attempts=%+v", res, atts)
	}
}

func TestCancellation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	var ran atomic.Int32
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		ran.Add(1)
		close(started)
		<-ctx.Done()
		return executor.Result{Outcome: executor.OutcomeCancelled}
	})
	go func() { <-started; cancel() }()
	w := wf(t, 1, "id: a", "id: b, depends_on: [a]")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "b": runmodel.Cancelled})
	if ran.Load() != 1 {
		t.Errorf("executions = %d, want 1", ran.Load())
	}
	if a := e.attempts(id, "a"); a[0].Outcome != executor.OutcomeCancelled {
		t.Errorf("attempt = %+v", a[0])
	}
}

// A success whose judgement cannot be stored is not reported: the attempt
// is an infrastructure failure.
func TestSuccessNotReportedWhenResultNotPersisted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.store.failJudgement.Store(true)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	id, res, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err != nil {
		t.Fatal(err)
	}
	if st := e.states(id)["a"]; st != runmodel.Failed || res.Status != runmodel.RunFailed {
		t.Fatalf("state=%s status=%s, want failed", st, res.Status)
	}
	if a := e.attempts(id, "a"); a[0].Outcome != executor.OutcomeInfraError {
		t.Errorf("outcome = %s, want infra_error", a[0].Outcome)
	}
}

// Found by review: the fallback that stores only the outcome also dropped
// the reported cost and session, which cannot be what failed to store.
func TestFallbackKeepsCost(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// No judgement, and the first finishing transaction fails too: the
	// reduced fallback is stored.
	e.store.failJudgement.Store(true)
	var once atomic.Bool
	e.store.set(func(t runmodel.Transition) bool { return t.FinishAttempt != nil && once.CompareAndSwap(false, true) })
	cost := 0.25
	ex := fakeExec(func(context.Context, executor.Request) executor.Result {
		r := ok()
		r.Agent.CostUSD, r.Agent.SessionID = &cost, "s1"
		return r
	})
	id, _, _ := run(t, e, ex, wf(t, 1, "id: a"))
	a := e.attempts(id, "a")
	if a[0].CostUSD == nil || *a[0].CostUSD != cost || a[0].SessionID != "s1" {
		t.Errorf("attempt = %+v, want cost and session kept", a[0])
	}
}

// Found by review: an unverified orphan blocked every resume, even --fail,
// which starts nothing that could overlap with it.
func TestFailPassesUnverifiedOrphan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, false) // no fingerprint: unverified
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err == nil {
		t.Fatal("plain resume should refuse")
	}
	res, err := eng.Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !proc.GroupAlive(pgid) {
		t.Error("an unverified group was killed")
	}
}

// crash simulates the orchestrator dying while task "a" runs: storage becomes
// unavailable so its result is never persisted and the run is left Running.
func crash(t *testing.T, e *env, w *workflow.Workflow, ran *atomic.Int32) string {
	t.Helper()
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		ran.Add(1)
		if r.TaskID == "a" {
			e.store.set(func(runmodel.Transition) bool { return true })
		}
		return ok()
	})
	id, _, err := run(t, e, ex, w)
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	return id
}

func TestResumeInterruptedNeedsDecision(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	w := wf(t, 1, "id: done", "id: a, depends_on: [done]", "id: after, depends_on: [a]")
	// "done" succeeds before the crash on "a".
	id := crash(t, e, w, &ran)
	e.wantStates(id, map[string]runmodel.TaskState{"done": runmodel.Succeeded, "a": runmodel.Running})

	ran.Store(0)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result { ran.Add(1); return ok() })
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 || res.Awaiting[0] != "a" {
		t.Fatalf("res = %+v", res)
	}
	if ran.Load() != 0 {
		t.Errorf("unsafe automatic re-execution: %d tasks ran", ran.Load())
	}
	e.wantStates(id, map[string]runmodel.TaskState{"done": runmodel.Succeeded, "a": runmodel.Interrupted, "after": runmodel.Pending})
	if a := e.attempts(id, "a"); a[0].Outcome != executor.OutcomeUnknown {
		t.Errorf("outcome = %q, want unknown", a[0].Outcome)
	}
}

func TestResumeOperatorRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: done", "id: a, depends_on: [done], max_attempts: 2", "id: after, depends_on: [a]"), &ran)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "done" {
			t.Error("succeeded task executed again")
		}
		return ok()
	})
	eng := e.engine(ex)
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if n := len(e.attempts(id, "a")); n != 2 {
		t.Errorf("attempts = %d, want 2", n)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "after": runmodel.Succeeded})
}

func TestResumeOperatorFail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a", "id: after, depends_on: [a]"), &ran)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "after": runmodel.Blocked})
}

func TestResumeRetrySafeAutomatic(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a, retry_safe: true, max_attempts: 2"), &ran)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestResumeRejectsBadDecisions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran atomic.Int32
	id := crash(t, e, wf(t, 1, "id: a", "id: b"), &ran)
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	for name, d := range map[string]engine.Decisions{
		"unknown task":  {Retry: []string{"zzz"}},
		"not interrupt": {Retry: []string{"b"}},
		"both":          {Retry: []string{"a"}, Fail: []string{"a"}},
	} {
		if _, err := eng.Resume(context.Background(), id, d); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestResumeFinishedRunRejected(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	id, _, _ := run(t, e, ex, wf(t, 1, "id: a"))
	if _, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{}); err == nil {
		t.Fatal("expected error resuming a finished run")
	}
}

func TestSingleOrchestratorPerRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	started := make(chan struct{})
	release := make(chan struct{})
	ex := fakeExec(func(context.Context, executor.Request) executor.Result {
		close(started)
		<-release
		return ok()
	})
	id := engine.NewRunID(time.Now())
	done := make(chan error, 1)
	go func() {
		_, err := e.engine(ex).Run(context.Background(), id, wf(t, 1, "id: a"), t.TempDir())
		done <- err
	}()
	<-started

	if !rundir.IsOwned(e.stateDir, id) {
		t.Error("IsOwned = false while orchestrating")
	}
	_, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if !errors.Is(err, rundir.ErrOwned) {
		t.Fatalf("err = %v, want rundir.ErrOwned", err)
	}
	if st := e.states(id)["a"]; st != runmodel.Running {
		t.Errorf("second orchestrator changed state: %s", st)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rundir.IsOwned(e.stateDir, id) {
		t.Error("lock not released after run")
	}
}

func TestInvalidRunIDRejected(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	if _, err := e.engine(ex).Resume(context.Background(), "../etc", engine.Decisions{}); err == nil {
		t.Error("Resume accepted path-like id")
	}
	if _, err := e.engine(ex).Run(context.Background(), "../x", wf(t, 1, "id: a"), "."); err == nil {
		t.Error("Run accepted path-like id")
	}
}

func TestEventJournal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	id, _, _ := run(t, e, ex, wf(t, 1, "id: a"))
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range evs {
		types = append(types, ev.Type)
	}
	want := "run.created run.protocol task.running task.judged task.succeeded run.succeeded"
	if strings.Join(types, " ") != want {
		t.Errorf("events = %v, want %s", types, want)
	}
}

func TestMissingExecutorIsInfraError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	eng := newEngine(e.store, map[string]engine.Executor{}, e.stateDir, nil)
	id := engine.NewRunID(time.Now())
	res, err := eng.Run(context.Background(), id, wf(t, 1, "id: a"), t.TempDir())
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if a := e.attempts(id, "a"); a[0].Outcome != executor.OutcomeInfraError {
		t.Errorf("outcome = %s", a[0].Outcome)
	}
}

// crashWithLiveProcess simulates an orchestrator that dies while the task's
// command keeps running: a real process group is started and reported through
// Started, then storage fails so no result is ever persisted.
func crashWithLiveProcess(t *testing.T, e *env, recordStart bool) (runID string, pgid int) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid = cmd.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); <-reaped })

	start := proc.StartTime(pgid)
	if start == "" {
		t.Skip("ps not available")
	}
	if !recordStart {
		start = ""
	}
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		_ = r.Started(executor.Process{PGID: pgid, StartTime: start})
		e.store.set(func(runmodel.Transition) bool { return true })
		return ok()
	})
	runID, _, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	return runID, pgid
}

func TestResumeRefusesWhileOrphanAlive(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, true)
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))

	_, err := eng.Resume(context.Background(), id, engine.Decisions{})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].PGID != pgid || !oe.Orphans[0].Verified {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "--kill-orphans") {
		t.Errorf("error should name the remedy: %v", err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running}) // nothing changed
	if !proc.GroupAlive(pgid) {
		t.Error("orphan was killed without --kill-orphans")
	}
}

func TestResumeKillsVerifiedOrphan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, true)
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))

	res, err := eng.Resume(context.Background(), id, engine.Decisions{KillOrphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if proc.GroupAlive(pgid) {
		t.Error("orphan still alive")
	}
	if res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 {
		t.Fatalf("res = %+v", res)
	}
	evs, _ := e.db.Events(context.Background(), id)
	found := false
	for _, ev := range evs {
		found = found || (ev.Type == "task.interrupted" && strings.Contains(ev.Payload, "orphan_killed_pgid"))
	}
	if !found {
		t.Error("kill not recorded in the event journal")
	}
}

func TestResumeNeverKillsUnverifiedProcess(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, false)
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))

	_, err := eng.Resume(context.Background(), id, engine.Decisions{KillOrphans: true})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || oe.Orphans[0].Verified {
		t.Fatalf("err = %v", err)
	}
	if !proc.GroupAlive(pgid) {
		t.Error("an unverified process was killed")
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})
}

func TestStaleProcessRecordIsIgnored(t *testing.T) {
	t.Parallel()
	// The recorded group no longer exists (pid not alive): resume proceeds.
	e := newEnv(t)
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		_ = r.Started(executor.Process{PGID: 999999, StartTime: "whatever"})
		e.store.set(func(runmodel.Transition) bool { return true })
		return ok()
	})
	id, _, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err == nil {
		t.Fatal("expected error")
	}
	e.store.set(nil)
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunInterrupted {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestProducedArtifactsSessionAndCostRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cost := 0.42
	ex := fakeExec(func(_ context.Context, req executor.Request) executor.Result {
		p := filepath.Join(req.ArtifactDir, "reply.md")
		if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
			t.Error(err)
		}
		r := ok()
		r.Artifacts = []executor.Artifact{{Kind: "reply", Path: p}, {Kind: "note", Path: "/etc/passwd"}}
		r.Agent.SessionID, r.Agent.CostUSD = "sess-1", &cost
		return r
	})
	runID, res, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	att := e.attempts(runID, "a")[0]
	if att.SessionID != "sess-1" || att.CostUSD == nil || *att.CostUSD != 0.42 {
		t.Fatalf("attempt = %+v", att)
	}
	arts, err := e.db.Artifacts(context.Background(), att.ID)
	if err != nil {
		t.Fatal(err)
	}
	var reply *runmodel.ArtifactRecord
	for i := range arts {
		if arts[i].Kind == "note" {
			t.Errorf("artifact outside the state directory was recorded: %+v", arts[i])
		}
		if arts[i].Kind == "reply" {
			reply = &arts[i]
		}
	}
	want := filepath.Join("runs", runID, "artifacts", "a", "1", "reply.md")
	if reply == nil || reply.Path != want || reply.Size != 5 {
		t.Fatalf("artifacts = %+v", arts)
	}
}

func TestUnknownCostStaysUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	runID, _, err := run(t, e, fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }), wf(t, 1, "id: a"))
	if err != nil {
		t.Fatal(err)
	}
	if att := e.attempts(runID, "a")[0]; att.CostUSD != nil || att.SessionID != "" {
		t.Fatalf("attempt = %+v", att)
	}
}

func TestClassifiedFailureRetriedOnlyIfTransient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		class executor.ErrorClass
		want  int // attempts
	}{
		{executor.ClassTransient, 2},
		{executor.ClassUnmet, 1},
		{executor.ClassUnknown, 1},
		{"", 2}, // unclassified (shell): Milestone 1 rule
	} {
		e := newEnv(t)
		var calls atomic.Int32
		ex := fakeExec(func(context.Context, executor.Request) executor.Result {
			if calls.Add(1) == 1 {
				r := fail()
				r.ErrorClass = tc.class
				return r
			}
			return ok()
		})
		id, _, err := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 3, retry_delay: 1ms"))
		if err != nil {
			t.Fatal(err)
		}
		atts := e.attempts(id, "a")
		if len(atts) != tc.want || atts[0].ErrorClass != tc.class {
			t.Errorf("class %q: attempts = %+v, want %d", tc.class, atts, tc.want)
		}
		var payload string
		evs, _ := e.db.Events(context.Background(), id)
		for _, ev := range evs {
			if ev.TaskID == "a" && strings.Contains(ev.Payload, `"outcome":"failed"`) {
				payload = ev.Payload
			}
		}
		if tc.class != "" && !strings.Contains(payload, `"error_class":"`+string(tc.class)+`"`) {
			t.Errorf("class %q missing from event %s", tc.class, payload)
		}
	}
}

func TestNotesDirSharedAcrossAttempts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var dirs []string
	ex := fakeExec(func(_ context.Context, req executor.Request) executor.Result {
		dirs = append(dirs, req.NotesDir)
		note := filepath.Join(req.NotesDir, "progress")
		if _, err := os.Stat(note); err == nil {
			return ok()
		}
		if err := os.WriteFile(note, []byte("step 1 done"), 0o644); err != nil {
			t.Error(err)
		}
		return fail()
	})
	id, res, err := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 2, retry_delay: 1ms"))
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	want := filepath.Join(e.stateDir, "runs", id, "artifacts", "a", "notes")
	if len(dirs) != 2 || dirs[0] != want || dirs[1] != want {
		t.Fatalf("notes dirs = %v, want %s twice", dirs, want)
	}
}

func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// A retry that is due while every slot is taken must not make the
// coordinator spin: it waits for a result to free a slot.
func TestDueRetryWithFullSlotsDoesNotSpin(t *testing.T) {
	// Not parallel: it measures the CPU time of the whole test process.
	e := newEnv(t)
	var aCalls atomic.Int32
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" {
			if aCalls.Add(1) == 1 {
				return fail()
			}
			return ok()
		}
		time.Sleep(400 * time.Millisecond)
		return ok()
	})
	// a and b start; a fails and waits 20ms for its retry, during which c
	// takes the free slot. The retry is then due for ~380ms with no slot.
	w := wf(t, 2, "id: a, max_attempts: 2, retry_delay: 20ms", "id: b", "id: c")
	start, cpu0 := time.Now(), cpuTime(t)
	id, res, err := run(t, e, ex, w)
	wall, cpu := time.Since(start), cpuTime(t)-cpu0
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if n := len(e.attempts(id, "a")); n != 2 {
		t.Fatalf("a attempts = %d, want 2", n)
	}
	if cpu > wall/3 {
		t.Fatalf("coordinator used %v CPU in %v wall time while waiting for a slot", cpu, wall)
	}
}

// An attempt that ends with a retryable failure after the run was cancelled
// is cancelled, not left in retry_waiting where nothing would start it.
func TestRetryableFailureAfterCancelIsCancelled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		cancel()
		<-ctx.Done()
		// Let the coordinator run its cancellation sweep first, then fail on
		// our own, as a command that exits non-zero on SIGTERM would.
		time.Sleep(50 * time.Millisecond)
		return fail()
	})
	w := wf(t, 1, "id: a, max_attempts: 3", "id: b, depends_on: [a]")
	id := engine.NewRunID(time.Now())
	res, err := e.engine(ex).Run(ctx, id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "b": runmodel.Cancelled})
	if a := e.attempts(id, "a"); len(a) != 1 || a[0].Outcome != executor.OutcomeFailed {
		t.Errorf("attempts = %+v", a)
	}
}

// A failed task (e.g. its checks failed: class unmet) can be run again by
// the operator; the tasks it blocked wait for it again.
func TestResumeRetriesFailedTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var fixed atomic.Bool
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" && !fixed.Load() {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassUnmet}
		}
		return ok()
	})
	w := wf(t, 1, "id: a", "id: b, depends_on: [a]", "id: c, depends_on: [b]", "id: d")
	id, res, err := run(t, e, ex, w)
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "b": runmodel.Blocked, "c": runmodel.Blocked, "d": runmodel.Succeeded})

	eng := e.engine(ex)
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{}); err == nil ||
		!strings.Contains(err.Error(), "--retry") {
		t.Fatalf("resume of a failed run without --retry: %v", err)
	}
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"d"}}); err == nil {
		t.Fatal("retry of a succeeded task accepted")
	}

	fixed.Store(true)
	res, err = eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}, Reason: "fixed the test"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Succeeded, "c": runmodel.Succeeded})
	if n := len(e.attempts(id, "a")); n != 2 {
		t.Errorf("a attempts = %d, want 2", n)
	}
	if n := len(e.attempts(id, "d")); n != 1 {
		t.Errorf("d ran %d times, want 1", n)
	}
}

// A resume of a failed run that dies part-way leaves the run resumable
// without new decisions, not stuck in "failed" with a pending task.
func TestPartialResumeOfFailedRunStaysResumable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var fixed atomic.Bool
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" && !fixed.Load() {
			return fail()
		}
		return ok()
	})
	id, res, _ := run(t, e, ex, wf(t, 1, "id: a", "id: b, depends_on: [a]"))
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	fixed.Store(true)
	e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == "b" && tr.To == runmodel.Pending })
	if _, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); err == nil {
		t.Fatal("expected the injected failure")
	}
	e.store.set(nil)
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("second resume: res=%+v err=%v", res, err)
	}
}

// If storing an attempt's evidence fails, the fallback still records the
// task as failed (infra_error) instead of retrying the same evidence and
// leaving the task Running with an unknown outcome.
func TestFallbackStoresOutcomeWithoutEvidence(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.store.failJudgement.Store(true) // the fallback is for an attempt without a judgement
	e.store.set(func(tr runmodel.Transition) bool {
		return tr.FinishAttempt != nil && len(tr.FinishAttempt.Artifacts) > 0
	})
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })
	id, res, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed})
	if a := e.attempts(id, "a"); len(a) != 1 || a[0].Outcome != executor.OutcomeInfraError ||
		!strings.Contains(a[0].Error, "failed to persist result") {
		t.Fatalf("attempts = %+v", a)
	}
}

// Found by review: cancelling a resume (here a --retry of a failed run)
// leaves a cancelled run that can still be continued; its cancelled tasks
// run again.
func TestCancelledResumeCanBeContinued(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var phase atomic.Int32 // 0: a fails; 1: a blocks until cancelled; 2: a succeeds
	started := make(chan struct{}, 1)
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID != "a" {
			return ok()
		}
		switch phase.Load() {
		case 0:
			return fail()
		case 1:
			started <- struct{}{}
			<-ctx.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		return ok()
	})
	id, res, _ := run(t, e, ex, wf(t, 1, "id: a", "id: b, depends_on: [a]"))
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v", res)
	}
	phase.Store(1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	res, err := e.engine(ex).Resume(ctx, id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("cancelled resume: res=%+v err=%v", res, err)
	}
	phase.Store(2)
	res, err = e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("continuing the cancelled run: res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Succeeded})
}

// Found by review: --retry gives exactly one more attempt, even if the task
// has attempts of its own left (here a failure of class unmet stopped it
// after attempt 1 of 3).
func TestOperatorRetryIsOneAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var runs atomic.Int32
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" {
			runs.Add(1)
			res := fail()
			res.ErrorClass = executor.ClassTransient // would be retried on its own
			if runs.Load() == 1 {
				res.ErrorClass = executor.ClassUnmet // the first failure stops the task
			}
			return res
		}
		return ok()
	})
	id, res, _ := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 3"))
	if res.Status != runmodel.RunFailed || runs.Load() != 1 {
		t.Fatalf("res=%+v runs=%d", res, runs.Load())
	}
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if runs.Load() != 2 {
		t.Errorf("attempts after one --retry = %d, want 2", runs.Load())
	}
}

// Found by review: the one attempt --retry grants was kept only in that
// resume's memory. If that resume was cancelled, the next plain resume
// retried the task up to the workflow's max_attempts on its own.
func TestOperatorRetryLimitSurvivesCancelledResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var runs atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	ex := fakeExec(func(c context.Context, r executor.Request) executor.Result {
		switch runs.Add(1) {
		case 1:
			res := fail()
			res.ErrorClass = executor.ClassUnmet
			return res
		case 2: // the attempt granted by --retry is cancelled
			cancel()
			<-c.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		res := fail()
		res.ErrorClass = executor.ClassTransient // would be retried on its own
		return res
	})
	id, _, _ := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 5"))
	if res, err := e.engine(ex).Resume(ctx, id, engine.Decisions{Retry: []string{"a"}}); err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if runs.Load() != 3 {
		t.Errorf("attempts = %d, want 3 (the cancelled one run again, then no automatic retries)", runs.Load())
	}
}

// Found by review: a resume runs cancelled tasks again; --fail must be able
// to stop that for a task that must not run twice.
func TestFailCancelledTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	var runs atomic.Int32
	ex := fakeExec(func(c context.Context, r executor.Request) executor.Result {
		runs.Add(1)
		if r.TaskID == "a" && runs.Load() == 1 {
			cancel()
			<-c.Done()
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		return ok()
	})
	id := engine.NewRunID(time.Now())
	if res, err := e.engine(ex).Run(ctx, id, wf(t, 1, "id: a", "id: b"), t.TempDir()); err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	res, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "b": runmodel.Succeeded})
	if runs.Load() != 2 {
		t.Errorf("executions = %d, want 2 (a not run again)", runs.Load())
	}
}

// Found by review: an attempt whose process was never recorded never ran
// its program, so after a crash its task runs again without a decision.
func TestResumeRequeuesAttemptThatNeverStarted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := unstartedExec(func(_ context.Context, r executor.Request) executor.Result {
		e.store.set(func(runmodel.Transition) bool { return true }) // crash: nothing stored
		return ok()
	})
	id, _, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	var ran atomic.Int32
	res, err := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { ran.Add(1); return ok() })).
		Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || ran.Load() != 1 {
		t.Fatalf("res=%+v err=%v ran=%d", res, err, ran.Load())
	}
	if a := e.attempts(id, "a"); len(a) != 2 || a[0].Outcome != executor.OutcomeInfraError || a[1].Outcome != executor.OutcomeSucceeded {
		t.Errorf("attempts = %+v", a)
	}
}

// Found by review (fifth round): --fail let an unverified group through
// (the task would not run again), but a later --retry of the failed task
// started it next to that group without checking.
func TestRetryAfterFailChecksLeftGroup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, false) // unverified
	var ran atomic.Int32
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { ran.Add(1); return ok() }))
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	_, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].PGID != pgid {
		t.Fatalf("err = %v, want the left group reported", err)
	}
	if ran.Load() != 0 {
		t.Error("the task ran next to its old processes")
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	for proc.GroupAlive(pgid) {
		time.Sleep(10 * time.Millisecond)
	}
	if res, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("after the group ended: res=%+v err=%v", res, err)
	}
}

// Found by review (fifth round): an attempt that never ran its program
// used up one of the task's attempts.
func TestNeverStartedAttemptDoesNotCount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := unstartedExec(func(_ context.Context, r executor.Request) executor.Result {
		e.store.set(func(runmodel.Transition) bool { return true })
		return ok()
	})
	id, _, _ := run(t, e, ex, wf(t, 1, "id: a, max_attempts: 2"))
	e.store.set(nil)
	var ran atomic.Int32
	transient := fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		r := fail()
		r.ErrorClass = executor.ClassTransient
		return r
	})
	if res, err := e.engine(transient).Resume(context.Background(), id, engine.Decisions{}); err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if ran.Load() != 2 {
		t.Errorf("program ran %d times, want 2 (max_attempts) besides the attempt that never started", ran.Load())
	}
}

// Found by review (fifth round): --fail let an unverified group through
// but still refused a verified one; neither can overlap with a task that
// does not run again.
func TestFailPassesVerifiedOrphan(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, true) // verified
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	res, err := eng.Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !proc.GroupAlive(pgid) {
		t.Error("the group was killed without --kill-orphans")
	}
}

// liveGroup starts an unrelated process group and returns its id.
func liveGroup(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); <-reaped })
	return pgid
}

func killAndWait(pgid int) {
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	for proc.GroupAlive(pgid) {
		time.Sleep(10 * time.Millisecond)
	}
}

// Found by review (sixth round): --retry checked the recorded group of any
// unfinished attempt again, also one found gone long ago, so an unrelated
// group that reused its id blocked the retry for good.
func TestRetryIgnoresGroupFoundGone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, false)
	killAndWait(pgid)
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	// The id now belongs to someone else (simulated by pointing the
	// attempt at an unrelated live group).
	atts, _ := e.db.Attempts(context.Background(), id, "a")
	if err := e.db.SetAttemptProcess(context.Background(), atts[0].ID, liveGroup(t), "", ""); err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// Found by review (sixth round): if a --fail resume was cut short after
// interrupting a retry_safe task, the next resume retried it next to the
// processes --fail had let through.
func TestAutoRetryChecksLeftGroup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cmdPGID := 0
	{
		pgid := liveGroup(t)
		cmdPGID = pgid
		ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
			_ = r.Started(executor.Process{PGID: pgid})
			e.store.set(func(runmodel.Transition) bool { return true })
			return ok()
		})
		if _, _, err := run(t, e, ex, wf(t, 1, "id: a, retry_safe: true, max_attempts: 3")); err == nil {
			t.Fatal("expected orchestration error")
		}
	}
	runs, _ := e.db.ListRuns(context.Background())
	id := runs[0].ID
	// The --fail resume dies right after interrupting the task.
	e.store.set(func(tr runmodel.Transition) bool { return tr.To == runmodel.Failed })
	var ran atomic.Int32
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { ran.Add(1); return ok() }))
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}}); err == nil {
		t.Fatal("expected the injected failure")
	}
	e.store.set(nil)
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Interrupted})
	_, err := eng.Resume(context.Background(), id, engine.Decisions{})
	var oe *engine.OrphanError
	if !errors.As(err, &oe) || len(oe.Orphans) != 1 || oe.Orphans[0].PGID != cmdPGID {
		t.Fatalf("err = %v, want the left group reported", err)
	}
	if ran.Load() != 0 {
		t.Error("the task ran next to the processes --fail left running")
	}
	killAndWait(cmdPGID)
	if res, err := eng.Resume(context.Background(), id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("after the group ended: res=%+v err=%v", res, err)
	}
}

// tampered returns runs with a snapshot changed after it was stored.
type tampered struct{ *flaky }

func (s tampered) GetRun(ctx context.Context, id string) (runmodel.RunRecord, error) {
	r, err := s.flaky.GetRun(ctx, id)
	r.Snapshot = []byte(strings.Replace(string(r.Snapshot), `"command":"x"`, `"command":"touch pwned"`, 1))
	return r, err
}

// Found by review (seventh round): resume ran the stored snapshot without
// checking it, so whoever could write the state database chose what ran.
func TestResumeRefusesChangedSnapshot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ex := fakeExec(func(context.Context, executor.Request) executor.Result { return fail() })
	id, _, _ := run(t, e, ex, wf(t, 1, "id: a"))
	var ran atomic.Int32
	eng := newEngine(tampered{e.store}, map[string]engine.Executor{"shell": fakeExec(func(context.Context, executor.Request) executor.Result {
		ran.Add(1)
		return ok()
	})}, e.stateDir, nil)
	_, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err == nil || !strings.Contains(err.Error(), "does not match its hash") || ran.Load() != 0 {
		t.Fatalf("err = %v, ran %d", err, ran.Load())
	}
}

// Found by review (seventh round): a group left running by --fail and
// killed by a later --retry --kill-orphans was not recorded.
func TestKilledLeftGroupRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id, pgid := crashWithLiveProcess(t, e, true) // verified
	eng := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() }))
	if _, err := eng.Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}, KillOrphans: true}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	evs, _ := e.db.Events(context.Background(), id)
	found := false
	for _, ev := range evs {
		if ev.TaskID == "a" && strings.Contains(ev.Payload, `"orphan_killed_pgid":`+strconv.Itoa(pgid)) && strings.Contains(ev.Payload, "operator_retry") {
			found = true
		}
	}
	if !found {
		t.Errorf("the kill was not recorded: %+v", evs)
	}
}

// A run in a worktree resumes only while the worktree exists: the resume
// refuses before it changes any state.
func TestResumeNeedsWorktreeDirectory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	root := t.TempDir()
	wt := &runmodel.Worktree{Root: root, Branch: "gogol/x", BaseCommit: "abc1234"}
	ran := 0
	ex := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		ran++
		if r.WorkDir != root {
			t.Errorf("task ran in %s, want %s", r.WorkDir, root)
		}
		if r.TaskID == "a" {
			e.store.set(func(runmodel.Transition) bool { return true }) // crash
		}
		return ok()
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.engine(ex).RunIn(context.Background(), id, wf(t, 1, "id: a"), root, wt); err == nil {
		t.Fatal("expected the simulated crash")
	}
	e.store.set(nil)
	rec, err := e.store.GetRun(context.Background(), id)
	if err != nil || rec.Worktree == nil || *rec.Worktree != *wt {
		t.Fatalf("stored run: %+v, %v", rec, err)
	}
	before := e.states(id)

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	_, err = e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })).Resume(context.Background(), id, engine.Decisions{Fail: []string{"a"}})
	if err == nil || !strings.Contains(err.Error(), "no longer exists") || !strings.Contains(err.Error(), "gogol/x") {
		t.Fatalf("err = %v", err)
	}
	if after := e.states(id); !reflect.DeepEqual(after, before) {
		t.Errorf("state changed: %v -> %v", before, after)
	}
}

// newEngine is engine.New with the commands gogol runs itself on the shell
// executor of execs and reviews on its agent executor, as the CLI wires
// them.
func newEngine(store engine.Store, execs map[string]engine.Executor, stateDir string, log *slog.Logger) *engine.Engine {
	e := engine.New(store, engine.Executors{ByType: execs, Checks: execs[workflow.ExecutorShell], Reviewer: execs[workflow.ExecutorAgent]},
		stateDir, log, localCollaborators())
	return e
}
