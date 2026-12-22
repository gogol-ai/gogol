//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/clocktest"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// Lanes on real git in temporary repositories.

// laneWF is a workflow in a worktree with max_parallel n.
func laneWF(t *testing.T, n int, tasks string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution: {max_parallel: " + string(rune('0'+n)) + ", worktree: true}\ntasks:\n" + tasks))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// interval is when an attempt of a task ran.
type interval struct {
	task       string
	start, end time.Time
	dir        string
}

// laneAgent writes files per task into its working directory, after a
// pause, and passes; it records when each attempt ran and where.
type laneAgent struct {
	mu    sync.Mutex
	runs  []interval
	files map[string]map[string]string
	pause time.Duration
	// together, when set, holds every attempt until that many have
	// started, so that attempts the engine runs at the same time overlap
	// however slow the machine is; attempts it runs one after the other
	// wait out togetherWait and do not.
	together int
	started  int
	all      chan struct{}
	// waitedOut is set when an attempt gave up waiting for the others.
	waitedOut bool
	// fail makes a task's attempt fail its verdict.
	fail map[string]bool
}

// togetherWait is how long an attempt waits for the others to start.
const togetherWait = 20 * time.Second

func (a *laneAgent) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	if r.Started != nil {
		if err := r.Started(executor.Process{PGID: 1}); err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}, nil
		}
	}
	start := time.Now()
	time.Sleep(a.pause)
	if a.together > 0 {
		a.mu.Lock()
		if a.all == nil {
			a.all = make(chan struct{})
		}
		if a.started++; a.started == a.together {
			close(a.all)
		}
		all := a.all
		a.mu.Unlock()
		select {
		case <-all:
		case <-time.After(togetherWait):
			a.mu.Lock()
			a.waitedOut = true
			a.mu.Unlock()
		case <-ctx.Done():
		}
	}
	for p, c := range a.files[r.TaskID] {
		full := filepath.Join(r.WorkDir, p)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte(c), 0o644)
	}
	a.mu.Lock()
	a.runs = append(a.runs, interval{task: r.TaskID, start: start, end: time.Now(), dir: r.WorkDir})
	fail := a.fail[r.TaskID]
	a.mu.Unlock()
	verdict := "pass"
	if fail {
		verdict = "fail"
	}
	return executor.Result{Outcome: executor.OutcomeSucceeded, StartedAt: start, FinishedAt: time.Now(),
		Agent: executor.AgentResult{Reply: `{"verdict":"` + verdict + `","reason":"done"}`}}, nil
}

func (a *laneAgent) of(task string) []interval {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []interval
	for _, r := range a.runs {
		if r.task == task {
			out = append(out, r)
		}
	}
	return out
}

func (e *env) runLanes(t *testing.T, agent engine.Executor, w wtRun, wf *workflow.Workflow) engine.Result {
	t.Helper()
	res, err := e.verifyEngine(agent).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (e *env) lanes(t *testing.T, id string) map[string]runmodel.LaneRecord {
	t.Helper()
	ls, err := e.db.Lanes(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]runmodel.LaneRecord{}
	for _, l := range ls {
		out[l.TaskID] = l
	}
	return out
}

func (e *env) eventTypes(t *testing.T, id string) []string {
	t.Helper()
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.TaskID+":"+ev.Type)
	}
	return out
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

const twoLanes = `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: has, command: "test -f src/a/a.txt"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, checks: [{name: has, command: "test -f src/b/b.txt"}]}
  - {id: final, executor: shell, command: "test -f src/a/a.txt && test -f src/b/b.txt", depends_on: [a, b]}
`

