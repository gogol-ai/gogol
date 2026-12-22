//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Rollbacks of interrupted attempts.

// eligibleTask is a guarded, retry_safe agent task: rollback-eligible in a
// worktree run once its runner confines itself.
const eligibleTask = "\n  - {id: g, " + agentTask + ", retry_safe: true, max_attempts: 3, writes: [\"**\"]}\n"

// ownSandboxed gives every agent task of w a runner that confines itself
// (own_sandbox), so that its attempts are rollback-eligible in a worktree
// run without gogol's sandbox.
func ownSandboxed(t *testing.T, w *workflow.Workflow) *workflow.Workflow {
	t.Helper()
	res, err := runner.New("", "").Resolve("codex")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Spec.OwnSandbox {
		t.Fatal("codex does not confine itself")
	}
	b, err := json.Marshal(res.Spec)
	if err != nil {
		t.Fatal(err)
	}
	for i := range w.Tasks {
		if w.Tasks[i].Executor == workflow.ExecutorAgent {
			w.Tasks[i].Config[runner.ConfigRunnerSpec] = string(b)
		}
	}
	return w
}

// edit applies a map of path -> content in dir; "" removes the path.
func edit(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(dir, p)
		if c == "" {
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeIn(t, dir, p, c)
	}
}

// crashEligible runs y in w's worktree with an agent whose first attempt
// of g edits files and then dies before its judgement is stored: the run
// is left Running, the attempt released and unjudged. extra runs inside
// the attempt, after the edits.
func (e *env) crashEligible(t *testing.T, w wtRun, y string, files map[string]string, extra func(r executor.Request)) {
	t.Helper()
	e.crashEligibleWF(t, w, parseWF(t, y), "g", files, extra)
}

