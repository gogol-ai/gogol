//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// A loop that rolls back to the task start. These tests use real
// git repositories.

const rbLoop = `
  - {id: fix, ` + agentTask + `, max_iterations: 3, rollback: task_start, checks: [{name: ok, command: "true"}]}
`

const failVerdict = `{"verdict":"fail","reason":"not yet"}`

// seen is what an attempt found in its working directory when it started.
type seen struct {
	a, runMode       string
	b, c, gen, ignor bool
}

func look(dir string) seen {
	var s seen
	b, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	s.a = string(b)
	if fi, err := os.Stat(filepath.Join(dir, "run.sh")); err == nil {
		s.runMode = fi.Mode().Perm().String()
	}
	exists := func(p string) bool { _, err := os.Lstat(filepath.Join(dir, p)); return err == nil }
	s.b, s.c, s.gen, s.ignor = exists("b.txt"), exists("c.txt"), exists("gen"), exists("build.log")
	return s
}

// debris makes every kind of change: a modified, a deleted, a new file, a
// new directory tree, a mode change, and an ignored file.
func debris(dir string) {
	f, _ := os.OpenFile(filepath.Join(dir, "a.txt"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("junk\n")
	f.Close()
	os.Remove(filepath.Join(dir, "b.txt"))
	os.WriteFile(filepath.Join(dir, "c.txt"), []byte("new\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "gen", "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "gen", "sub", "x.go"), []byte("package sub\n"), 0o644)
	os.Chmod(filepath.Join(dir, "run.sh"), 0o755)
	os.WriteFile(filepath.Join(dir, "build.log"), []byte("log\n"), 0o644)
}

var rbFiles = map[string]string{"a.txt": "hello\n", "b.txt": "keep\n", "run.sh": "#!/bin/sh\n", ".gitignore": "*.log\n"}

// Iteration 1's edits are gone when iteration 2 starts, the ignored file is
// left alone, and the edits of the passing iteration are kept and anchored.
// The rollback leaves its evidence, a chained event and a stored record
// whose tree after is the task start's.
func TestRollbackRestoresTaskStart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, rbFiles)
	var mu sync.Mutex
	var looks []seen
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		mu.Lock()
		looks = append(looks, look(r.WorkDir))
		mu.Unlock()
		if r.Iteration <= 1 {
			debris(r.WorkDir)
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
		}
		writeIn(t, r.WorkDir, "d.txt", "done\n")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	res := e.runWT(t, agent, w, rbLoop)
	if res.Status != runmodel.RunSucceeded || len(looks) != 2 {
		t.Fatalf("res = %+v, attempts = %d", res, len(looks))
	}
	want := seen{a: "hello\n", runMode: "-rw-r--r--", b: true}
	if got := looks[1]; got.a != want.a || got.runMode != want.runMode || !got.b || got.c || got.gen {
		t.Errorf("iteration 2 started in %+v, want %+v", got, want)
	}
	if !looks[1].ignor {
		t.Error("the ignored file was removed")
	}
	root := w.wt.Root
	if readIn(t, root, "d.txt") != "done\n" || readIn(t, root, "a.txt") != "hello\n" {
		t.Error("the passing iteration's edit is not kept")
	}
	if _, err := os.Stat(filepath.Join(root, "gen")); !os.IsNotExist(err) {
		t.Errorf("gen/ still there: %v", err)
	}

	atts := e.attempts(w.id, "fix")
	if len(atts) != 2 || atts[0].RollbackFrom != 0 || atts[1].RollbackFrom != 1 || atts[1].Iteration != 2 {
		t.Fatalf("attempts = %+v", atts)
	}
	rb := atts[1].Rollback
	base := baseHash(t, e, w.id, "fix", 1)
	if rb == nil || rb.RolledBackAttempt != 1 || rb.BaseAttempt != 1 || rb.TreeAfter != base || rb.BaseTreeSHA256 != base ||
		rb.Restored != 3 || rb.Removed != 2 || rb.DirsRemoved != 2 || rb.Paths != 5 || rb.TreeBefore == base ||
		rb.BetweenChanged == nil || *rb.BetweenChanged != 0 || rb.Recovered || len(rb.Errors) != 0 || rb.PatchBytes == 0 {
		t.Fatalf("rollback = %+v", rb)
	}
	if atts[1].TreeSHA256 == "" || atts[1].CommitSHA == "" {
		t.Errorf("the passing attempt is not anchored: %+v", atts[1])
	}

	dir := filepath.Join(e.stateDir, "runs", w.id, "rollback", "fix.1")
	for _, p := range []string{"before.json", "changes.json", "patch.diff", "after/files/c.txt", "after/files/gen/sub/x.go", "after/files/a.txt"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("evidence %s: %v", p, err)
		}
	}
	patch := readIn(t, dir, "patch.diff")
	for _, s := range []string{"+junk", "deleted file mode", "new file mode", "new mode 100755"} {
		if !strings.Contains(patch, s) {
			t.Errorf("patch lacks %q:\n%s", s, patch)
		}
	}
	if rb.Patch != filepath.Join("runs", w.id, "rollback", "fix.1", "patch.diff") {
		t.Errorf("patch path = %q", rb.Patch)
	}
	notes := filepath.Join(e.stateDir, "runs", w.id, "artifacts", "fix", "notes", "rollback")
	for _, p := range []string{"attempt-1.patch", "attempt-1.json"} {
		if _, err := os.Stat(filepath.Join(notes, p)); err != nil {
			t.Errorf("notes copy %s: %v", p, err)
		}
	}

	evs, err := e.db.Events(context.Background(), w.id)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, ev := range evs {
		if ev.Type != runmodel.EventRolledBack {
			continue
		}
		n++
		var p map[string]any
		if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil || ev.TaskID != "fix" || ev.Hash == "" {
			t.Fatalf("event = %+v, %v", ev, err)
		}
		if p["attempt"] != 2.0 || p["rolled_back_attempt"] != 1.0 || p["tree_after"] != base || p["restored"] != 3.0 || p["recovered"] != false {
			t.Errorf("event payload = %v", p)
		}
		if got := engine.RollbackFromEvent(p); got == nil || got.TreeAfter != base {
			t.Errorf("record from the event = %+v", got)
		}
	}
	if n != 1 {
		t.Errorf("%d rolled_back events", n)
	}
	if !strings.Contains(e.lastEvent(w.id, "fix", "task.running"), `"rollback_from":1`) {
		t.Errorf("start event: %s", e.lastEvent(w.id, "fix", "task.running"))
	}
}