// Two lanes run at the same time, each in its own worktree, are merged
// one after the other, and the task that depends on both sees both.
func TestLanesRunTogetherAndMerge(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	// Each attempt waits for the other to start: a fixed pause is too
	// short when making the second worktree is slow.
	agent := &laneAgent{together: 2, files: map[string]map[string]string{
		"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	res := e.runLanes(t, agent, w, laneWF(t, 2, twoLanes))
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	a, b := agent.of("a"), agent.of("b")
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("runs: %+v %+v", a, b)
	}
	if !(a[0].start.Before(b[0].end) && b[0].start.Before(a[0].end)) {
		agent.mu.Lock()
		waitedOut := agent.waitedOut
		agent.mu.Unlock()
		t.Errorf("the lanes did not overlap (an attempt waited %s for the other in vain: %v): a %v-%v, b %v-%v",
			togetherWait, waitedOut, a[0].start, a[0].end, b[0].start, b[0].end)
	}
	if strings.HasPrefix(a[0].dir, w.wt.Root+string(filepath.Separator)) || a[0].dir == w.wt.Root || a[0].dir == b[0].dir {
		t.Errorf("lanes worked in %s and %s (run's worktree %s)", a[0].dir, b[0].dir, w.wt.Root)
	}
	ls := e.lanes(t, w.id)
	for _, id := range []string{"a", "b"} {
		if l := ls[id]; l.State != runmodel.LaneMerged || l.Candidate == "" || l.Generation != 1 {
			t.Errorf("lane %s: %+v", id, l)
		}
		if msg := gitOut(t, w.wt.Root, "log", "-1", "--format=%B", ls[id].LaneTip); !strings.Contains(msg, "Gogol-Lane: "+id+"/1") {
			t.Errorf("lane %s's run commit:\n%s", id, msg)
		}
	}
	for _, p := range []string{"src/a/a.txt", "src/b/b.txt"} {
		if gitOut(t, w.wt.Root, "cat-file", "-t", "HEAD:"+p) != "blob" {
			t.Errorf("%s is not on the run's branch", p)
		}
	}
	if got := gitOut(t, w.wt.Root, "status", "--porcelain"); got != "" {
		t.Errorf("run's worktree not clean: %q", got)
	}
	evs := e.eventTypes(t, w.id)
	for _, id := range []string{"a", "b"} {
		r, i, m := indexOf(evs, id+":lane.ready"), indexOf(evs, id+":lane.merge_intent"), indexOf(evs, id+":lane.merged")
		if r < 0 || i < r || m < i {
			t.Errorf("lane %s events out of order: %v", id, evs)
		}
		if c := indexOf(evs, id+":lane.created"); c < 0 || indexOf(evs, ":run.tree_expected") > c {
			t.Errorf("lane %s: tree_expected not before lane.created: %v", id, evs)
		}
	}
	f := indexOf(evs, "final:task.running")
	if f < indexOf(evs, "a:lane.merged") || f < indexOf(evs, "b:lane.merged") {
		t.Errorf("final started before a merge: %v", evs)
	}
}

// With max_parallel 1 the lanes run one after the other.
func TestLanesRespectMaxParallel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{pause: 200 * time.Millisecond, files: map[string]map[string]string{
		"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	res := e.runLanes(t, agent, w, laneWF(t, 1, twoLanes))
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	a, b := agent.of("a")[0], agent.of("b")[0]
	if a.start.Before(b.end) && b.start.Before(a.end) {
		t.Errorf("the lanes overlapped under max_parallel 1")
	}
}

// taskStates reads every task's state.
func (e *env) taskStates(t *testing.T, id string) map[string]runmodel.TaskState {
	t.Helper()
	recs, err := e.db.TaskRuns(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]runmodel.TaskState{}
	for _, r := range recs {
		out[r.TaskID] = r.State
	}
	return out
}

func (e *env) resumeLanes(t *testing.T, agent engine.Executor, id string, d engine.Decisions) (engine.Result, error) {
	t.Helper()
	return e.verifyEngine(agent).Resume(context.Background(), id, d)
}

const conflicting = `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: c, executor: agent, runner: fake, prompt: p.md, writes: ["other/**"], isolation: worktree, checks: [{name: ok, command: "true"}], depends_on: [a]}
  - {id: final, executor: shell, command: "true", depends_on: [a, b, c]}
  - {id: cleanup, executor: shell, command: "true", always_run: true, depends_on: [final]}
`

// Two lanes changing the same file: the second to integrate conflicts,
// fails with merge_conflict naming the path and the task of the first
// merge, and halts the run; what has not started is cancelled, the
// finalizer runs, and the run fails. The first lane's work stays merged.
func TestLaneConflictHaltsTheRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"src/shared.txt": "base\n"})
	agent := &laneAgent{pause: 200 * time.Millisecond, files: map[string]map[string]string{
		"a": {"src/shared.txt": "a\n"}, "b": {"src/shared.txt": "b\n"}, "c": {"other/c.txt": "c\n"}}}
	res := e.runLanes(t, agent, w, laneWF(t, 2, conflicting))
	if res.Status != runmodel.RunFailed {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	st := e.taskStates(t, w.id)
	merged, conflicted := "a", "b"
	if e.lanes(t, w.id)["b"].State == runmodel.LaneMerged {
		merged, conflicted = "b", "a"
	}
	if st[merged] != runmodel.Succeeded || st[conflicted] != runmodel.Failed || st["final"] == runmodel.Succeeded || st["cleanup"] != runmodel.Succeeded {
		t.Errorf("states %v", st)
	}
	l := e.lanes(t, w.id)[conflicted]
	if l.State != runmodel.LaneConflict || len(l.Conflicts) != 1 || l.Conflicts[0].Path != "src/shared.txt" ||
		len(l.Conflicts[0].Tasks) != 1 || l.Conflicts[0].Tasks[0] != merged {
		t.Errorf("conflict record %+v", l)
	}
	if a := e.lastAttempt(w.id, conflicted); a.ErrorClass != executor.ClassMergeConflict {
		t.Errorf("class %s", a.ErrorClass)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Task != conflicted || run.Halt.Reason != runmodel.HaltMergeConflict {
		t.Errorf("halt %+v", run.Halt)
	}
	if got := gitOut(t, w.wt.Root, "show", "HEAD:src/shared.txt"); got != merged {
		t.Errorf("shared.txt on the run's branch: %q", got)
	}
	if got := gitOut(t, w.wt.Root, "status", "--porcelain"); got != "" {
		t.Errorf("the conflict wrote into the run's worktree: %q", got)
	}
	// A plain resume keeps the halt.
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err == nil || res.Status == runmodel.RunSucceeded {
		t.Errorf("plain resume of a halted failed run: %+v %v", res, err)
	}
	// The retry clears the halt and makes a new lane from the run's tip,
	// which holds the first lane's merge; the cancelled tasks run.
	tip := gitOut(t, w.wt.Root, "rev-parse", "HEAD")
	res, err = e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{conflicted}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if l := e.lanes(t, w.id)[conflicted]; l.Generation != 2 || l.State != runmodel.LaneMerged || l.Base != tip {
		t.Errorf("lane %+v, tip %s", l, tip)
	}
	run, _ = e.db.GetRun(context.Background(), w.id)
	if run.Halt != nil {
		t.Errorf("halt %+v", run.Halt)
	}
}

// A candidate whose checks do not pass again fails the task with
// merge_unverified before anything moves; the run does not halt.
func TestLaneUnverifiedMerge(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, checks: [{name: alone, command: "test ! -e src/a"}]}
  - {id: after, executor: shell, command: "true", depends_on: [b]}
  - {id: other, executor: shell, command: "true", depends_on: [a]}
`)
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	// b is held until a has merged, so that b's candidate holds a.
	agent.pause = 0
	slow := &slowFor{laneAgent: agent, task: "b", wait: 1500 * time.Millisecond}
	res := e.runLanes(t, slow, w, wf)
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Succeeded || st["b"] != runmodel.Failed || st["after"] != runmodel.Blocked || st["other"] != runmodel.Succeeded {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	if a := e.lastAttempt(w.id, "b"); a.ErrorClass != executor.ClassMergeUnverified {
		t.Errorf("class %s", a.ErrorClass)
	}
	l := e.lanes(t, w.id)["b"]
	if l.State != runmodel.LaneUnverified || l.Candidate == "" || len(l.Checks) != 1 || l.Checks[0].Outcome == "succeeded" {
		t.Errorf("lane %+v", l)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt != nil {
		t.Errorf("halted: %+v", run.Halt)
	}
	if gitOut(t, w.wt.Root, "ls-tree", "-r", "--name-only", "HEAD") != "README\nsrc/a/a.txt" {
		t.Errorf("run's branch holds %s", gitOut(t, w.wt.Root, "ls-tree", "-r", "--name-only", "HEAD"))
	}
}

// slowFor delays the attempts of one task.
type slowFor struct {
	*laneAgent
	task string
	wait time.Duration
}

func (s *slowFor) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	if r.TaskID == s.task {
		time.Sleep(s.wait)
	}
	return s.laneAgent.Execute(ctx, r)
}

// strayAgent is a laneAgent that also writes notes.txt into the run's
// worktree once, as an unconfined agent could.
type strayAgent struct {
	*laneAgent
	root string
	once sync.Once
}

func (s *strayAgent) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	if r.TaskID == "a" {
		s.once.Do(func() { _ = os.WriteFile(filepath.Join(s.root, "notes.txt"), []byte("stray\n"), 0o644) })
	}
	return s.laneAgent.Execute(ctx, r)
}

// A write into the run's tree while lanes hold it halts the run before
// anything is committed; a retry is refused until the tree is restored,
// and then makes a new generation; no commit ever holds the stray file.
func TestLaneStrayWriteHalts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	stray := &strayAgent{laneAgent: agent, root: w.wt.Root}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: after, executor: shell, command: "true", depends_on: [a]}
`)
	res := e.runLanes(t, stray, w, wf)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("status %s, events %v", res.Status, e.eventTypes(t, w.id))
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Reason != runmodel.HaltRunTreeChanged || run.Halt.Task != "a" {
		t.Fatalf("halt %+v", run.Halt)
	}
	if p := e.payload(t, w.id, "a", "lane.conflict"); !strings.Contains(strings.Join(anyStrings(p["paths"]), " "), "notes.txt") {
		t.Errorf("conflict does not name notes.txt: %v", p)
	}
	head := w.head(t)
	_, err := e.resumeLanes(t, stray, w.id, engine.Decisions{Retry: []string{"a"}})
	if err == nil || !strings.Contains(err.Error(), "notes.txt") || !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("retry with the stray file: %v", err)
	}
	if w.head(t) != head || len(e.lanes(t, w.id)) != 1 {
		t.Errorf("the refused retry changed something")
	}
	if err := os.Remove(filepath.Join(w.wt.Root, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	res, err = e.resumeLanes(t, stray, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry after restoring: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if l := e.lanes(t, w.id)["a"]; l.Generation != 2 || l.State != runmodel.LaneMerged {
		t.Errorf("lane %+v", l)
	}
	if evs := e.eventTypes(t, w.id); indexOf(evs, "a:run.halt_cleared") < 0 {
		t.Errorf("no halt_cleared: %v", evs)
	}
	if strings.Contains(gitOut(t, w.wt.Root, "log", "--all", "--name-only", "--format="), "notes.txt") {
		t.Error("a commit holds notes.txt")
	}
}

func anyStrings(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// What a task in the run's tree left is committed as a leftover commit
// before the lane is made, and the lane starts from it.
func TestLaneLeftoverCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	// prep is listed first and is not a dependency: a lane waits for the
	// attempts in the run's tree, and takes what they left.
	wf := laneWF(t, 2, `  - {id: prep, executor: shell, command: "echo p > prep.txt"}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: sees, command: "test -f prep.txt"}]}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s, events %v", res.Status, e.eventTypes(t, w.id))
	}
	l := e.lanes(t, w.id)["a"]
	if l.Leftover == "" || l.Base != l.Leftover {
		t.Fatalf("lane %+v", l)
	}
	msg := gitOut(t, w.wt.Root, "log", "-1", "--format=%B", l.Leftover)
	if !strings.Contains(msg, "Gogol-Kind: leftover") || !strings.Contains(msg, "Gogol-Lane: a/1") {
		t.Errorf("leftover message:\n%s", msg)
	}
	if gitOut(t, w.wt.Root, "show", l.Leftover+":prep.txt") != "p" {
		t.Error("the leftover commit lacks prep.txt")
	}
}

// An approval of a lane task is refused, naming --retry and --reject.
func TestLaneApproveRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	human := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"human","reason":"look"}`}}
	})
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	res := e.runLanes(t, human, w, wf)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("status %s", res.Status)
	}
	_, err := e.resumeLanes(t, human, w.id, engine.Decisions{Approve: []string{"a"}})
	if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "--retry a") || !strings.Contains(err.Error(), "--reject a") {
		t.Errorf("approve: %v", err)
	}
	if _, err := e.resumeLanes(t, human, w.id, engine.Decisions{Reject: []string{"a"}}); err != nil {
		t.Errorf("reject: %v", err)
	}
}