// crashEligibleWF is crashEligible for workflow wf and task.
func (e *env) crashEligibleWF(t *testing.T, w wtRun, wf *workflow.Workflow, task string, files map[string]string, extra func(r executor.Request)) {
	t.Helper()
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		edit(t, r.WorkDir, files)
		if extra != nil {
			extra(r)
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	e.store.dieAtJudgement.Store(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.verifyEngine(agent).RunIn(context.Background(), w.id, ownSandboxed(t, wf), w.wt.Root, &w.wt)
	}()
	<-done
	e.store.dieAtJudgement.Store(false)
	e.wantStates(w.id, map[string]runmodel.TaskState{task: runmodel.Running})
}

// onHook runs fn once, at point, in whatever goroutine passes it.
func onHook(t *testing.T, point string, fn func()) {
	t.Helper()
	var once sync.Once
	engine.SetAttemptHook(func(p string) {
		if p == point {
			once.Do(fn)
		}
	})
	t.Cleanup(func() { engine.SetAttemptHook(nil) })
}

// gitTry runs git in dir and returns its error, for a command expected to
// fail.
func gitTry(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	return cmd.Run()
}

// leftovers lists the git lock files and gogol's private files of the run
// under the repository's git directory.
func leftovers(t *testing.T, top string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(filepath.Join(top, ".git"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".lock") || strings.HasPrefix(d.Name(), "gogol-")) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// resumeWith resumes w's run with an agent that records the tree it found
// and passes.
func (e *env) resumeWith(t *testing.T, w wtRun, d engine.Decisions, seen *[]map[string]string, ran *atomic.Int32) (engine.Result, error) {
	t.Helper()
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if ran != nil {
			ran.Add(1)
		}
		if seen != nil {
			m := map[string]string{}
			for _, p := range []string{"a.go", "b.go", "new.go", "sub/c.go", "staged.go"} {
				if b, err := os.ReadFile(filepath.Join(r.WorkDir, p)); err == nil {
					m[p] = string(b)
				}
			}
			*seen = append(*seen, m)
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	})
	return e.verifyEngine(agent).Resume(context.Background(), w.id, d)
}

func baseFiles() map[string]string {
	return map[string]string{"a.go": "package a\n", "b.go": "package b\n", "sub/c.go": "package sub\n"}
}

// Killed while the agent of an eligible task had edited, created and
// removed files: resume undoes the attempt, records the intent before the
// rollback, and the task runs again on the tree the attempt started from.
func TestInterruptedAttemptRolledBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n", "new.go": "new\n", "sub/c.go": "", "deep/x/y.go": "y\n"}, nil)
	a := e.lastAttempt(w.id, "g")
	if !a.Eligible() || a.Judgement != "" || a.PGID == 0 {
		t.Fatalf("attempt = %+v", a)
	}
	cp := filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1", "checkpoint.json")
	var c runmodel.Checkpoint
	if b, err := os.ReadFile(cp); err != nil || json.Unmarshal(b, &c) != nil || c.Head != w.wt.BaseCommit || c.Branch != w.wt.Branch || c.HEAD != w.wt.Branch {
		t.Fatalf("checkpoint %+v %v", c, err)
	}
	var seen []map[string]string
	res, err := e.resumeWith(t, w, engine.Decisions{}, &seen, nil)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	want := map[string]string{"a.go": "package a\n", "b.go": "package b\n", "sub/c.go": "package sub\n"}
	if len(seen) != 1 || !sameMap(seen[0], want) {
		t.Fatalf("attempt 2 saw %v", seen)
	}
	if _, err := os.Stat(filepath.Join(w.wt.Root, "deep")); err == nil {
		t.Error("emptied directory left")
	}
	types := e.taskEventTypes(t, w.id, "g")
	i, r := indexOf(types, runmodel.EventRollbackIntent), indexOf(types, runmodel.EventRolledBack)
	if i < 0 || r < i || types[i-1] != "task.interrupted" || types[r-1] != "task.pending" {
		t.Fatalf("events %v", types)
	}
	atts := e.attempts(w.id, "g")
	rb := atts[0].InterruptedRollback
	if rb == nil || rb.Outcome != runmodel.RollbackDone || rb.TreeAfter != rb.BaseTreeSHA256 || rb.IntentSeq == 0 ||
		rb.Restored != 2 || rb.Removed != 2 || atts[0].Rollback != nil {
		t.Fatalf("record = %+v", rb)
	}
	p := e.payload(t, w.id, "g", runmodel.EventRolledBack)
	if p["cause"] != "interrupted" || p["checkpoint_head"] != w.wt.BaseCommit || p["intent_seq"] != float64(rb.IntentSeq) {
		t.Fatalf("rolled_back = %v", p)
	}
	for _, f := range []string{"patch.diff", "changes.json", "before.json", "restoring"} {
		if _, err := os.Stat(filepath.Join(e.stateDir, "runs", w.id, "rollback", "g.1.interrupted", f)); err != nil {
			t.Errorf("evidence %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, "runs", w.id, "artifacts", "g", "notes", "rollback", "attempt-1.interrupted.patch")); err != nil {
		t.Errorf("notes: %v", err)
	}
	if atts[0].Outcome != executor.OutcomeUnknown || len(atts) != 2 {
		t.Fatalf("attempts = %+v", atts)
	}
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// The last allowed attempt is rolled back, and the task is Failed.
func TestInterruptedRollbackNoAttemptLeft(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	y := strings.Replace(eligibleTask, "max_attempts: 3", "max_attempts: 2", 1)
	e.crashEligible(t, w, strings.Replace(y, "max_attempts: 2", "max_attempts: 1", 1), map[string]string{"a.go": "edited\n"}, nil)
	var ran atomic.Int32
	res, err := e.resumeWith(t, w, engine.Decisions{}, nil, &ran)
	if err == nil && res.Status == runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	_ = err
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	if ran.Load() != 0 || readIn(t, w.wt.Root, "a.go") != "package a\n" {
		t.Fatalf("ran %d, a.go %q", ran.Load(), readIn(t, w.wt.Root, "a.go"))
	}
	if p := e.payload(t, w.id, "g", runmodel.EventRolledBack); p["cause"] != "interrupted" {
		t.Fatalf("rolled_back = %v", p)
	}
}

// The agent committed before gogol died: branch_moved, nothing changed,
// --retry refused, and the branch put back completes the rollback.
func TestInterruptedBranchMovedThenPutBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, func(r executor.Request) {
		gitOut(t, r.WorkDir, "commit", "-q", "-am", "agent's own commit")
	})
	agentCommit := w.head(t)
	var ran atomic.Int32
	res, err := e.resumeWith(t, w, engine.Decisions{}, nil, &ran)
	if err != nil || ran.Load() != 0 {
		t.Fatalf("res = %+v, %v, ran %d", res, err, ran.Load())
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Interrupted})
	a := e.lastAttempt(w.id, "g")
	if a.ErrorClass != executor.ClassBranchMoved || a.InterruptedRollback != nil || len(res.PendingRollbacks) != 1 ||
		!strings.Contains(res.PendingRollbacks[0].Reason, w.wt.BaseCommit) {
		t.Fatalf("attempt %+v, pending %+v", a, res.PendingRollbacks)
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" || w.head(t) != agentCommit {
		t.Fatal("something changed after branch_moved")
	}
	if indexOf(e.taskEventTypes(t, w.id, "g"), runmodel.EventRollbackIntent) >= 0 {
		t.Fatal("an intent was written")
	}
	// --retry is refused, changing nothing.
	_, err = e.resumeWith(t, w, engine.Decisions{Retry: []string{"g"}}, nil, &ran)
	if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "--fail g") || !strings.Contains(err.Error(), agentCommit) {
		t.Fatalf("err = %v", err)
	}
	// A plain resume again: still pending.
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, &ran); err != nil || ran.Load() != 0 {
		t.Fatalf("err %v ran %d", err, ran.Load())
	}
	// The operator puts the branch back (keeping the agent's edit in the
	// tree): the rollback completes and the task runs again.
	gitOut(t, w.wt.Root, "reset", "-q", "--soft", w.wt.BaseCommit)
	var seen []map[string]string
	res, err = e.resumeWith(t, w, engine.Decisions{}, &seen, &ran)
	if err != nil || res.Status != runmodel.RunSucceeded || len(seen) != 1 || seen[0]["a.go"] != "package a\n" {
		t.Fatalf("res = %+v, %v, seen %v", res, err, seen)
	}
	types := e.taskEventTypes(t, w.id, "g")
	if i := indexOf(types, runmodel.EventRollbackIntent); i < 0 || types[i+1] != "task.pending" {
		t.Fatalf("events %v", types)
	}
}