// A failed last iteration keeps its tree for the operator: only the
// iterations before it are rolled back.
func TestRollbackFailedLastIterationKeepsTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	dir := rw.wt.Root
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		writeIn(t, r.WorkDir, fmt.Sprintf("it%d.txt", r.Iteration), "x")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
	})
	id, res := e.runInWT(t, agent, strings.Replace(rbLoop, "max_iterations: 3", "max_iterations: 2", 1), rw)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "it1.txt")); !os.IsNotExist(err) {
		t.Errorf("iteration 1's file still there: %v", err)
	}
	if readIn(t, dir, "it2.txt") != "x" {
		t.Error("the last iteration's tree was not kept")
	}
	if n := len(e.events(id, "fix", runmodel.EventRolledBack)); n != 1 {
		t.Errorf("%d rollbacks, want 1", n)
	}
}

// A human verdict stops the loop and keeps the tree; a --retry is the
// operator's choice and does not roll back either.
func TestRollbackNotOnHumanOrRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	dir := rw.wt.Root
	var sawJunk atomic.Bool
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.Attempt == 1 {
			writeIn(t, r.WorkDir, "junk.txt", "j")
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"human","reason":"unsure"}`}}
		}
		_, err := os.Stat(filepath.Join(r.WorkDir, "junk.txt"))
		sawJunk.Store(err == nil)
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	id, res := e.runInWT(t, agent, rbLoop, rw)
	if res.Status != runmodel.RunNeedsHuman || readIn(t, dir, "junk.txt") != "j" {
		t.Fatalf("res = %+v", res)
	}
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"fix"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if !sawJunk.Load() {
		t.Error("a --retry rolled back")
	}
	if n := len(e.events(id, "fix", runmodel.EventRolledBack)); n != 0 {
		t.Errorf("%d rollbacks, want 0", n)
	}
}

// A task-start copy that does not match its record stops the rollback
// before anything is restored: the attempt is rollback_failed, its work
// does not run, the task fails without another try, and the tree is left
// as the failed iteration left it.
func TestRollbackFailedRestore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	dir := rw.wt.Root
	var calls atomic.Int32
	var id string
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		calls.Add(1)
		writeIn(t, r.WorkDir, "a.txt", "broken\n")
		cp := guard.CopyPath(filepath.Join(e.stateDir, "runs", id, "guard", "fix.1"), "a.txt")
		os.Chmod(cp, 0o644)
		if err := os.WriteFile(cp, []byte("forged\n"), 0o644); err != nil {
			t.Error(err)
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
	})
	id = rw.id
	res, err := e.verifyEngine(agent).RunIn(context.Background(), id, parseWF(t, rbLoop), dir, &rw.wt)
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if calls.Load() != 1 {
		t.Errorf("the work ran %d times", calls.Load())
	}
	e.wantStates(id, map[string]runmodel.TaskState{"fix": runmodel.Failed})
	atts := e.attempts(id, "fix")
	a := atts[len(atts)-1]
	if len(atts) != 2 || a.Outcome != executor.OutcomeInfraError || a.ErrorClass != executor.ClassRollbackFailed ||
		!strings.Contains(a.Error, "a.txt") || !strings.Contains(a.Error, "did not run") || a.Rollback == nil {
		t.Fatalf("attempts = %+v", atts)
	}
	if readIn(t, dir, "a.txt") != "broken\n" {
		t.Error("the tree was changed")
	}
	if n := len(e.events(id, "fix", runmodel.EventRolledBack)); n != 0 {
		t.Errorf("%d rolled_back events", n)
	}
}

// A crash during a rollback, after its evidence or after its restore, is
// finished on resume before any attempt starts; the record says recovered.
func TestRollbackCrashRecovered(t *testing.T) {
	for _, stage := range []string{"evidence", "restored"} {
		t.Run(stage, func(t *testing.T) {
			e := newEnv(t)
			rw := newWTRun(t, e, rbFiles)
			dir := rw.wt.Root
			var stopped atomic.Bool
			engine.SetRollbackHook(func(s string) bool {
				if s == stage && !stopped.Swap(true) {
					e.store.set(func(runmodel.Transition) bool { return true })
					return true
				}
				return false
			})
			t.Cleanup(func() { engine.SetRollbackHook(nil) })
			var mu sync.Mutex
			var looks []seen
			agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
				mu.Lock()
				looks = append(looks, look(r.WorkDir))
				mu.Unlock()
				if r.Iteration <= 1 {
					debris(r.WorkDir)
					return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
				}
				return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
			})
			id := rw.id
			if _, err := e.verifyEngine(agent).RunIn(context.Background(), id, parseWF(t, rbLoop), dir, &rw.wt); err == nil {
				t.Fatal("expected an orchestration error")
			}
			e.store.set(nil)
			if len(looks) != 1 {
				t.Fatalf("%d attempts ran before the crash", len(looks))
			}
			res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
			if err != nil || res.Status != runmodel.RunSucceeded {
				t.Fatalf("res = %+v, %v", res, err)
			}
			if len(looks) != 2 || looks[1].a != "hello\n" || !looks[1].b || looks[1].c || looks[1].gen {
				t.Fatalf("looks = %+v", looks)
			}
			evs := e.events(id, "fix", runmodel.EventRolledBack)
			if len(evs) != 1 || !strings.Contains(evs[0], `"recovered":true`) {
				t.Fatalf("events = %v", evs)
			}
			atts := e.attempts(id, "fix")
			if len(atts) != 3 || atts[1].RollbackFrom != 1 || atts[1].Rollback == nil || !atts[1].Rollback.Recovered ||
				atts[1].Rollback.TreeAfter != baseHash(t, e, id, "fix", 1) || atts[2].RollbackFrom != 0 {
				t.Fatalf("attempts = %+v", atts)
			}
		})
	}
}

// An attempt after a rollback never continues the session of the attempt
// that was rolled back, even from a snapshot that sets both.
func TestRollbackStartsFreshSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	dir := rw.wt.Root
	w := parseWF(t, `
  - {id: a, `+followTask+`, max_iterations: 3, checks: [{name: tests, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	w.Tasks[0].Rollback = workflow.RollbackTaskStart
	agent := &sessionAgent{}
	id := rw.id
	res, err := e.verifyEngine(agent).RunIn(context.Background(), id, w, dir, &rw.wt)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if got := agent.continued(); !sameStrings(got, []string{"", ""}) {
		t.Fatalf("continued = %q", got)
	}
	if n := len(e.events(id, "a", runmodel.EventRolledBack)); n != 1 {
		t.Errorf("%d rollbacks", n)
	}
}

// The review after a rollback sees only the new attempt's changes, and is
// told the tree was rolled back.
func TestRollbackReviewDiff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	dir := rw.wt.Root
	agent := &reviewAgent{}
	agent.work = func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration <= 1 {
			writeIn(t, dir, "junk.go", "package a // junk\n")
		} else {
			writeIn(t, dir, "good.go", "package a // good\n")
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	agent.review = func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration <= 1 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"fail","reason":"wrong file"}`}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}
	id, res := e.runInWT(t, agent, `
  - {id: a, `+agentTask+`, `+reviewSpec+`, max_iterations: 2, rollback: task_start, checks: [{name: ok, command: "true"}]}
`, rw)
	if res.Status != runmodel.RunSucceeded || agent.reviewCount() != 2 {
		t.Fatalf("res = %+v, reviews = %d", res, agent.reviewCount())
	}
	block := agent.reviews[1].Agent.Review
	since := section(block, "changed paths since the task started")
	if strings.Contains(since, "junk.go") || !strings.Contains(since, "good.go") {
		t.Errorf("since the task started: %q\n%s", since, block)
	}
	if between := section(block, "changed between attempts of this task, not by it"); !strings.Contains(between,
		"the tree was rolled back to the task start before attempt 2 (restored 0, removed 1)") {
		t.Errorf("between attempts: %q", between)
	}
	_ = id
}

// A tree that still differs from the task start after the restore (here a
// file written behind the restore's back) is rollback_failed, naming the
// path and both hashes; the work does not run.
func TestRollbackTreeDiffersAfterRestore(t *testing.T) {
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	dir := rw.wt.Root
	engine.SetRollbackHook(func(s string) bool {
		if s == "restored" {
			writeIn(t, dir, "sneaked.txt", "s")
		}
		return false
	})
	t.Cleanup(func() { engine.SetRollbackHook(nil) })
	var calls atomic.Int32
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		calls.Add(1)
		writeIn(t, r.WorkDir, "c.txt", "new")
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
	})
	id, res := e.runInWT(t, agent, rbLoop, rw)
	if res.Status != runmodel.RunFailed || calls.Load() != 1 {
		t.Fatalf("res = %+v, calls = %d", res, calls.Load())
	}
	a := e.lastAttempt(id, "fix")
	base := baseHash(t, e, id, "fix", 1)
	if a.ErrorClass != executor.ClassRollbackFailed || !strings.Contains(a.Error, "sneaked.txt") || !strings.Contains(a.Error, base) {
		t.Fatalf("attempt = %+v", a)
	}
	if n := len(e.events(id, "fix", runmodel.EventRolledBack)); n != 0 {
		t.Errorf("%d rolled_back events", n)
	}
}

// A failed iteration that changed nothing is still rolled back: no path,
// the tree already the task start's, the event recorded.
func TestRollbackNothingChanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rw := newWTRun(t, e, rbFiles)
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration <= 1 {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: failVerdict}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	id, res := e.runInWT(t, agent, rbLoop, rw)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	rb := e.lastAttempt(id, "fix").Rollback
	if rb == nil || rb.Paths != 0 || rb.Restored != 0 || rb.Removed != 0 || rb.TreeBefore != rb.TreeAfter {
		t.Fatalf("rollback = %+v", rb)
	}
	if n := len(e.events(id, "fix", runmodel.EventRolledBack)); n != 1 {
		t.Errorf("%d rolled_back events", n)
	}
}

// runInWT is runIn in the run's own worktree w, where a rollback runs.
func (e *env) runInWT(t *testing.T, agent engine.Executor, y string, w wtRun) (string, engine.Result) {
	t.Helper()
	return w.id, e.runWT(t, agent, w, y)
}