// stepHook calls fn after each lane step it stores.
type stepHook struct {
	engine.Store
	fn func(runmodel.LaneStep)
}

func (s *stepHook) RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error) {
	id, err := s.Store.RecordLaneStep(ctx, step)
	if err == nil && s.fn != nil {
		s.fn(step)
	}
	return id, err
}

func (e *env) hookedEngine(agent engine.Executor, fn func(runmodel.LaneStep)) *engine.Engine {
	return newEngine(&stepHook{Store: e.store, fn: fn}, map[string]engine.Executor{
		workflow.ExecutorShell: &shell.Executor{},
		workflow.ExecutorAgent: agent,
	}, e.stateDir, nil)
}

func count(list []string, s string) int {
	n := 0
	for _, x := range list {
		if x == s {
			n++
		}
	}
	return n
}

// A fast-forward that fails (a locked index) keeps the intent open and
// the task Running: nothing else is scheduled, and the run waits for a
// resume. A plain resume with the index still locked fails the move again
// and changes nothing else; once it is unlocked a plain resume completes
// the intent without running a check again, and the dependents run.
func TestLaneFailedMoveKeepsIntent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: after, executor: shell, command: "test -f src/a/a.txt", depends_on: [a]}
`)
	gitDir := gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir")
	lock := filepath.Join(gitDir, "index.lock")
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent {
				_ = os.WriteFile(lock, nil, 0o644)
			}
		}
	}
	res, err := e.hookedEngine(agent, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil {
		t.Fatal(err)
	}
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunInterrupted || st["a"] != runmodel.Running || st["after"] != runmodel.Pending {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	l := e.lanes(t, w.id)["a"]
	if l.State != runmodel.LaneIntended || l.MoveFailed == nil {
		t.Fatalf("lane %+v", l)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt != nil {
		t.Errorf("an open intent halted the run: %+v", run.Halt)
	}
	// Still locked: the move fails again.
	if _, err := e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
		t.Fatalf("resume with the index locked: %v", err)
	}
	if st := e.taskStates(t, w.id); st["a"] != runmodel.Running || st["after"] != runmodel.Pending {
		t.Fatalf("states after a second failed move %v", st)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	res, err = e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	evs := e.eventTypes(t, w.id)
	if count(evs, "a:lane.merge_intent") != 1 || count(evs, "a:lane.merged") != 1 || count(evs, "a:lane.move_failed") != 2 {
		t.Errorf("events %v", evs)
	}
	if len(agent.of("a")) != 1 {
		t.Errorf("the agent ran again: %d", len(agent.of("a")))
	}
}

// A lane that depends on another is made after its merge and holds its
// work; the lane's checks see GOGOL_LANE_BASE.
func TestDependentLaneHoldsItsDependency(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, depends_on: [a], checks: [{name: base, command: "test -f src/a/a.txt && test -n \"$GOGOL_LANE_BASE\" && git diff --quiet \"$GOGOL_LANE_BASE\" -- src/a", lane_only: true}]}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s, events %v", res.Status, e.eventTypes(t, w.id))
	}
	ls := e.lanes(t, w.id)
	if ls["b"].Base != ls["a"].Candidate {
		t.Errorf("b's base %s, a's merge %s", ls["b"].Base, ls["a"].Candidate)
	}
}

// An attempt in a lane that writes outside its writes fails as a
// violation, as in the run's tree; the run's worktree is untouched.
// The operator's retry continues in the same lane (generation 1).
func TestLaneViolationAndRetrySameGeneration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	before := treeHash(t, e, w.wt.Root)
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n", "README": "rewritten\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("status %s", res.Status)
	}
	if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassViolation {
		t.Errorf("class %s", a.ErrorClass)
	}
	if got := treeHash(t, e, w.wt.Root); got != before {
		t.Error("the run's worktree changed")
	}
	l1 := e.lanes(t, w.id)["a"]
	agent.mu.Lock()
	agent.files["a"] = map[string]string{"src/a/a.txt": "a\n"}
	agent.mu.Unlock()
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if l := e.lanes(t, w.id)["a"]; l.Generation != 1 || l.Path != l1.Path {
		t.Errorf("retry made %+v (was %+v)", l, l1)
	}
	if runs := agent.of("a"); len(runs) != 2 || runs[0].dir != runs[1].dir {
		t.Errorf("attempts %+v", runs)
	}
}

// Under a halt for a changed run tree, a finalizer does not run on it: it
// is cancelled.
func TestFinalizerCancelledUnderChangedTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	stray := &strayAgent{laneAgent: agent, root: w.wt.Root}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: cleanup, executor: shell, command: "touch cleaned", always_run: true, depends_on: [a]}
`)
	res := e.runLanes(t, stray, w, wf)
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["cleanup"] != runmodel.Cancelled {
		t.Fatalf("status %s, states %v", res.Status, st)
	}
	if _, err := os.Stat(filepath.Join(w.wt.Root, "cleaned")); err == nil {
		t.Error("the finalizer ran on the changed tree")
	}
	if p := e.payload(t, w.id, "cleanup", "task.cancelled"); p["reason"] != "halted: "+runmodel.HaltRunTreeChanged {
		t.Errorf("cancellation %v", p)
	}
}

// failOnce refuses the first lane step that holds an event of a type.
type failOnce struct {
	engine.Store
	typ  string
	done bool
	mu   sync.Mutex
}

func (f *failOnce) RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error) {
	f.mu.Lock()
	types := []string{}
	if step.Transition != nil {
		types = append(types, step.Transition.Event)
	}
	for _, ev := range step.Events {
		types = append(types, ev.Type)
	}
	for _, typ := range types {
		if typ == f.typ && !f.done {
			f.done = true
			f.mu.Unlock()
			return 0, errors.New("injected")
		}
	}
	f.mu.Unlock()
	return f.Store.RecordLaneStep(ctx, step)
}

// Ready lanes left by an orchestration that stopped re-enter the queue in
// the order they became ready, and no check runs again for them before
// their candidates.
func TestReadyLanesReenterInOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	slow := &slowFor{laneAgent: agent, task: "b", wait: 300 * time.Millisecond}
	// a's candidate checks take a while, so that b is ready before a's
	// intent; then the intent cannot be stored and the orchestration
	// stops with both lanes ready.
	wf := laneWF(t, 2, strings.Replace(twoLanes, `command: "test -f src/a/a.txt"}`,
		`command: "case $PWD in *candidate*) sleep 1.5;; esac; test -f src/a/a.txt"}`, 1))
	broken := newEngine(&failOnce{Store: e.store, typ: runmodel.EventLaneIntent}, map[string]engine.Executor{
		workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: slow}, e.stateDir, nil)
	if _, err := broken.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	if ls := e.lanes(t, w.id); ls["a"].State != runmodel.LaneReady || ls["b"].State != runmodel.LaneReady {
		t.Fatalf("lanes: %+v", ls)
	}
	res, err := e.resumeLanes(t, slow, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	evs := e.eventTypes(t, w.id)
	if indexOf(evs, "a:lane.merged") > indexOf(evs, "b:lane.merged") {
		t.Errorf("b merged before a: %v", evs)
	}
	if len(agent.of("a")) != 1 {
		t.Errorf("a's agent ran again")
	}
}