// --fail of a pending rollback abandons it, leaving everything as found;
// a later --retry runs on the tree as it is.
func TestInterruptedRollbackAbandoned(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, func(r executor.Request) {
		gitOut(t, r.WorkDir, "commit", "-q", "-am", "agent's own commit")
	})
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	agentCommit := w.head(t)
	if _, err := e.resumeWith(t, w, engine.Decisions{Fail: []string{"g"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	p := e.payload(t, w.id, "g", runmodel.EventRollbackAbandoned)
	if p["intent_seq"] != float64(0) || p["checkpoint_head"] != w.wt.BaseCommit || p["current_head"] != agentCommit || p["restore_begun"] != false {
		t.Fatalf("abandoned = %v", p)
	}
	types := e.taskEventTypes(t, w.id, "g")
	if n := len(types); types[n-1] != runmodel.EventRollbackAbandoned || types[n-2] != "task.failed" {
		t.Fatalf("events %v", types)
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" || w.head(t) != agentCommit {
		t.Fatal("abandonment changed the tree")
	}
	var seen []map[string]string
	res, err := e.resumeWith(t, w, engine.Decisions{Retry: []string{"g"}}, &seen, nil)
	if err != nil || res.Status != runmodel.RunSucceeded || seen[0]["a.go"] != "edited\n" {
		t.Fatalf("res %+v err %v seen %v", res, err, seen)
	}
}

// A first resume deciding about the crashed eligible attempt is refused
// before anything is reconciled; a plain resume then rolls it back.
func TestInterruptedRollbackDecisionsBeforeReconciliation(t *testing.T) {
	t.Parallel()
	for _, d := range []engine.Decisions{{Retry: []string{"g"}}, {Fail: []string{"g"}}} {
		e := newEnv(t)
		w := newWTRun(t, e, baseFiles())
		e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
		before, _ := e.db.Events(context.Background(), w.id)
		_, err := e.resumeWith(t, w, d, nil, nil)
		if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "not decided yet") {
			t.Fatalf("%+v: err = %v", d, err)
		}
		after, _ := e.db.Events(context.Background(), w.id)
		if len(after) != len(before) || readIn(t, w.wt.Root, "a.go") != "edited\n" {
			t.Fatalf("%+v: something changed", d)
		}
		e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Running})
		if res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil || res.Status != runmodel.RunSucceeded {
			t.Fatalf("plain resume: %+v %v", res, err)
		}
	}
}

// Staged changes before an eligible attempt are dropped from the index by
// its checkpoint; their files stay, in the tree and in the copy.
func TestCheckpointCleansIndex(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	writeIn(t, w.wt.Root, "staged.go", "staged\n")
	gitOut(t, w.wt.Root, "add", "staged.go")
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, func(r executor.Request) {
		if st := gitOut(t, r.WorkDir, "diff", "--cached", "--name-only"); st != "" {
			t.Errorf("index at the attempt's start differs from the head: %q", st)
		}
	})
	if _, err := os.Stat(filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1", "files", "staged.go")); err != nil {
		t.Fatalf("copy of the staged file: %v", err)
	}
	var seen []map[string]string
	if res, err := e.resumeWith(t, w, engine.Decisions{}, &seen, nil); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
	if seen[0]["staged.go"] != "staged\n" || seen[0]["a.go"] != "package a\n" {
		t.Fatalf("seen %v", seen)
	}
}

// A copy that no longer matches its manifest fails the rollback before
// anything changes.
func TestInterruptedRollbackCorruptedCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n", "b.go": "edited b\n"}, nil)
	writeIn(t, filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1", "files"), "b.go", "corrupt\n")
	var ran atomic.Int32
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, &ran); err != nil {
		t.Fatal(err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	a := e.lastAttempt(w.id, "g")
	if a.ErrorClass != executor.ClassRollbackFailed || a.InterruptedRollback.Outcome != runmodel.RollbackFailedOutcome ||
		a.InterruptedRollback.FailedStep != runmodel.RollbackStepValidation || ran.Load() != 0 {
		t.Fatalf("attempt %+v", a)
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" || readIn(t, w.wt.Root, "b.go") != "edited b\n" {
		t.Fatal("a failed validation changed the tree")
	}
	p := e.payload(t, w.id, "g", runmodel.EventRollbackFailed)
	if p["step"] != "validation" || !strings.Contains(p["error"].(string), "b.go") {
		t.Fatalf("rollback_failed = %v", p)
	}
	// A later resume restores nothing.
	writeIn(t, filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1", "files"), "b.go", "package b\n")
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, &ran); err == nil {
		t.Log("resume of a failed run without decisions is refused or does nothing")
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" {
		t.Fatal("a failed rollback was continued")
	}
}

// A file changed between two resumes, outside the evidence, fails the
// rollback at validation with nothing restored.
func TestInterruptedRollbackTreeChangedBetweenResumes(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
	stopAt(t, "rollback:evidence:g")
	e.resumeDying(t, nil, w.id, engine.Decisions{})
	writeIn(t, w.wt.Root, "b.go", "changed by someone\n")
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	p := e.payload(t, w.id, "g", runmodel.EventRollbackFailed)
	if p["step"] != "validation" || !strings.Contains(p["error"].(string), "b.go") {
		t.Fatalf("rollback_failed = %v", p)
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" || readIn(t, w.wt.Root, "b.go") != "changed by someone\n" {
		t.Fatal("validation restored something")
	}
}

// Killed at every point of the rollback and resumed again, the rollback
// ends as an uninterrupted one would.
func TestInterruptedRollbackKilledAtEveryPoint(t *testing.T) {
	for _, point := range []string{"rollback:intent:g", "rollback:before:g", "rollback:evidence:g", "rollback:locked:g",
		"rollback:validated:g", "rollback:index:g", "rollback:restoring:g", "rollback:checked:g", "rollback:done:g",
		"lock:prepared:index", "lock:linked:index", "lock:prepared:HEAD", "lock:linked:HEAD", "lock:prepared:branch", "lock:linked:branch"} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			w := newWTRun(t, e, baseFiles())
			e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n", "b.go": "edited b\n", "new.go": "n\n", "sub/c.go": ""}, nil)
			stopAt(t, point)
			e.resumeDying(t, nil, w.id, engine.Decisions{})
			var seen []map[string]string
			res, err := e.resumeWith(t, w, engine.Decisions{}, &seen, nil)
			if err != nil || res.Status != runmodel.RunSucceeded || len(seen) != 1 || !sameMap(seen[0], map[string]string{
				"a.go": "package a\n", "b.go": "package b\n", "sub/c.go": "package sub\n"}) {
				t.Fatalf("res %+v err %v seen %v", res, err, seen)
			}
			types := e.taskEventTypes(t, w.id, "g")
			count := func(typ string) int {
				n := 0
				for _, ty := range types {
					if ty == typ {
						n++
					}
				}
				return n
			}
			if count(runmodel.EventRollbackIntent) != 1 || count(runmodel.EventRolledBack) != 1 {
				t.Fatalf("events %v", types)
			}
			if held := leftovers(t, w.top); len(held) != 0 {
				t.Fatalf("locks left: %v", held)
			}
		})
	}
}