// A move that stopped with some files written leaves the run's worktree
// neither at the expected tip nor at the candidate: a resume refuses,
// naming the paths and printing commands that restore the expected tip
// without detaching HEAD; after running them a plain resume completes the
// intent.
func TestHalfMovedIntentRefusedUntilRestored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	lock := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir"), "index.lock")
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent {
				_ = os.WriteFile(lock, nil, 0o644)
			}
		}
	}
	if _, err := e.hookedEngine(agent, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(lock)
	// What a fast-forward cut short could leave: one of the candidate's
	// files written.
	writeIn(t, w.wt.Root, "src/a/a.txt", "a\n")
	_, err := e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{})
	var ref *engine.IntentRefusal
	if !errors.As(err, &ref) || !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("resume: %v", err)
	}
	if !strings.Contains(err.Error(), "src/a/a.txt") || len(ref.Restore) != 2 ||
		!strings.Contains(ref.Restore[0], "reset --hard "+ref.Expected) || !strings.Contains(ref.Restore[1], "clean -f -- src/a/a.txt") {
		t.Fatalf("refusal: %v\n%q", err, ref.Restore)
	}
	if st := e.taskStates(t, w.id); st["a"] != runmodel.Running {
		t.Errorf("the refused resume changed the task: %v", st)
	}
	for _, c := range ref.Restore {
		cmd := exec.Command("/bin/sh", "-c", c)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", c, err, out)
		}
	}
	if b := gitOut(t, w.wt.Root, "symbolic-ref", "--short", "HEAD"); b != w.wt.Branch {
		t.Errorf("HEAD is %s", b)
	}
	res, err := e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume after restoring: %+v %v", res, err)
	}
	if evs := e.eventTypes(t, w.id); count(evs, "a:lane.merge_intent") != 1 || count(evs, "a:lane.merged") != 1 {
		t.Errorf("events %v", evs)
	}
}

// A new generation is reviewed against the tree its lane was made from,
// not against the first attempt's: no gap between the generations is
// shown, and its session is not continued.
func TestNewGenerationReviewBase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	mark := filepath.Join(t.TempDir(), "mark")
	writeIn(t, filepath.Dir(mark), "mark", "")
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, r.WorkDir, "src/a/a.txt", r.TaskID+"\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","reason":"done"}`, SessionID: "s"}}
	}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, `+reviewSpec+`,
     checks: [{name: merge, command: "case $PWD in *candidate*) test ! -f `+mark+`;; esac"}]}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunFailed || e.lanes(t, w.id)["a"].State != runmodel.LaneUnverified {
		t.Fatalf("status %s, lane %+v", res.Status, e.lanes(t, w.id)["a"])
	}
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if l := e.lanes(t, w.id)["a"]; l.Generation != 2 {
		t.Fatalf("lane %+v", l)
	}
	data, err := os.ReadFile(filepath.Join(e.stateDir, "runs", w.id, "review", "a.2", "base.json"))
	if err != nil {
		t.Fatal(err)
	}
	var bf struct {
		BaseAttempt int   `json:"base_attempt"`
		Between     []any `json:"between"`
	}
	if err := json.Unmarshal(data, &bf); err != nil || bf.BaseAttempt != 2 || len(bf.Between) != 0 {
		t.Errorf("base.json of attempt 2: %s", data)
	}
	if len(agent.works) != 2 || agent.works[1].Agent.ContinueSession != "" {
		t.Errorf("work requests %d, second continues %q", len(agent.works), agent.works[len(agent.works)-1].Agent.ContinueSession)
	}
}

// span is where in the journal something ran: from one event's sequence
// to another's.
type span struct {
	what     string
	from, to int64
}

// spans finds, per task, its attempts' spans (task.running to the next
// lane.ready or task end) and its integration's (lane.merge_intent to
// lane.merged).
func (e *env) spans(t *testing.T, id string) (tree, lane []span) {
	t.Helper()
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	open := map[string]int64{}
	isLane := map[string]bool{}
	for _, ev := range evs {
		switch ev.Type {
		case "lane.created", "lane.reserved":
			isLane[ev.TaskID] = true
		}
	}
	for _, ev := range evs {
		switch ev.Type {
		case "task.running", "lane.merge_intent":
			open[ev.TaskID] = ev.Seq
		case "lane.ready", "lane.merged", "task.succeeded", "task.failed", "task.interrupted", "task.needs_human", "task.retry_waiting":
			from, ok := open[ev.TaskID]
			if !ok {
				continue
			}
			delete(open, ev.TaskID)
			s := span{what: ev.TaskID + ":" + ev.Type, from: from, to: ev.Seq}
			if isLane[ev.TaskID] {
				lane = append(lane, s)
			} else {
				tree = append(tree, s)
			}
		}
	}
	return tree, lane
}

// Attempts in the run's tree (a shell task and a guarded agent task) never
// overlap a lane's attempt or an integration.
func TestRunTreeNeverOverlapsLanes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{pause: 150 * time.Millisecond, files: map[string]map[string]string{
		"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}, "g": {"g/g.txt": "g\n"}}}
	res := e.runLanes(t, agent, w, laneWF(t, 4, twoLanes+`  - {id: s, executor: shell, command: "sleep 0.2"}
  - {id: g, executor: agent, runner: fake, prompt: p.md, writes: ["g/**"]}
  - {id: s2, executor: shell, command: "sleep 0.1", depends_on: [a]}
`))
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	tree, lane := e.spans(t, w.id)
	if len(tree) < 3 || len(lane) < 4 {
		t.Fatalf("spans %v %v", tree, lane)
	}
	for _, x := range tree {
		for _, l := range lane {
			if x.from < l.to && l.from < x.to {
				t.Errorf("%v overlaps %v", x, l)
			}
		}
	}
}

// A crash after the conflict's transaction and before the first
// cancellation: the halt is stored with its cause, and a plain resume
// cancels what waits and ends the run failed, still halted.
func TestCrashAfterConflictBeforeCancellation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"src/shared.txt": "base\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/shared.txt": "a\n"}, "b": {"src/shared.txt": "b\n"}}}
	slow := &slowFor{laneAgent: agent, task: "b", wait: 300 * time.Millisecond}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: after, executor: shell, command: "true", depends_on: [a, b], trigger_rule: all_done}
`)
	var once sync.Once
	e.store.set(func(tr runmodel.Transition) bool {
		hit := false
		if tr.To == runmodel.Cancelled {
			once.Do(func() { hit = true })
		}
		return hit
	})
	if _, err := e.verifyEngine(slow).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	e.store.set(nil)
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Task != "b" || e.taskStates(t, w.id)["after"] != runmodel.Pending {
		t.Fatalf("halt %+v, states %v", run.Halt, e.taskStates(t, w.id))
	}
	res, err := e.resumeLanes(t, slow, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if st := e.taskStates(t, w.id); st["after"] != runmodel.Cancelled || st["a"] != runmodel.Succeeded || st["b"] != runmodel.Failed {
		t.Errorf("states %v", st)
	}
	run, _ = e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Task != "b" {
		t.Errorf("halt after resume %+v", run.Halt)
	}
}

// crashEngine refuses the first lane step holding an event of type typ,
// and, when alsoTask is set, every transition of that task: a crash at that
// point, as no fallback record can be stored either.
func (e *env) crashEngine(t *testing.T, agent engine.Executor, typ, alsoTask string) *engine.Engine {
	t.Helper()
	f := &failOnce{Store: e.store, typ: typ}
	if alsoTask != "" {
		e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == alsoTask })
	}
	return newEngine(f, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, e.stateDir, nil)
}

// counted is a check that appends where it ran to a file outside the trees.
func counted(t *testing.T) (cmd, file string) {
	file = filepath.Join(t.TempDir(), "runs")
	return `case $PWD in *candidate*) echo candidate;; *) echo lane;; esac >> ` + file, file
}