// A lock file git (or someone) holds stops the rollback with nothing
// changed; it stays pending, and the file is left in place.
func TestInterruptedRollbackForeignLock(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
	lock := filepath.Join(w.top, ".git", "refs", "heads", filepath.FromSlash(w.wt.Branch)+".lock")
	writeIn(t, filepath.Dir(lock), filepath.Base(lock), "someone's\n")
	res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil)
	if err != nil || len(res.PendingRollbacks) != 1 || !strings.Contains(res.PendingRollbacks[0].Reason, lock) {
		t.Fatalf("res %+v err %v", res, err)
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" || readIn(t, filepath.Dir(lock), filepath.Base(lock)) != "someone's\n" {
		t.Fatal("the foreign lock or the tree changed")
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Interrupted})
	os.Remove(lock)
	if res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res %+v err %v", res, err)
	}
}

// fourChanges are the attempt's edits most tests undo: restore set
// a.go, b.go, new.go, sub/c.go, of which the first two are restored when
// rollback:restoring passes.
func fourChanges() map[string]string {
	return map[string]string{"a.go": "edited\n", "b.go": "edited b\n", "new.go": "n\n", "sub/c.go": ""}
}

// What git or a person does in the worktree while the restore holds git's
// locks: git cannot move the branch, HEAD or the index; a plain write or
// git clean is caught by the check, never covered up.
func TestInterruptedRollbackDuringRestore(t *testing.T) {
	for _, c := range []struct {
		name    string
		act     func(t *testing.T, w wtRun)
		failed  bool
		pending []string
	}{
		{name: "git checkout", act: func(t *testing.T, w wtRun) {
			if gitTry(w.wt.Root, "checkout", "-q", "other") == nil {
				t.Error("git checkout succeeded")
			}
		}},
		{name: "git commit", act: func(t *testing.T, w wtRun) {
			if gitTry(w.wt.Root, "commit", "-q", "-am", "x") == nil {
				t.Error("git commit succeeded")
			}
		}},
		{name: "git reset --hard", act: func(t *testing.T, w wtRun) {
			if gitTry(w.wt.Root, "reset", "-q", "--hard", "other") == nil {
				t.Error("git reset --hard succeeded")
			}
		}},
		{name: "git update-ref", act: func(t *testing.T, w wtRun) {
			if gitTry(w.wt.Root, "update-ref", "refs/heads/"+w.wt.Branch, "other") == nil {
				t.Error("git update-ref succeeded")
			}
		}},
		{name: "git clean", act: func(t *testing.T, w wtRun) {
			_ = gitTry(w.wt.Root, "clean", "-fdq")
			if _, err := os.Stat(filepath.Join(w.wt.Root, "untracked.go")); err == nil {
				t.Error("git clean did not run")
			}
		}, failed: true},
		{name: "write before its turn", act: func(t *testing.T, w wtRun) {
			writeIn(t, w.wt.Root, "new.go", "someone's\n")
		}, failed: true, pending: []string{"new.go", "sub/c.go"}},
		{name: "write outside the set", act: func(t *testing.T, w wtRun) {
			writeIn(t, w.wt.Root, "other.go", "someone's\n")
		}, failed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			w := newWTRun(t, e, baseFiles())
			gitOut(t, w.wt.Root, "branch", "other", w.wt.BaseCommit)
			gitOut(t, w.wt.Root, "commit", "-q", "--allow-empty", "-m", "other")
			gitOut(t, w.wt.Root, "branch", "-f", "other")
			gitOut(t, w.wt.Root, "reset", "-q", "--soft", w.wt.BaseCommit)
			// An untracked file of the attempt's start, which git clean
			// removes.
			writeIn(t, w.wt.Root, "untracked.go", "u\n")
			e.crashEligible(t, w, eligibleTask, fourChanges(), nil)
			// At the outcome, before the locks are released and anything
			// runs again: HEAD, branch and index are the checkpoint's.
			var acted sync.Once
			var head, ref, staged string
			engine.SetAttemptHook(func(p string) {
				switch p {
				case "rollback:restoring:g":
					acted.Do(func() { c.act(t, w) })
				case "rollback:done:g":
					ref = gitOut(t, w.wt.Root, "symbolic-ref", "HEAD")
					head = w.head(t)
					staged = gitOut(t, w.wt.Root, "diff", "--cached", "--name-only")
				}
			})
			t.Cleanup(func() { engine.SetAttemptHook(nil) })
			var ran atomic.Int32
			if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, &ran); err != nil {
				t.Fatal(err)
			}
			engine.SetAttemptHook(nil)
			if ref != "refs/heads/"+w.wt.Branch || head != w.wt.BaseCommit || staged != "" {
				t.Fatalf("at the outcome: HEAD %s, branch %s, staged %q", ref, head, staged)
			}
			a := e.lastAttempt(w.id, "g")
			if !c.failed {
				if ran.Load() != 1 || a.N != 2 || e.attempts(w.id, "g")[0].InterruptedRollback.Outcome != runmodel.RollbackDone {
					t.Fatalf("ran %d, attempt %+v", ran.Load(), a)
				}
				return
			}
			e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
			rb := a.InterruptedRollback
			if ran.Load() != 0 || a.ErrorClass != executor.ClassRollbackFailed || rb.FailedStep != runmodel.RollbackStepRestore {
				t.Fatalf("ran %d, attempt %+v, record %+v", ran.Load(), a, rb)
			}
			if c.pending != nil {
				if strings.Join(rb.NotRestored, ",") != strings.Join(c.pending, ",") || readIn(t, w.wt.Root, "new.go") != "someone's\n" {
					t.Fatalf("not restored %v", rb.NotRestored)
				}
				if _, err := os.Stat(filepath.Join(w.wt.Root, "sub", "c.go")); err == nil {
					t.Fatal("the restore went on after the stop")
				}
			}
			p := e.payload(t, w.id, "g", runmodel.EventRollbackFailed)
			if p["step"] != "restore" {
				t.Fatalf("rollback_failed = %v", p)
			}
		})
	}
}