func lines(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// A binary before judgements crashed after the lane's run commit and
// before its record: the resume
// reports the commit on the lane's branch and does not adopt it; a retry
// continues in the same lane and merges.
func TestCrashAfterLaneCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: after, executor: shell, command: "test -f src/a/a.txt", depends_on: [a]}
`)
	// The judgement is stored and the commit published; then nothing of
	// a's is.
	eng := e.crashEngine(t, agent, runmodel.EventLaneReady, "")
	e.store.set(func(tr runmodel.Transition) bool {
		return tr.TaskID == "a" && tr.Event != runmodel.EventJudged && tr.Event != "task.running"
	})
	if res, err := eng.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatalf("the injected failure did not stop the run: %+v; events %v", res, e.eventTypes(t, w.id))
	}
	e.store.set(nil)
	forgetJudgements(t, e, w.id)
	l := e.lanes(t, w.id)["a"]
	made := gitOut(t, w.wt.Root, "rev-parse", l.Branch)
	if made == l.Base || l.State != runmodel.LaneActive {
		t.Fatalf("lane %+v at %s", l, made)
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || e.taskStates(t, w.id)["a"] != runmodel.Interrupted {
		t.Fatalf("resume: %+v %v, states %v", res, err, e.taskStates(t, w.id))
	}
	if p := e.payload(t, w.id, "a", "task.interrupted"); p["unrecorded_commit"] != made {
		t.Errorf("interruption %v, want the commit %s", p, made)
	}
	if e.lanes(t, w.id)["a"].State != runmodel.LaneActive {
		t.Errorf("the commit was adopted: %+v", e.lanes(t, w.id)["a"])
	}
	res, err = e.resumeLanes(t, agent, w.id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if l2 := e.lanes(t, w.id)["a"]; l2.Generation != 1 || l2.State != runmodel.LaneMerged {
		t.Errorf("lane %+v", l2)
	}
	if runs := agent.of("a"); len(runs) != 2 || runs[0].dir != runs[1].dir {
		t.Errorf("attempts %+v", runs)
	}
}

// The same crash for a retry_safe task: the resume runs it again in its
// lane without a decision.
func TestCrashAfterLaneCommitRetrySafe(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, retry_safe: true, max_attempts: 2, checks: [{name: ok, command: "true"}]}
`)
	if res, err := e.crashEngine(t, agent, runmodel.EventLaneReady, "a").RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatalf("the injected failure did not stop the run: %+v; events %v", res, e.eventTypes(t, w.id))
	}
	e.store.set(nil)
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if runs := agent.of("a"); len(runs) != 2 || runs[0].dir != runs[1].dir {
		t.Errorf("attempts %+v", runs)
	}
}

// A crash after the move and before its record: the resume finds the
// run's worktree at the candidate and records the merge, with no check run
// again and one intent and one merge in the journal.
func TestCrashAfterMove(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	cmd, file := counted(t)
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "`+cmd+`"}]}
  - {id: after, executor: shell, command: "test -f src/a/a.txt", depends_on: [a]}
`)
	if _, err := e.crashEngine(t, agent, runmodel.EventLaneMerged, "").RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	l := e.lanes(t, w.id)["a"]
	if l.State != runmodel.LaneIntended || gitOut(t, w.wt.Root, "rev-parse", "HEAD") != l.Candidate {
		t.Fatalf("lane %+v, HEAD %s", l, gitOut(t, w.wt.Root, "rev-parse", "HEAD"))
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	evs := e.eventTypes(t, w.id)
	if count(evs, "a:lane.merge_intent") != 1 || count(evs, "a:lane.merged") != 1 {
		t.Errorf("events %v", evs)
	}
	if got := lines(t, file); strings.Join(got, " ") != "lane candidate" {
		t.Errorf("checks ran: %v", got)
	}
}

// A crash between the lane's reservation and its creation's record: the
// resume completes the reservation from what exists, and the run goes on
// with one lane.
func TestInterruptedReservationCompleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	if _, err := e.crashEngine(t, agent, runmodel.EventLaneCreated, "").RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	if l := e.lanes(t, w.id)["a"]; l.State != runmodel.LaneReserved {
		t.Fatalf("lane %+v", l)
	}
	if len(agent.of("a")) != 0 {
		t.Fatal("the attempt ran")
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if l := e.lanes(t, w.id)["a"]; l.Generation != 1 || l.State != runmodel.LaneMerged {
		t.Errorf("lane %+v", l)
	}
	if evs := e.eventTypes(t, w.id); count(evs, "a:lane.reserved") != 1 || count(evs, "a:lane.created") != 1 {
		t.Errorf("events %v", evs)
	}
}

// Under a halt, lanes still running finish and ready ones are still
// integrated; a second conflict fails its task, and the halt keeps its
// first cause.
func TestSecondConflictDuringHalt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"src/shared.txt": "base\n"})
	agent := &laneAgent{files: map[string]map[string]string{
		"a": {"src/shared.txt": "a\n"}, "b": {"src/shared.txt": "b\n"}, "c": {"src/shared.txt": "c\n"}}}
	slowB := &slowFor{laneAgent: agent, task: "b", wait: 300 * time.Millisecond}
	two := executorFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		if r.TaskID == "c" {
			time.Sleep(900 * time.Millisecond)
		}
		return slowB.Execute(ctx, r)
	})
	lane := func(id string) string {
		return `  - {id: ` + id + `, executor: agent, runner: fake, prompt: p.md, writes: ["src/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`
	}
	res := e.runLanes(t, two, w, laneWF(t, 3, lane("a")+lane("b")+lane("c")+`  - {id: after, executor: shell, command: "true", depends_on: [a, b, c], trigger_rule: all_done}
`))
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Succeeded || st["b"] != runmodel.Failed || st["c"] != runmodel.Failed || st["after"] != runmodel.Cancelled {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	ls := e.lanes(t, w.id)
	if ls["b"].State != runmodel.LaneConflict || ls["c"].State != runmodel.LaneConflict {
		t.Errorf("lanes %+v", ls)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Task != "b" || run.Halt.Reason != runmodel.HaltMergeConflict {
		t.Errorf("halt %+v", run.Halt)
	}
	if evs := e.eventTypes(t, w.id); count(evs, "b:run.halted")+count(evs, "c:run.halted")+count(evs, ":run.halted") != 1 {
		t.Errorf("events %v", evs)
	}
}

type executorFunc func(context.Context, executor.Request) (executor.Result, error)

func (f executorFunc) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	return f(ctx, r)
}

// Automatic retries and loop iterations continue in the lane, which still
// holds the earlier attempt's changes.
func TestRetriesAndIterationsStayInTheLane(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	var mu sync.Mutex
	var dirs []string
	var held []bool
	agent := executorFunc(func(_ context.Context, r executor.Request) (executor.Result, error) {
		if r.Started != nil {
			_ = r.Started(executor.Process{PGID: 1})
		}
		_, err := os.Stat(filepath.Join(r.WorkDir, "src/a/one.txt"))
		mu.Lock()
		dirs, held = append(dirs, r.WorkDir), append(held, err == nil)
		n := len(dirs)
		mu.Unlock()
		now := time.Now()
		switch n {
		case 1: // a transient failure after writing
			writeIn(t, r.WorkDir, "src/a/one.txt", "1\n")
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient, StartedAt: now, FinishedAt: now}, nil
		case 2: // passes, but its check fails: the next iteration
		default:
			writeIn(t, r.WorkDir, "src/a/two.txt", "2\n")
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, StartedAt: now, FinishedAt: now, Agent: executor.AgentResult{Reply: `{"verdict":"pass","reason":"ok"}`}}, nil
	})
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, max_attempts: 2, max_iterations: 2,
     checks: [{name: two, command: "test -f src/a/two.txt"}]}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	if len(dirs) != 3 || dirs[0] != dirs[1] || dirs[1] != dirs[2] || held[0] || !held[1] || !held[2] {
		t.Errorf("dirs %v, held %v", dirs, held)
	}
	if l := e.lanes(t, w.id)["a"]; l.Generation != 1 || l.State != runmodel.LaneMerged {
		t.Errorf("lane %+v", l)
	}
	if evs := e.eventTypes(t, w.id); count(evs, "a:lane.created") != 1 {
		t.Errorf("events %v", evs)
	}
}

// A ready lane is not settled: a dependent with trigger_rule all_done
// waits for its merge.
func TestReadyLaneIsNotSettled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree,
     checks: [{name: slow, command: "case $PWD in *candidate*) sleep 0.5;; esac"}]}
  - {id: report, executor: shell, command: "true", depends_on: [a], trigger_rule: all_done}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s", res.Status)
	}
	evs := e.eventTypes(t, w.id)
	if r := indexOf(evs, "report:task.running"); r < indexOf(evs, "a:lane.merged") || r < indexOf(evs, "a:task.succeeded") {
		t.Errorf("report started before the merge: %v", evs)
	}
}

// What a lane task hands on is taken from its lane; a check that fails in
// the lane leaves the run's worktree as it was.
func TestLaneOutputsAndFailedCheck(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "from the lane\n"}, "b": {"src/b/b.txt": "b\n"}}}
	got := filepath.Join(t.TempDir(), "got")
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, outputs: {files: {f: src/a/a.txt}}, checks: [{name: ok, command: "true"}]}
  - {id: use, executor: shell, depends_on: [a], inputs: {f: a.files.f}, command: 'cp "$GOGOL_INPUT_F" `+got+`'}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, checks: [{name: no, command: "false"}]}