// git cannot move the branch or the index while the checkpoint is taken;
// checkpoint, index and copy agree.
func TestCheckpointHoldsGitOff(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	gitOut(t, w.wt.Root, "branch", "other", w.wt.BaseCommit)
	writeIn(t, w.wt.Root, "staged.go", "staged\n")
	gitOut(t, w.wt.Root, "add", "staged.go")
	guardDir := filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1")
	var manifestEarly, checkoutWorked bool
	var mu sync.Mutex
	engine.SetAttemptHook(func(p string) {
		mu.Lock()
		defer mu.Unlock()
		switch p {
		case "attempt:clean-index:g":
			checkoutWorked = gitTry(w.wt.Root, "checkout", "-q", "other") == nil
			_, err := os.Stat(filepath.Join(guardDir, "snapshot.json"))
			manifestEarly = err == nil
		}
	})
	t.Cleanup(func() { engine.SetAttemptHook(nil) })
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
	engine.SetAttemptHook(nil)
	if checkoutWorked || manifestEarly {
		t.Fatalf("checkout worked %v, manifest before the checkpoint %v", checkoutWorked, manifestEarly)
	}
	var c runmodel.Checkpoint
	if b, err := os.ReadFile(filepath.Join(guardDir, "checkpoint.json")); err != nil || json.Unmarshal(b, &c) != nil || c.Head != w.wt.BaseCommit || c.HEAD != w.wt.Branch {
		t.Fatalf("checkpoint %+v %v", c, err)
	}
	for _, f := range []string{"a.go", "b.go", "sub/c.go", "staged.go"} {
		if _, err := os.Stat(filepath.Join(guardDir, "files", f)); err != nil {
			t.Errorf("copy of %s: %v", f, err)
		}
	}
	if res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
}

// The agent detached HEAD: branch_moved, as for a commit.
func TestInterruptedHEADDetached(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, func(r executor.Request) {
		gitOut(t, r.WorkDir, "checkout", "-q", "--detach")
	})
	res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil)
	if err != nil || len(res.PendingRollbacks) != 1 || !strings.Contains(res.PendingRollbacks[0].Reason, "HEAD names") {
		t.Fatalf("res %+v err %v", res, err)
	}
	if a := e.lastAttempt(w.id, "g"); a.ErrorClass != executor.ClassBranchMoved {
		t.Fatalf("attempt %+v", a)
	}
	gitOut(t, w.wt.Root, "checkout", "-q", w.wt.Branch)
	if res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res %+v err %v", res, err)
	}
}

// The copy's manifest deleted after the attempt was released:
// checkpoint_missing, pending until --fail, which records an empty
// checkpoint head.
func TestInterruptedManifestDeleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
	if err := os.Remove(filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1", "snapshot.json")); err != nil {
		t.Fatal(err)
	}
	res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil)
	if err != nil || len(res.PendingRollbacks) != 1 || !strings.Contains(res.PendingRollbacks[0].Reason, "checkpoint is missing") {
		t.Fatalf("res %+v err %v", res, err)
	}
	if a := e.lastAttempt(w.id, "g"); a.ErrorClass != executor.ClassCheckpointMissing || readIn(t, w.wt.Root, "a.go") != "edited\n" {
		t.Fatalf("attempt %+v", a)
	}
	if _, err := e.resumeWith(t, w, engine.Decisions{Retry: []string{"g"}}, nil, nil); !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("--retry: %v", err)
	}
	if _, err := e.resumeWith(t, w, engine.Decisions{Fail: []string{"g"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if p := e.payload(t, w.id, "g", runmodel.EventRollbackAbandoned); p["checkpoint_head"] != "" || p["intent_seq"] != float64(0) {
		t.Fatalf("abandoned %v", p)
	}
}

// The branch moved from outside after the intent: the rollback stops
// before anything changes and stays pending; put back, it completes with
// the intent it had.
func TestInterruptedBranchMovedAfterIntent(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, fourChanges(), nil)
	onHook(t, "rollback:evidence:g", func() {
		gitOut(t, w.wt.Root, "commit", "-q", "--allow-empty", "-m", "from outside")
	})
	res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil)
	engine.SetAttemptHook(nil)
	if err != nil || len(res.PendingRollbacks) != 1 || !strings.Contains(res.PendingRollbacks[0].Reason, "not at the checkpoint") {
		t.Fatalf("res %+v err %v", res, err)
	}
	if readIn(t, w.wt.Root, "a.go") != "edited\n" || len(leftovers(t, w.top)) != 0 {
		t.Fatal("changed something, or left a lock")
	}
	if _, err := e.resumeWith(t, w, engine.Decisions{Retry: []string{"g"}}, nil, nil); !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("--retry: %v", err)
	}
	gitOut(t, w.wt.Root, "reset", "-q", "--soft", w.wt.BaseCommit)
	var seen []map[string]string
	if res, err := e.resumeWith(t, w, engine.Decisions{}, &seen, nil); err != nil || res.Status != runmodel.RunSucceeded || seen[0]["a.go"] != "package a\n" {
		t.Fatalf("res %+v err %v seen %v", res, err, seen)
	}
	n := 0
	for _, ty := range e.taskEventTypes(t, w.id, "g") {
		if ty == runmodel.EventRollbackIntent {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d intents", n)
	}
}

// Killed halfway through the restore, then a restore error: one
// task.rollback_failed, the paths restored before the kill accepted.
func TestInterruptedRestoreKilledThenFails(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, fourChanges(), nil)
	stopAt(t, "rollback:restoring:g")
	e.resumeDying(t, nil, w.id, engine.Decisions{})
	if readIn(t, w.wt.Root, "a.go") != "package a\n" {
		t.Fatal("a.go not restored before the kill")
	}
	// The second try's restore set is new.go and sub/c.go: sub/c.go is
	// written before its turn.
	onHook(t, "rollback:restoring:g", func() { writeIn(t, w.wt.Root, "sub/c.go", "someone's\n") })
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	engine.SetAttemptHook(nil)
	types := e.taskEventTypes(t, w.id, "g")
	if indexOf(types, runmodel.EventRollbackFailed) < 0 || indexOf(types, runmodel.EventRollbackFailed) != len(types)-1 {
		t.Fatalf("events %v", types)
	}
	a := e.lastAttempt(w.id, "g")
	if r := a.InterruptedRollback; strings.Join(r.NotRestored, ",") != "sub/c.go" || r.FailedStep != runmodel.RollbackStepRestore {
		t.Fatalf("record %+v", r)
	}
	// Nothing more on a later resume.
	_, _ = e.resumeWith(t, w, engine.Decisions{}, nil, nil)
	if n := len(e.taskEventTypes(t, w.id, "g")); n != len(types) {
		t.Fatal("a later resume wrote events")
	}
}

// --fail after a kill halfway through the restore, with the branch at its
// checkpoint: abandoned, restore_begun, files left as found; the stale
// locks of the killed resume are removed.
func TestInterruptedFailAfterHalfRestore(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, fourChanges(), nil)
	stopAt(t, "rollback:restoring:g")
	e.resumeDying(t, nil, w.id, engine.Decisions{})
	if len(leftovers(t, w.top)) != 3 {
		t.Fatalf("locks %v", leftovers(t, w.top))
	}
	if _, err := e.resumeWith(t, w, engine.Decisions{Fail: []string{"g"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(t, w.top); len(l) != 0 {
		t.Fatalf("locks left %v", l)
	}
	p := e.payload(t, w.id, "g", runmodel.EventRollbackAbandoned)
	if p["restore_begun"] != true || p["intent_seq"] == float64(0) {
		t.Fatalf("abandoned %v", p)
	}
	if readIn(t, w.wt.Root, "a.go") != "package a\n" || readIn(t, w.wt.Root, "new.go") != "n\n" {
		t.Fatal("files not left as found")
	}
	types := e.taskEventTypes(t, w.id, "g")
	_, _ = e.resumeWith(t, w, engine.Decisions{}, nil, nil)
	if len(e.taskEventTypes(t, w.id, "g")) != len(types) {
		t.Fatal("a later resume continued the rollback")
	}
}

// Killed while taking each of the checkpoint's locks... cannot be done in
// the worker goroutine; the locks a killed resume took are found stale at
// the next one, also by a --fail resume.
func TestStaleLocksRemovedByFailResume(t *testing.T) {
	for _, point := range []string{"lock:prepared:branch", "lock:linked:index", "rollback:locked:g"} {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			w := newWTRun(t, e, baseFiles())
			e.crashEligible(t, w, eligibleTask, fourChanges(), nil)
			stopAt(t, point)
			e.resumeDying(t, nil, w.id, engine.Decisions{})
			if len(leftovers(t, w.top)) == 0 {
				t.Fatal("the killed resume left nothing")
			}
			if _, err := e.resumeWith(t, w, engine.Decisions{Fail: []string{"g"}}, nil, nil); err != nil {
				t.Fatal(err)
			}
			if l := leftovers(t, w.top); len(l) != 0 {
				t.Fatalf("left %v", l)
			}
		})
	}
}