`)
	res := e.runLanes(t, agent, w, wf)
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Succeeded || st["use"] != runmodel.Succeeded || st["b"] != runmodel.Failed {
		t.Fatalf("status %s, states %v", res.Status, st)
	}
	if b, err := os.ReadFile(got); err != nil || string(b) != "from the lane\n" {
		t.Errorf("input %q %v", b, err)
	}
	if l := e.lanes(t, w.id)["b"]; l.State != runmodel.LaneActive {
		t.Errorf("b's lane %+v", l)
	}
	// The run's tree has a's merge and nothing of b.
	if gitOut(t, w.wt.Root, "status", "--porcelain") != "" || gitOut(t, w.wt.Root, "ls-tree", "-r", "--name-only", "HEAD") != "README\nsrc/a/a.txt" {
		t.Errorf("run's tree: %s", gitOut(t, w.wt.Root, "ls-tree", "-r", "--name-only", "HEAD"))
	}
}

// Under the sandbox a lane attempt is confined to its lane: the request's
// working directory, which the sandbox makes writable, is the lane, not
// the run's worktree.
func TestLaneSandboxWorkDir(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	var got []executor.Request
	var mu sync.Mutex
	inner := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	agent := executorFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		mu.Lock()
		got = append(got, r)
		mu.Unlock()
		return inner.Execute(ctx, r)
	})
	wf, err := workflowfile.Parse(strings.NewReader(`version: v1
name: t
execution: {max_parallel: 2, worktree: true, sandbox: true}
tasks:
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if res := e.runLanes(t, agent, w, wf); res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s", res.Status)
	}
	l := e.lanes(t, w.id)["a"]
	if len(got) != 1 || got[0].Sandbox == nil || !strings.HasPrefix(got[0].WorkDir, l.Path) || strings.HasPrefix(got[0].WorkDir, w.wt.Root+string(filepath.Separator)) {
		t.Errorf("request %+v, lane %s", got, l.Path)
	}
}

// A write into the run's tree after the last merge is found before the
// next attempt in the run's tree starts: that task fails, the run halts
// with run tree changed, and the task did not run.
func TestChangedTreeBeforeRunTreeAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	ran := filepath.Join(t.TempDir(), "ran")
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: after, executor: shell, command: "touch `+ran+`", depends_on: [a]}
`)
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneMerged {
				writeIn(t, w.wt.Root, "notes.txt", "stray\n")
			}
		}
	}
	res, err := e.hookedEngine(agent, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil {
		t.Fatal(err)
	}
	st := e.taskStates(t, w.id)
	if res.Status != runmodel.RunFailed || st["a"] != runmodel.Succeeded || st["after"] != runmodel.Failed {
		t.Fatalf("status %s, states %v, events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Reason != runmodel.HaltRunTreeChanged || run.Halt.Task != "after" {
		t.Errorf("halt %+v", run.Halt)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the task ran on the changed tree")
	}
}

// While an intent is open, no lane is made and no other integration
// starts: a lane that becomes ready meanwhile waits for the resume.
func TestOpenIntentBlocksOtherLanes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}, "c": {"src/c/c.txt": "c\n"}}}
	slow := &slowFor{laneAgent: agent, task: "b", wait: 600 * time.Millisecond}
	wf := laneWF(t, 2, twoLanes+`  - {id: c, executor: agent, runner: fake, prompt: p.md, writes: ["src/c/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	lock := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir"), "index.lock")
	var once sync.Once
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent {
				once.Do(func() { _ = os.WriteFile(lock, nil, 0o644) })
			}
		}
	}
	res, err := e.hookedEngine(slow, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunInterrupted {
		t.Fatalf("%+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	evs := e.eventTypes(t, w.id)
	failed := indexOf(evs, "a:lane.move_failed")
	if failed < 0 || count(evs, "a:lane.merge_intent")+count(evs, "b:lane.merge_intent") != 1 {
		t.Fatalf("events %v", evs)
	}
	for _, ev := range evs[failed:] {
		if strings.HasSuffix(ev, ":lane.reserved") || strings.HasSuffix(ev, ":lane.created") || strings.HasSuffix(ev, ":lane.merge_intent") || strings.HasSuffix(ev, ":task.running") {
			t.Errorf("%s after the failed move: %v", ev, evs)
		}
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	res, err = e.hookedEngine(slow, nil).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
}

// A failed move under a halt for a conflict: a plain resume completes the
// intent, and the run stays halted and failed.
func TestFailedMoveUnderHalt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"src/shared.txt": "base\n"})
	agent := &laneAgent{files: map[string]map[string]string{
		"a": {"src/shared.txt": "a\n"}, "b": {"src/shared.txt": "b\n"}, "c": {"src/c/c.txt": "c\n"}}}
	ex := executorFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		switch r.TaskID {
		case "b":
			time.Sleep(300 * time.Millisecond)
		case "c":
			time.Sleep(900 * time.Millisecond)
		}
		return agent.Execute(ctx, r)
	})
	wf := laneWF(t, 3, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/shared.txt"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/shared.txt"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: c, executor: agent, runner: fake, prompt: p.md, writes: ["src/c/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	lock := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir"), "index.lock")
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent && ev.TaskID == "c" {
				_ = os.WriteFile(lock, nil, 0o644)
			}
		}
	}
	if _, err := e.hookedEngine(ex, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err != nil {
		t.Fatal(err)
	}
	st := e.taskStates(t, w.id)
	l := e.lanes(t, w.id)["c"]
	if st["b"] != runmodel.Failed || st["c"] != runmodel.Running || l.State != runmodel.LaneIntended || l.MoveFailed == nil {
		t.Fatalf("states %v, lane %+v; events %v", st, l, e.eventTypes(t, w.id))
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	res, err := e.hookedEngine(ex, nil).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if st := e.taskStates(t, w.id); st["c"] != runmodel.Succeeded || st["b"] != runmodel.Failed {
		t.Errorf("states %v", st)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Task != "b" {
		t.Errorf("halt %+v", run.Halt)
	}
	if gitOut(t, w.wt.Root, "show", "HEAD:src/c/c.txt") != "c" {
		t.Error("c is not merged")
	}
}

// treeFail refuses the nth lane step that only records an expected tree.
type treeFail struct {
	engine.Store
	n, seen int
	mu      sync.Mutex
}

func (f *treeFail) RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error) {
	if step.Tree != nil && step.Transition == nil && len(step.Events) == 0 && step.Lane == nil {
		f.mu.Lock()
		f.seen++
		hit := f.seen == f.n
		f.mu.Unlock()
		if hit {
			return 0, errors.New("injected")
		}
	}
	return f.Store.RecordLaneStep(ctx, step)
}

// A crash between the leftover commit and its record: the resume finds
// the commit (one past the expected tip, a leftover of this run whose tree
// is the expected tree's), adopts it as the expected tip, and goes on
// without a halt and without a second leftover commit.
func TestCrashAfterLeftoverCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: prep, executor: shell, command: "echo p > prep.txt"}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: sees, command: "test -f prep.txt"}]}
`)
	broken := newEngine(&treeFail{Store: e.store, n: 2}, map[string]engine.Executor{
		workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, e.stateDir, nil)
	if _, err := broken.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	head := gitOut(t, w.wt.Root, "rev-parse", "HEAD")
	if run.ExpectedTree == nil || run.ExpectedTree.Tip == head {
		t.Fatalf("expected %+v, head %s: the crash point was not reached", run.ExpectedTree, head)
	}
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	run, _ = e.db.GetRun(context.Background(), w.id)
	if run.Halt != nil {
		t.Errorf("halt %+v", run.Halt)
	}
	if l := e.lanes(t, w.id)["a"]; l.Base != head {
		t.Errorf("lane base %s, the leftover commit %s", l.Base, head)
	}
	if n := strings.Count(gitOut(t, w.wt.Root, "log", "--format=%B"), "Gogol-Kind: leftover"); n != 1 {
		t.Errorf("%d leftover commits", n)
	}
}

// A commit one past the expected tip that is not gogol's leftover is not
// adopted: the run halts with run tree changed.
func TestForeignCommitNotAdopted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: prep, executor: shell, command: "echo p > prep.txt"}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	broken := newEngine(&treeFail{Store: e.store, n: 2}, map[string]engine.Executor{
		workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, e.stateDir, nil)
	if _, err := broken.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	// Replace the leftover commit by one with the same tree and parent, not
	// gogol's.
	tree := gitOut(t, w.wt.Root, "rev-parse", "HEAD^{tree}")
	parent := gitOut(t, w.wt.Root, "rev-parse", "HEAD^")
	foreign := gitOut(t, w.wt.Root, "-c", "user.name=x", "-c", "user.email=x@x", "commit-tree", tree, "-p", parent, "-m", "by hand")
	gitOut(t, w.wt.Root, "update-ref", "refs/heads/"+w.wt.Branch, foreign)
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("resume: %+v %v", res, err)
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Reason != runmodel.HaltRunTreeChanged {
		t.Errorf("halt %+v", run.Halt)
	}
}

// A lane's run commit is not the run's last commit: a guarded task in the
// run's tree after a lane that was never merged, and after one that was,
// reports no previous_commit_missing, in one orchestration and after a
// resume.
func TestLaneCommitIsNotTheRunsLastCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{
		"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}, "g": {"g/g.txt": "g\n"}, "h": {"h/h.txt": "h\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, checks: [{name: merge, command: "case $PWD in *candidate*) false;; esac"}]}
  - {id: g, executor: agent, runner: fake, prompt: p.md, writes: ["g/**"], depends_on: [a, b], trigger_rule: all_done}
  - {id: h, executor: agent, runner: fake, prompt: p.md, writes: ["h/**"], depends_on: [g]}
`)
	// h waits for a person once, so that it runs after a resume.
	// b ends after a's merge: the old way made b's commit the last one.
	human := executorFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		if r.TaskID == "b" {
			time.Sleep(500 * time.Millisecond)
		}
		res, err := agent.Execute(ctx, r)
		if r.TaskID == "h" && r.Attempt == 1 {
			res.Agent.Reply = `{"verdict":"human","reason":"look"}`
		}
		return res, err
	})
	res := e.runLanes(t, human, w, wf)
	st := e.taskStates(t, w.id)
	if st["a"] != runmodel.Succeeded || st["b"] != runmodel.Failed || st["g"] != runmodel.Succeeded || st["h"] != runmodel.NeedsHuman {
		t.Fatalf("status %s, states %v", res.Status, st)
	}
	if p := e.payload(t, w.id, "g", "task.succeeded"); p["previous_commit_missing"] != nil {
		t.Errorf("g: previous_commit_missing %v", p["previous_commit_missing"])
	}
	if _, err := e.resumeLanes(t, human, w.id, engine.Decisions{Retry: []string{"h"}}); err != nil {
		t.Fatal(err)
	}
	if p := e.payload(t, w.id, "h", "task.succeeded"); p == nil || p["previous_commit_missing"] != nil {
		t.Errorf("h: %v", p)
	}
}

// A failed move while another task waits for its retry: the orchestration
// ends instead of waiting (or spinning) for a retry that cannot start, and
// a resume completes the intent and runs the retry. The first orchestration
// runs on a clock that does not move, so r's retry is never due before a's
// move, however slowly a's lane gets there; the resume runs on the real
// clock, by which r's retry is due.
func TestStuckIntentWithRetryWaiting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	marker := filepath.Join(t.TempDir(), "failed-once")
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: r, executor: shell, command: "test -f `+marker+` || { touch `+marker+`; false; }", max_attempts: 2, retry_delay: 1s}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	lock := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir"), "index.lock")
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent {
				_ = os.WriteFile(lock, nil, 0o644)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	first := e.hookedEngine(agent, hook)
	first.SetClock(clocktest.New(time.Now()))
	res, err := first.RunIn(ctx, w.id, wf, w.wt.Root, &w.wt)
	if err != nil || ctx.Err() != nil {
		t.Fatalf("%+v %v (after %s)", res, err, time.Since(start))
	}
	st := e.taskStates(t, w.id)
	if st["a"] != runmodel.Running || st["r"] != runmodel.RetryWaiting || res.Status != runmodel.RunInterrupted {
		t.Fatalf("status %s, states %v; events %v", res.Status, st, e.eventTypes(t, w.id))
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	res, err = e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
}

// The candidate's checks run with the integrated attempt's context: its
// inputs, its iteration and its artifact directory. Here the check passes
// only in the second iteration and only with the input, so it passes on
// the candidate only if both are the attempt's.
func TestCandidateChecksKeepTheAttemptsContext(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: prep, executor: shell, command: "echo value > v.txt", writes: [v.txt], outputs: {files: {v: v.txt}}}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, depends_on: [prep], inputs: {v: prep.files.v}, max_iterations: 2,
     checks: [{name: ctx, command: 'grep -q value "$GOGOL_INPUT_V" && test "$GOGOL_ITERATION" = 2 && test "$GOGOL_ATTEMPT" = 2 && test -d "$GOGOL_ARTIFACT_DIR"'}]}
`)
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("status %s; lane %+v; events %v", res.Status, e.lanes(t, w.id)["a"], e.eventTypes(t, w.id))
	}
	if l := e.lanes(t, w.id)["a"]; l.Attempt != 2 || len(l.Checks) != 1 || l.Checks[0].Outcome != "succeeded" {
		t.Errorf("lane %+v", l)
	}
}

// No attempt starts between an integration's intent and its result: a
// lane's retry that comes due then waits for the merge.
func TestNoLaunchWhileIntentIsBeingMoved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}, "b": {"src/b/b.txt": "b\n"}}}
	var mu sync.Mutex
	bTries := 0
	ex := executorFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		if r.TaskID == "b" {
			mu.Lock()
			bTries++
			first := bTries == 1
			mu.Unlock()
			if first {
				time.Sleep(100 * time.Millisecond)
				now := time.Now()
				return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient, StartedAt: now, FinishedAt: now}, nil
			}
		}
		return agent.Execute(ctx, r)
	})
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, writes: ["src/b/**"], isolation: worktree, max_attempts: 2, retry_delay: 200ms, checks: [{name: ok, command: "true"}]}
`)
	// The intent of a is held open for a while, so that b's retry comes due
	// inside it.
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent && ev.TaskID == "a" {
				time.Sleep(time.Second)
			}
		}
	}
	res, err := e.hookedEngine(ex, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	evs := e.eventTypes(t, w.id)
	i, m := indexOf(evs, "a:lane.merge_intent"), indexOf(evs, "a:lane.merged")
	for _, ev := range evs[i:m] {
		if strings.HasSuffix(ev, ":task.running") {
			t.Errorf("%s between a's intent and its merge: %v", ev, evs)
		}
	}
	if count(evs, "b:task.running") != 2 {
		t.Errorf("b's attempts: %v", evs)
	}
}

// A candidate check that changes the candidate's tree and passes does not
// verify it: the task fails with merge_unverified naming the path, and
// nothing moves.
func TestCandidateCheckChangingTheTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree,
     checks: [{name: fix, command: "case $PWD in *candidate*) echo patched >> README;; esac; true"}]}
`)
	head := gitOut(t, w.wt.Root, "rev-parse", "HEAD")
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassMergeUnverified {
		t.Errorf("class %s", a.ErrorClass)
	}
	if p := e.payload(t, w.id, "a", "task.failed"); !strings.Contains(fmt.Sprint(p["reason"]), "README") {
		t.Errorf("failure %v", p)
	}
	evs := e.eventTypes(t, w.id)
	if indexOf(evs, "a:lane.merge_intent") >= 0 || gitOut(t, w.wt.Root, "rev-parse", "HEAD") != head {
		t.Errorf("moved: %v", evs)
	}
}

// The candidate's tree is hashed after each check: a check that changes
// it fails the integration although the next check puts it back, and that
// next check does not run on the changed tree.
func TestCandidateCheckChangingAndRestoringTheTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree,
     checks: [{name: change, command: "case $PWD in *candidate*) cp README README.orig; echo patched >> README;; esac; true"},
              {name: restore, command: "if [ -f README.orig ]; then mv README.orig README; fi; true"}]}
`)
	head := gitOut(t, w.wt.Root, "rev-parse", "HEAD")
	res := e.runLanes(t, agent, w, wf)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("status %s; events %v", res.Status, e.eventTypes(t, w.id))
	}
	if a := e.lastAttempt(w.id, "a"); a.ErrorClass != executor.ClassMergeUnverified {
		t.Errorf("class %s", a.ErrorClass)
	}
	p := e.payload(t, w.id, "a", "task.failed")
	if r := fmt.Sprint(p["reason"]); !strings.Contains(r, "README") {
		t.Errorf("failure %v", p)
	}
	evs := e.eventTypes(t, w.id)
	if indexOf(evs, "a:lane.merge_intent") >= 0 || gitOut(t, w.wt.Root, "rev-parse", "HEAD") != head {
		t.Errorf("moved: %v", evs)
	}
	if checks := e.lanes(t, w.id)["a"].Checks; len(checks) != 1 || checks[0].Name != "change" {
		t.Errorf("candidate checks %+v: restore ran on the changed tree", checks)
	}
}