// A lane task's attempt is rolled back in its lane's worktree, against
// its lane's branch.
func TestInterruptedLaneAttemptRolledBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n", "src/a/x.txt": "x\n"})
	wf := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, retry_safe: true, max_attempts: 2}
`)
	var laneDir string
	e.crashEligibleWF(t, w, wf, "a", map[string]string{"src/a/x.txt": "edited\n", "src/a/y.txt": "y\n"}, func(r executor.Request) { laneDir = r.WorkDir })
	if laneDir == w.wt.Root {
		t.Fatal("not in a lane")
	}
	l := e.lanes(t, w.id)["a"]
	var c runmodel.Checkpoint
	b, _ := os.ReadFile(filepath.Join(e.stateDir, "runs", w.id, "guard", "a.1", "checkpoint.json"))
	if json.Unmarshal(b, &c) != nil || c.Branch != l.Branch {
		t.Fatalf("checkpoint %+v, lane %+v", c, l)
	}
	var dirs []string
	agent := &laneAgent{}
	res, err := e.verifyEngine(fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		dirs = append(dirs, r.WorkDir)
		if got := readIn(t, r.WorkDir, "src/a/x.txt"); got != "x\n" {
			t.Errorf("x.txt = %q", got)
		}
		if _, err := os.Stat(filepath.Join(r.WorkDir, "src/a/y.txt")); err == nil {
			t.Error("y.txt left")
		}
		res, _ := agent.Execute(ctx, r)
		return res
	})).Resume(context.Background(), w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded || len(dirs) != 1 || dirs[0] != laneDir {
		t.Fatalf("res %+v err %v dirs %v", res, err, dirs)
	}
	if p := e.payload(t, w.id, "a", runmodel.EventRolledBack); p["cause"] != "interrupted" {
		t.Fatalf("rolled_back %v", p)
	}
}

// A live, verified group of the eligible attempt is killed without
// --kill-orphans before the rollback; an unverifiable one still refuses.
func TestInterruptedRollbackKillsVerifiedOrphans(t *testing.T) {
	t.Parallel()
	for _, verified := range []bool{true, false} {
		e := newEnv(t)
		w := newWTRun(t, e, baseFiles())
		e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
		pgid := liveGroup(t)
		start := ""
		if verified {
			if start = proc.StartTime(pgid); start == "" {
				t.Skip("ps not available")
			}
		}
		a := e.lastAttempt(w.id, "g")
		if err := e.db.SetAttemptProcess(context.Background(), a.ID, pgid, start, ""); err != nil {
			t.Fatal(err)
		}
		res, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil)
		if !verified {
			var oe *engine.OrphanError
			if !errors.As(err, &oe) || !proc.GroupAlive(pgid) || readIn(t, w.wt.Root, "a.go") != "edited\n" {
				t.Fatalf("err %v", err)
			}
			continue
		}
		if err != nil || res.Status != runmodel.RunSucceeded {
			t.Fatalf("res %+v err %v", res, err)
		}
		for i := 0; proc.GroupAlive(pgid) && i < 100; i++ {
			time.Sleep(20 * time.Millisecond)
		}
		if proc.GroupAlive(pgid) {
			t.Fatal("the verified group is alive")
		}
	}
}

// The rolled-back attempt counts: an iteration's attempts and the run's
// agent runs.
func TestInterruptedRollbackCounted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	wf := budgetWF(t, ", max_agent_runs: 1", `
  - {id: g, `+agentTask+`, retry_safe: true, max_attempts: 3, writes: ["**"]}