// A leftover commit whose files are not what the worktree holds is not
// adopted: here the commit's tree is replaced by one that lacks prep.txt
// while the worktree still has it (untracked), with the same trailers.
func TestLeftoverWithOtherTreeNotAdopted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: prep, executor: shell, command: "echo p > prep.txt"}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	broken := newEngine(&treeFail{Store: e.store, n: 2}, map[string]engine.Executor{
		workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, e.stateDir, nil)
	if _, err := broken.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	// Same message and parent, the parent's tree: the commit's content is
	// not the expected tree, though the worktree's files hash to it.
	msg := gitOut(t, w.wt.Root, "log", "-1", "--format=%B", "HEAD")
	parent := gitOut(t, w.wt.Root, "rev-parse", "HEAD^")
	forged := gitOut(t, w.wt.Root, "-c", "user.name=x", "-c", "user.email=x@x", "commit-tree", parent+"^{tree}", "-p", parent, "-m", msg)
	gitOut(t, w.wt.Root, "update-ref", "refs/heads/"+w.wt.Branch, forged)
	gitOut(t, w.wt.Root, "read-tree", forged) // the index follows; prep.txt is untracked now
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("resume: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	run, _ := e.db.GetRun(context.Background(), w.id)
	if run.Halt == nil || run.Halt.Reason != runmodel.HaltRunTreeChanged {
		t.Errorf("halt %+v", run.Halt)
	}
}

// A reserved lane whose worktree was changed before any attempt worked in
// it is not taken over: the resume is refused naming the path and the way
// on; once the worktree is removed, the resume makes it again, and the
// change is in no commit.
func TestReservedLaneWithChangesRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	if _, err := e.crashEngine(t, agent, runmodel.EventLaneCreated, "").RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	l := e.lanes(t, w.id)["a"]
	if l.State != runmodel.LaneReserved {
		t.Fatalf("lane %+v", l)
	}
	writeIn(t, l.Path, "src/a/planted.txt", "not the agent's\n")
	_, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err == nil || !strings.Contains(err.Error(), "src/a/planted.txt") || !strings.Contains(err.Error(), "git worktree remove --force") {
		t.Fatalf("resume: %v", err)
	}
	if len(agent.of("a")) != 0 {
		t.Fatal("an attempt ran")
	}
	gitOut(t, w.wt.Root, "worktree", "remove", "--force", l.Path)
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume after removing: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if strings.Contains(gitOut(t, w.wt.Root, "log", "--all", "--name-only", "--format="), "planted.txt") {
		t.Error("a commit holds planted.txt")
	}
}

// A resume completes an open intent before it runs done_if probes in the
// run's tree; while the move still fails, no probe runs.
func TestIntentCompletedBeforeProbes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	probes := filepath.Join(t.TempDir(), "probes")
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wf := laneWF(t, 2, `  - {id: p, executor: shell, command: "true", done_if: {command: "git rev-parse HEAD >> `+probes+`; exit 1"}}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	lock := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir"), "index.lock")
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent {
				_ = os.WriteFile(lock, nil, 0o644)
			}
		}
	}
	// p's end cannot be stored: the run stops with p Running.
	e.store.set(func(tr runmodel.Transition) bool { return tr.TaskID == "p" && tr.Event != "task.running" })
	if _, err := e.hookedEngine(agent, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err == nil {
		t.Fatal("the injected failure did not stop the run")
	}
	e.store.set(nil)
	// Probed (not done), then a's move fails.
	if _, err := e.hookedEngine(agent, hook).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if l := e.lanes(t, w.id)["a"]; l.State != runmodel.LaneIntended || len(lines(t, probes)) != 1 {
		t.Fatalf("lane %+v, probes %v; events %v", l, lines(t, probes), e.eventTypes(t, w.id))
	}
	// Still locked: the move fails again, and no probe runs.
	if _, err := e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if got := lines(t, probes); len(got) != 1 {
		t.Errorf("a probe ran with the intent open: %v", got)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := e.hookedEngine(agent, nil).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	l := e.lanes(t, w.id)["a"]
	got := lines(t, probes)
	if l.State != runmodel.LaneMerged || len(got) != 2 || got[1] != l.Candidate {
		t.Errorf("lane %+v, probes %v (the second must see the merge)", l, got)
	}
	if evs := e.eventTypes(t, w.id); count(evs, "a:lane.move_failed") != 2 || count(evs, "a:lane.merged") != 1 {
		t.Errorf("events %v", evs)
	}
}

// While a merge intent is open, decisions judged against the run's tree
// (--approve, accepting changes, assumption decisions) are refused before
// anything changes, whether the move then fails again or succeeds; after a
// plain resume has merged, the approval is judged against the merged tree.
func TestApproveRefusedWhileIntentOpen(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"h": {"h/h.txt": "h\n"}, "a": {"src/a/a.txt": "a\n"}}}
	ex := executorFunc(func(ctx context.Context, r executor.Request) (executor.Result, error) {
		res, err := agent.Execute(ctx, r)
		if r.TaskID == "h" {
			res.Agent.Reply = `{"verdict":"human","reason":"look"}`
		}
		return res, err
	})
	wf := laneWF(t, 2, `  - {id: h, executor: agent, runner: fake, prompt: p.md, writes: ["h/**"]}
  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	lock := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--absolute-git-dir"), "index.lock")
	hook := func(step runmodel.LaneStep) {
		for _, ev := range step.Events {
			if ev.Type == runmodel.EventLaneIntent {
				_ = os.WriteFile(lock, nil, 0o644)
			}
		}
	}
	if _, err := e.hookedEngine(ex, hook).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt); err != nil {
		t.Fatal(err)
	}
	if st := e.taskStates(t, w.id); st["h"] != runmodel.NeedsHuman || e.lanes(t, w.id)["a"].State != runmodel.LaneIntended {
		t.Fatalf("states %v, lane %+v", st, e.lanes(t, w.id)["a"])
	}
	refused := func(when string) {
		t.Helper()
		before := e.eventTypes(t, w.id)
		head := gitOut(t, w.wt.Root, "rev-parse", "HEAD")
		_, err := e.hookedEngine(ex, nil).Resume(context.Background(), w.id, engine.Decisions{Approve: []string{"h"}})
		if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "gogol resume "+w.id) {
			t.Fatalf("%s: approve: %v", when, err)
		}
		if after := e.eventTypes(t, w.id); len(after) != len(before) || gitOut(t, w.wt.Root, "rev-parse", "HEAD") != head {
			t.Errorf("%s: the refused approval changed something: %v", when, after[len(before):])
		}
	}
	refused("after the failed move")
	// A plain resume with the index still locked: the move fails again.
	if _, err := e.hookedEngine(ex, nil).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	refused("after a second failed move")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := e.hookedEngine(ex, nil).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if l := e.lanes(t, w.id)["a"]; l.State != runmodel.LaneMerged {
		t.Fatalf("lane %+v", l)
	}
	// The merge changed the tree h was judged on: a plain approval is now
	// refused naming the merged path, and one that accepts it is taken.
	_, err := e.hookedEngine(ex, nil).Resume(context.Background(), w.id, engine.Decisions{Approve: []string{"h"}})
	if err == nil || !strings.Contains(err.Error(), "src/a/a.txt") {
		t.Fatalf("plain approve after the merge: %v", err)
	}
	res, err := e.hookedEngine(ex, nil).Resume(context.Background(), w.id,
		engine.Decisions{Approve: []string{"h"}, AcceptChanges: []string{"h"}, Reason: "the merge is a"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("approve after the merge: %+v %v; events %v", res, err, e.eventTypes(t, w.id))
	}
}