`)
	e.crashEligibleWF(t, w, wf, "g", map[string]string{"a.go": "edited\n"}, nil)
	var ran atomic.Int32
	res, _ := e.resumeWith(t, w, engine.Decisions{}, nil, &ran)
	if ran.Load() != 0 || res.Status == runmodel.RunSucceeded {
		t.Fatalf("ran %d, res %+v", ran.Load(), res)
	}
	if r := e.refusalOf(w.id, "g"); r == nil || r.Kind != runmodel.RefusedAgentRuns || r.Used != 1 {
		t.Fatalf("refusal %+v", r)
	}
	if readIn(t, w.wt.Root, "a.go") != "package a\n" {
		t.Fatal("not rolled back")
	}
}

// A path changed between two resumes after a restore began fails the
// rollback as a restore: the tree may be partially restored.
func TestInterruptedValidationAfterHalfRestore(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, fourChanges(), nil)
	stopAt(t, "rollback:restoring:g")
	e.resumeDying(t, nil, w.id, engine.Decisions{})
	writeIn(t, w.wt.Root, "new.go", "someone's\n")
	if _, err := e.resumeWith(t, w, engine.Decisions{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	r := e.lastAttempt(w.id, "g").InterruptedRollback
	if r.FailedStep != runmodel.RollbackStepRestore || strings.Join(r.NotRestored, ",") != "new.go,sub/c.go" {
		t.Fatalf("record %+v", r)
	}
	if p := e.payload(t, w.id, "g", runmodel.EventRollbackFailed); !strings.Contains(p["error"].(string), "partially restored") {
		t.Fatalf("rollback_failed %v", p)
	}
}

// Eligibility is the attempt's stored value: an attempt stored without it,
// as an older binary's, is resumed as before, whatever the workflow says.
func TestInterruptedUsesStoredEligibility(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, eligibleTask, map[string]string{"a.go": "edited\n"}, nil)
	exec1(t, e, "UPDATE task_attempts SET rollback_eligible = NULL WHERE run_id = '"+w.id+"'")
	var seen []map[string]string
	if res, err := e.resumeWith(t, w, engine.Decisions{}, &seen, nil); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res %+v err %v", res, err)
	}
	if len(seen) != 1 || seen[0]["a.go"] != "edited\n" || indexOf(e.taskEventTypes(t, w.id, "g"), runmodel.EventRollbackIntent) >= 0 {
		t.Fatalf("seen %v", seen)
	}
}

// A task that is only guarded (protected files, no write boundary) gets
// the full copy and the checkpoint too.
func TestInterruptedGuardedOnlyTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	e.crashEligible(t, w, "\n  - {id: g, "+agentTask+", retry_safe: true, max_attempts: 2, protected_files: [\"*_test.go\"]}\n",
		map[string]string{"a.go": "edited\n", "new.go": "n\n"}, nil)
	for _, f := range []string{"checkpoint.json", "files/a.go", "files/b.go"} {
		if _, err := os.Stat(filepath.Join(e.stateDir, "runs", w.id, "guard", "g.1", f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	var seen []map[string]string
	if res, err := e.resumeWith(t, w, engine.Decisions{}, &seen, nil); err != nil || res.Status != runmodel.RunSucceeded ||
		seen[0]["a.go"] != "package a\n" || seen[0]["new.go"] != "" {
		t.Fatalf("res %+v err %v seen %v", res, err, seen)
	}
}

// A rolled-back attempt whose cost is unknown counts at its cap: no room
// is left for the next attempt, which is refused.
func TestInterruptedRollbackSpendAtCap(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, baseFiles())
	wf := budgetWF(t, ", max_spend_usd: 3", `
  - {id: g, `+capped+`, retry_safe: true, max_attempts: 3, writes: ["**"]}
`)
	e.crashEligibleWF(t, w, wf, "g", map[string]string{"a.go": "edited\n"}, nil)
	var ran atomic.Int32
	res, _ := e.resumeWith(t, w, engine.Decisions{}, nil, &ran)
	if ran.Load() != 0 || res.Status == runmodel.RunSucceeded {
		t.Fatalf("ran %d, res %+v", ran.Load(), res)
	}
	if r := e.refusalOf(w.id, "g"); r == nil || r.Kind != runmodel.RefusedSpend {
		t.Fatalf("refusal %+v", r)
	}
	if p := e.payload(t, w.id, "g", runmodel.EventRolledBack); p["cause"] != "interrupted" {
		t.Fatalf("rolled_back %v", p)
	}
}

// An iteration-2 attempt that continued iteration 1's session and was
// interrupted: every later attempt of iteration 2 starts afresh, with the
// earlier-attempts block, whether its rollback completed or was abandoned
// and the task retried.
func TestInterruptedNoContinuation(t *testing.T) {
	t.Parallel()
	for _, abandon := range []bool{false, true} {
		e := newEnv(t)
		w := newWTRun(t, e, baseFiles())
		wf := ownSandboxed(t, parseWF(t, `
  - {id: g, `+followTask+`, retry_safe: true, max_attempts: 3, max_iterations: 3, writes: ["**"], checks: [{name: it, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`))
		agent := &sessionAgent{reply: func(r executor.Request) executor.Result {
			if r.Attempt == 2 {
				writeIn(t, r.WorkDir, "a.go", "edited\n")
				if abandon {
					gitOut(t, r.WorkDir, "commit", "-q", "-am", "agent's")
				}
				e.store.dieAtJudgement.Store(true)
			}
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
		}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = e.verifyEngine(agent).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
		}()
		<-done
		e.store.dieAtJudgement.Store(false)
		if abandon {
			if _, err := e.verifyEngine(agent).Resume(context.Background(), w.id, engine.Decisions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.verifyEngine(agent).Resume(context.Background(), w.id, engine.Decisions{Fail: []string{"g"}}); err != nil {
				t.Fatal(err)
			}
		}
		d := engine.Decisions{}
		if abandon {
			d.Retry = []string{"g"}
		}
		res, err := e.verifyEngine(agent).Resume(context.Background(), w.id, d)
		if err != nil || res.Status != runmodel.RunSucceeded {
			t.Fatalf("abandon %v: res %+v err %v", abandon, res, err)
		}
		if got := agent.continued(); !sameStrings(got, []string{"", "s1", ""}) {
			t.Fatalf("abandon %v: continued %q", abandon, got)
		}
		last := agent.reqs[2]
		if last.Agent.Feedback != "" || !strings.Contains(last.Agent.History, "interrupted;") {
			t.Fatalf("abandon %v: attempt 3 feedback %q, history %q", abandon, last.Agent.Feedback, last.Agent.History)
		}
	}
}
