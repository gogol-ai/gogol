//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/clocktest"
	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Judgements: the record stored before an attempt is
// finished, the commit published after it, and the completion by resume.

const guardedTask = "\n  - {id: g, " + agentTask + ", protected_files: [\"*_test.go\"]}\n"

// stopAt makes the orchestration's goroutine end at point as if gogol
// died there: the goroutine exits (its deferred calls run, the run lock
// is released) and nothing after the point is done. Only for points the
// coordinator passes.
func stopAt(t *testing.T, point string) {
	t.Helper()
	engine.SetAttemptHook(func(p string) {
		if p == point {
			runtime.Goexit()
		}
	})
	t.Cleanup(func() { engine.SetAttemptHook(nil) })
}

// runDying runs w's workflow in a goroutine that stopAt may end.
func (e *env) runDying(t *testing.T, agent engine.Executor, w wtRun, y string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.verifyEngine(agent).RunIn(context.Background(), w.id, parseWF(t, y), w.wt.Root, &w.wt)
	}()
	<-done
	engine.SetAttemptHook(nil)
}

// resumeDying is runDying for a resume.
func (e *env) resumeDying(t *testing.T, agent engine.Executor, id string, d engine.Decisions) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.verifyEngine(agent).Resume(context.Background(), id, d)
	}()
	<-done
	engine.SetAttemptHook(nil)
}

// eventTypes lists the run's event types of task in order.
func (e *env) taskEventTypes(t *testing.T, id, task string) []string {
	t.Helper()
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.TaskID == task {
			out = append(out, ev.Type)
		}
	}
	return out
}

// A success is judged before it is finished, and the record's hash binds
// the judgement and both events.
func TestJudgedBeforeFinish(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	res := e.runWT(t, writes(map[string]map[string]string{"g": {"g.go": "g"}}), w, guardedTask)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	types := e.taskEventTypes(t, w.id, "g")
	if j, s := indexOf(types, runmodel.EventJudged), indexOf(types, "task.succeeded"); j < 0 || s < j {
		t.Fatalf("events %v", types)
	}
	a := e.lastAttempt(w.id, "g")
	sum := rules.RecordSHA256(a.Judgement)
	judged := e.payload(t, w.id, "g", runmodel.EventJudged)
	if judged["record_sha256"] != sum || judged["judged_outcome"] != "succeeded" || judged["commit"] != a.CommitSHA ||
		judged["parent"] != w.wt.BaseCommit || judged["outcome"] != nil {
		t.Errorf("task.judged = %v", judged)
	}
	if p := e.payload(t, w.id, "g", "task.succeeded"); p["record_sha256"] != sum || p["recovered"] != nil {
		t.Errorf("task.succeeded = %v", p)
	}
	j, err := rules.ParseJudgement(a.Judgement)
	if err != nil || j.Anchor.Commit != a.CommitSHA || j.Anchor.Parent != w.wt.BaseCommit || j.Anchor.Tree != a.TreeSHA256 {
		t.Errorf("judgement %+v, %v", j, err)
	}
	if ev, ok, _ := e.db.LastEvent(context.Background(), w.id, runmodel.EventProtocol); !ok || !strings.Contains(ev.Payload, `"judgement":1`) {
		t.Errorf("run.protocol = %+v", ev)
	}
}

// A failed attempt is judged too, before the event that ends it.
func TestJudgedFailure(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	e.runWT(t, replies(map[string]string{"g": `{"verdict":"fail","reason":"no"}`}), w, guardedTask)
	types := e.taskEventTypes(t, w.id, "g")
	if j, f := indexOf(types, runmodel.EventJudged), indexOf(types, "task.failed"); j < 0 || f < j {
		t.Fatalf("events %v", types)
	}
	if p := e.payload(t, w.id, "g", runmodel.EventJudged); p["judged_outcome"] != "succeeded" && p["judged_outcome"] != "failed" {
		t.Errorf("task.judged = %v", p)
	}
}

// Killed after the judgement and before the branch moved: the branch is
// O, P exists, and a resume without decisions publishes P and succeeds.
func TestJudgedSuccessCompletedByResume(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Running})
	a := e.lastAttempt(w.id, "g")
	j, err := rules.ParseJudgement(a.Judgement)
	if err != nil {
		t.Fatal(err)
	}
	if w.head(t) != w.wt.BaseCommit || j.Anchor.Parent != w.wt.BaseCommit {
		t.Fatalf("branch moved before the judgement's commit step: %s", w.head(t))
	}
	if gitOut(t, w.wt.Root, "cat-file", "-t", j.Anchor.Commit) != "commit" {
		t.Fatal("P does not exist")
	}
	res, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	a = e.lastAttempt(w.id, "g")
	if a.N != 1 || a.CommitSHA != j.Anchor.Commit || !a.CommitNew || w.head(t) != j.Anchor.Commit {
		t.Errorf("attempt %+v, head %s", a, w.head(t))
	}
	p := e.payload(t, w.id, "g", "task.succeeded")
	if p["recovered"] != true || p["record_sha256"] != rules.RecordSHA256(a.Judgement) || p["tree_check"] != "commit" || p["tree_equal"] != true {
		t.Errorf("task.succeeded = %v", p)
	}
}

// Killed after the branch moved and before the finish: not moved again.
func TestJudgedAlreadyPublished(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:published:g")
	e.runDying(t, agent, w, guardedTask)
	j, _ := rules.ParseJudgement(e.lastAttempt(w.id, "g").Judgement)
	if w.head(t) != j.Anchor.Commit {
		t.Fatalf("head %s, want P %s", w.head(t), j.Anchor.Commit)
	}
	reflog := gitOut(t, w.wt.Root, "reflog", "--format=%H", "refs/heads/"+w.wt.Branch)
	if res, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if got := gitOut(t, w.wt.Root, "reflog", "--format=%H", "refs/heads/"+w.wt.Branch); got != reflog {
		t.Errorf("branch moved again:\n%s\nwas\n%s", got, reflog)
	}
	if a := e.lastAttempt(w.id, "g"); a.CommitSHA != j.Anchor.Commit {
		t.Errorf("attempt %+v", a)
	}
}

// An unchanged tree names O and unchanged, and the branch does not move.
func TestJudgedUnchanged(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, writes(nil), w, guardedTask)
	j, _ := rules.ParseJudgement(e.lastAttempt(w.id, "g").Judgement)
	if !j.Anchor.Unchanged || j.Anchor.Commit != w.wt.BaseCommit {
		t.Fatalf("anchor %+v", j.Anchor)
	}
	if res, err := e.resume(t, writes(nil), w.id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if a := e.lastAttempt(w.id, "g"); a.CommitSHA != w.wt.BaseCommit || a.CommitNew || w.head(t) != w.wt.BaseCommit {
		t.Errorf("attempt %+v", a)
	}
}

// The branch moved between the judgement and the commit step: the task
// waits for the operator with branch_moved, the outside commit stays,
// and retry_safe does not retry it.
func TestJudgedBranchMoved(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	const y = "\n  - {id: g, " + agentTask + ", retry_safe: true, max_attempts: 3, protected_files: [\"*_test.go\"]}\n"
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, y)
	gitOut(t, w.wt.Root, "commit", "-q", "--allow-empty", "-m", "outside")
	outside := w.head(t)
	res, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Interrupted})
	a := e.lastAttempt(w.id, "g")
	if a.ErrorClass != executor.ClassBranchMoved || a.CommitSHA != "" || !strings.Contains(a.Error, outside) {
		t.Errorf("attempt %+v", a)
	}
	p := e.payload(t, w.id, "g", "task.interrupted")
	if p["reason"] != "branch_moved" || p["head"] != outside || p["parent"] != w.wt.BaseCommit || p["recovered"] != true {
		t.Errorf("task.interrupted = %v", p)
	}
	if w.head(t) != outside {
		t.Fatalf("branch at %s", w.head(t))
	}
	// Not retried automatically, although retry_safe.
	if _, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(e.attempts(w.id, "g")); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
	// The operator's retry runs on the tree as it is.
	res, err = e.resume(t, agent, w.id, engine.Decisions{Retry: []string{"g"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v, %v", res, err)
	}
	// (The operator's commit took the index Prepare left, so the retry
	// may find the tree unchanged.)
	if _, err := os.Stat(filepath.Join(w.wt.Root, "g.go")); err != nil {
		t.Fatal(err)
	}
	gitOut(t, w.wt.Root, "merge-base", "--is-ancestor", outside, w.head(t))
}

// HEAD switched to another branch whose head is P: branch_moved, and no
// branch moves.
func TestJudgedHEADSwitched(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	j, _ := rules.ParseJudgement(e.lastAttempt(w.id, "g").Judgement)
	gitOut(t, w.wt.Root, "checkout", "-q", "-b", "other", j.Anchor.Commit)
	if _, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if a := e.lastAttempt(w.id, "g"); a.ErrorClass != executor.ClassBranchMoved {
		t.Errorf("attempt %+v", a)
	}
	if got := gitOut(t, w.wt.Root, "rev-parse", "refs/heads/"+w.wt.Branch); got != w.wt.BaseCommit {
		t.Errorf("run branch at %s", got)
	}
}

// P is gone: commit_missing, the branch unchanged.
func TestJudgedCommitMissing(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	j, _ := rules.ParseJudgement(e.lastAttempt(w.id, "g").Judgement)
	obj := filepath.Join(gitOut(t, w.wt.Root, "rev-parse", "--git-common-dir"), "objects", j.Anchor.Commit[:2], j.Anchor.Commit[2:])
	if !filepath.IsAbs(obj) {
		obj = filepath.Join(w.wt.Root, obj)
	}
	if err := os.Remove(obj); err != nil {
		t.Fatal(err)
	}
	if _, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	if a := e.lastAttempt(w.id, "g"); a.ErrorClass != executor.ClassCommitMissing {
		t.Errorf("attempt %+v", a)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch at %s", w.head(t))
	}
}

// A file changed after the judgement of an exclusive success: the task
// succeeds with P, and the run is halted and fails, with the file named.
// Restored, a plain resume clears the halt.
func TestJudgedDrift(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	writeIn(t, w.wt.Root, "a.go", "package a // later\n")
	res, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Succeeded})
	types := e.eventTypes(t, w.id)
	s := indexOf(types, "g:task.succeeded")
	if s < 0 || s+2 >= len(types) || !strings.HasSuffix(types[s+1], runmodel.EventTreeExpected) || !strings.HasSuffix(types[s+2], runmodel.EventHalted) {
		t.Errorf("events %v", types)
	}
	if p := e.payload(t, w.id, "g", "task.succeeded"); p["tree_equal"] != false || !strings.Contains(strings.Join(anyStrings(p["drift_paths"]), ","), "a.go") {
		t.Errorf("task.succeeded = %v", p)
	}
	// Still changed: refused, nothing changes.
	if _, err := e.resume(t, agent, w.id, engine.Decisions{}); !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "a.go") {
		t.Fatalf("resume over a changed tree: %v", err)
	}
	writeIn(t, w.wt.Root, "a.go", "package a\n")
	res, err = e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume after restore: %+v, %v", res, err)
	}
}

// Drift with a dependent cancelled by the halt: --retry of the dependent
// goes on from the tree as it is.
func TestJudgedDriftRetryDependent(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	y := guardedTask + "  - {id: d, executor: shell, command: \"true\", depends_on: [g]}\n"
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, y)
	writeIn(t, w.wt.Root, "a.go", "package a // later\n")
	if _, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Succeeded, "d": runmodel.Cancelled})
	res, err := e.resume(t, agent, w.id, engine.Decisions{Retry: []string{"d"}, Reason: "go on"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry of the dependent: %+v, %v", res, err)
	}
	if p := e.lastEvent(w.id, "", runmodel.EventTreeExpected); !strings.Contains(p, treeHash(t, e, w.wt.Root)) {
		t.Errorf("run.tree_expected = %s", p)
	}
}

// Decisions about a task whose attempt is judged are refused until a
// plain resume completed it, and approvals of other tasks too.
func TestJudgedRefusesDecisions(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	for _, d := range []engine.Decisions{{Retry: []string{"g"}}, {Fail: []string{"g"}}, {Approve: []string{"g"}}} {
		if _, err := e.resume(t, agent, w.id, d); !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "judged") {
			t.Errorf("%+v: %v", d, err)
		}
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Running})
	if res, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("plain resume: %+v, %v", res, err)
	}
}

// A judged NeedsHuman completed by resume compares the tree and decides
// nothing; no commit.
func TestJudgedNeedsHuman(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{review: reviewReply(`{"verdict":"human","reason":"unsure"}`)}
	agent.work = func(ctx context.Context, r executor.Request) executor.Result {
		return writes(map[string]map[string]string{"g": {"g.go": "g"}})(ctx, r)
	}
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, "\n  - {id: g, "+agentTask+", "+reviewSpec+"}\n")
	writeIn(t, w.wt.Root, "a.go", "package a // later\n")
	if _, err := e.resume(t, agent, w.id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.NeedsHuman})
	p := e.payload(t, w.id, "g", "task.needs_human")
	if p["tree_check"] != "worktree" || p["tree_equal"] != false || p["recovered"] != true {
		t.Errorf("task.needs_human = %v", p)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Error("NeedsHuman committed")
	}
}

// A judged failure with attempts left is retried by resume, as a run
// would have.
func TestJudgedFailureRetried(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	var n atomic.Int32
	agent := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		if n.Add(1) == 1 {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
		}
		return writes(map[string]map[string]string{"g": {"g.go": "g"}})(ctx, r)
	})
	const y = "\n  - {id: g, " + agentTask + ", max_attempts: 3, protected_files: [\"*_test.go\"]}\n"
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, y)
	res, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if atts := e.attempts(w.id, "g"); len(atts) != 2 || atts[0].Outcome != executor.OutcomeFailed {
		t.Errorf("attempts %+v", atts)
	}
}

// The finishing transaction of a judged success fails: the run stops with
// the attempt open, and a resume completes it from its judgement.
func TestJudgedFinishStoreFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	var failed atomic.Bool
	e.store.set(func(tr runmodel.Transition) bool {
		return tr.FinishAttempt != nil && tr.To == runmodel.Succeeded && failed.CompareAndSwap(false, true)
	})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	if _, err := e.verifyEngine(agent).RunIn(context.Background(), w.id, parseWF(t, guardedTask), w.wt.Root, &w.wt); err == nil {
		t.Fatal("expected the orchestration to fail")
	}
	e.store.set(nil)
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Running})
	if a := e.lastAttempt(w.id, "g"); a.Outcome != "" || a.Judgement == "" {
		t.Fatalf("attempt %+v", a)
	}
	res, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if p := e.payload(t, w.id, "g", "task.succeeded"); p["recovered"] != true {
		t.Errorf("task.succeeded = %v", p)
	}
}

// A file changed between the anchor's scan and the commit: anchor_failed
// naming it, and the branch does not move.
func TestPreparedTreeChecked(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	engine.SetAttemptHook(func(p string) {
		if p == "attempt:anchored:g" {
			writeIn(t, w.wt.Root, "raced.go", "package a // raced\n")
		}
	})
	t.Cleanup(func() { engine.SetAttemptHook(nil) })
	e.runWT(t, writes(map[string]map[string]string{"g": {"g.go": "g"}}), w, guardedTask)
	a := e.lastAttempt(w.id, "g")
	if a.ErrorClass != executor.ClassAnchorFailed || !strings.Contains(a.Error, "raced.go") {
		t.Errorf("attempt %+v", a)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved to %s", w.head(t))
	}
}

// A run in a subdirectory of its repository commits as before: the
// comparison is made at the working directory's prefix.
func TestPreparedTreeSubdirectory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"services/api/a.go": "package a\n", "web/x": "x\n"})
	dir := filepath.Join(w.wt.Root, "services", "api")
	res, err := e.verifyEngine(writes(map[string]map[string]string{"g": {"g.go": "g"}})).RunIn(context.Background(), w.id, parseWF(t, guardedTask), dir, &w.wt)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if a := e.lastAttempt(w.id, "g"); !a.CommitNew || w.head(t) != a.CommitSHA {
		t.Errorf("attempt %+v", a)
	}
}

// The judgement cannot be stored: nothing is published, and the attempt
// is an infrastructure failure that says so.
func TestJudgementNotStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	e.store.failJudgement.Store(true)
	t.Cleanup(func() { e.store.failJudgement.Store(false) })
	e.runWT(t, writes(map[string]map[string]string{"g": {"g.go": "g"}}), w, guardedTask)
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Failed})
	a := e.lastAttempt(w.id, "g")
	if a.Outcome != executor.OutcomeInfraError || a.CommitSHA != "" || a.Judgement != "" {
		t.Errorf("attempt %+v", a)
	}
	var p map[string]any
	_ = json.Unmarshal([]byte(e.lastEvent(w.id, "g", "task.failed")), &p)
	if p["judgement"] != "not_recorded" {
		t.Errorf("task.failed = %v", p)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved to %s", w.head(t))
	}
}

// protocolOnce checks that the run has exactly one run.protocol and that
// it precedes every task.judged.
func (e *env) protocolOnce(t *testing.T, id string) {
	t.Helper()
	types := e.eventTypes(t, id)
	marker := -1
	for i, ty := range types {
		switch {
		case ty == ":"+runmodel.EventProtocol && marker >= 0:
			t.Errorf("a second run.protocol at %d: %v", i, types)
		case ty == ":"+runmodel.EventProtocol:
			marker = i
		case strings.HasSuffix(ty, ":"+runmodel.EventJudged) && (marker < 0 || i < marker):
			t.Errorf("task.judged at %d before run.protocol: %v", i, types)
		}
	}
	if marker < 0 {
		t.Errorf("no run.protocol: %v", types)
	}
}

// Across a run and three resumes the marker is written once, first.
func TestProtocolMarkerOnce(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	gitOut(t, w.wt.Root, "commit", "-q", "--allow-empty", "-m", "outside")
	for _, d := range []engine.Decisions{{}, {}, {Retry: []string{"g"}}} {
		if _, err := e.resume(t, agent, w.id, d); err != nil {
			t.Fatal(err)
		}
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Succeeded})
	e.protocolOnce(t, w.id)
}

// While a completion is pending, decisions that would move the run's
// branch are refused for every task; --retry of another task is accepted.
func TestPendingCompletionRefusesApprovals(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := &reviewAgent{review: func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "h" {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"human","reason":"unsure"}`}}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
	}}
	var id atomic.Value
	agent.work = func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID == "g" {
			// h waits for a person first; then g is judged and gogol stops.
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				if st := e.states(id.Load().(string)); st["h"] == runmodel.NeedsHuman && st["x"] == runmodel.Failed {
					break
				}
			}
		}
		return writes(map[string]map[string]string{"h": {"h.go": "h"}, "g": {"g.go": "g"}})(ctx, r)
	}
	id.Store(w.id)
	const y2 = "\n  - {id: h, " + agentTask + ", " + reviewSpec + "}\n  - {id: x, executor: shell, command: \"exit 3\"}\n  - {id: g, " + agentTask + ", " + reviewSpec + ", depends_on: [x], trigger_rule: all_done}\n"
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, y2)
	e.wantStates(w.id, map[string]runmodel.TaskState{"h": runmodel.NeedsHuman, "g": runmodel.Running})
	before := w.head(t)
	for _, d := range []engine.Decisions{{Approve: []string{"h"}}, {Approve: []string{"h"}, AcceptChanges: []string{"h"}}} {
		if _, err := e.resume(t, agent, w.id, d); !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "judged") {
			t.Errorf("%+v: %v", d, err)
		}
	}
	if w.head(t) != before {
		t.Fatal("a refused decision moved the branch")
	}
	if _, err := e.resume(t, agent, w.id, engine.Decisions{Retry: []string{"x"}}); err != nil {
		t.Fatalf("--retry of another task: %v", err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Succeeded, "h": runmodel.NeedsHuman})
	g := e.lastAttempt(w.id, "g")
	if gitOut(t, w.wt.Root, "rev-parse", g.CommitSHA+"^") != before {
		t.Errorf("g's commit is not on O")
	}
	if res, err := e.resume(t, agent, w.id, engine.Decisions{Approve: []string{"h"}, AcceptChanges: []string{"h"}, Reason: "g's file is expected"}); err != nil { // x failed again: the run fails
		t.Fatalf("approve after the completion: %+v, %v", res, err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"h": runmodel.Succeeded})
}

// A rate-limited attempt judged before its reset and resumed after it is
// a wait, as in a run that had waited: not counted against max_attempts.
func TestRateLimitDecidedAtJudgement(t *testing.T) {
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		if n == 1 {
			return limited(now, 2*time.Hour)
		}
		return passed()
	})
	stopAt(t, "attempt:judged:a")
	id := engine.NewRunID(time.Now())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.rlEngine(c, a.exec()).Run(context.Background(), id, parseWF(t, "  - {id: a, "+rlTask+", max_attempts: 1}\n"), t.TempDir())
	}()
	<-done
	engine.SetAttemptHook(nil)
	c.Set(t0.Add(3 * time.Hour)) // past the reset
	res, err := e.rlEngine(c, a.exec()).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || !atts[0].Waited() || atts[0].ErrorClass != executor.ClassRateLimited {
		t.Fatalf("attempts = %+v", atts)
	}
	if calls := a.of("a"); len(calls) != 2 || !calls[1].at.Equal(t0.Add(3*time.Hour)) {
		t.Errorf("calls = %+v, want the second at once", calls)
	}
}

// finishOf runs the workflow y, once to its end and once stopped after
// the judgement of task and completed by resume, and returns the
// transition finish stored for task's first attempt in each, made
// comparable: times, run ids and the keys only a completion adds removed.
func finishOf(t *testing.T, agent func() engine.Executor, parse func(*testing.T) *workflow.Workflow, task string) (live, judged string) {
	t.Helper()
	capture := func(e *env, out *string) {
		var done atomic.Bool
		see := func(tr runmodel.Transition) {
			if tr.TaskID == task && tr.FinishAttempt != nil && tr.FinishAttempt.N == 1 && !done.Swap(true) {
				*out = comparable(t, tr)
			}
		}
		e.store.set(func(tr runmodel.Transition) bool { see(tr); return false })
		e.store.onLaneStep.Store(&see)
		t.Cleanup(func() { e.store.onLaneStep.Store(nil) })
	}
	e1 := newEnv(t)
	w1 := newWTRun(t, e1, map[string]string{"a.go": "package a\n"})
	capture(e1, &live)
	_, _ = e1.verifyEngine(agent()).RunIn(context.Background(), w1.id, parse(t), w1.wt.Root, &w1.wt)
	e1.store.set(nil)

	e2 := newEnv(t)
	w2 := newWTRun(t, e2, map[string]string{"a.go": "package a\n"})
	stopAt(t, "attempt:judged:"+task)
	ag := agent()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e2.verifyEngine(ag).RunIn(context.Background(), w2.id, parse(t), w2.wt.Root, &w2.wt)
	}()
	<-done
	engine.SetAttemptHook(nil)
	capture(e2, &judged)
	_, _ = e2.resume(t, ag, w2.id, engine.Decisions{})
	e2.store.set(nil)
	return live, judged
}

var (
	runIDs   = regexp.MustCompile(`\d{8}-\d{6}-[0-9a-f]{6}`)
	times    = regexp.MustCompile(`"\d{4}-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)"`)
	tempDirs = regexp.MustCompile(`/[^"]*/Test[^"/]*/\d+`)
	shas     = regexp.MustCompile(`"[0-9a-f]{40}"`)
)

func comparable(t *testing.T, tr runmodel.Transition) string {
	t.Helper()
	d := map[string]any{}
	for k, v := range tr.Detail {
		switch k {
		case "record_sha256", "recovered", "tree_check", "tree_equal", "tree_changed_paths":
		default:
			d[k] = v
		}
	}
	tr.Detail, tr.At, tr.RunID = d, time.Time{}, ""
	if tr.Task.NextRetryAt != nil {
		tr.Task.NextRetryAt = &time.Time{}
	}
	b, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	s := runIDs.ReplaceAllString(string(b), "RUN")
	s = tempDirs.ReplaceAllString(s, "DIR")
	s = shas.ReplaceAllString(s, `"COMMIT"`) // the same tree in another repository
	return times.ReplaceAllString(s, `"T"`)
}

// The transition finish stores from a stored judgement is the one it
// stores from the live result, for each kind of end. (A rate limit is
// decided at the judgement's time: TestRateLimitDecidedAtJudgement.)
func TestFinishFromJudgementRoundTrip(t *testing.T) {
	cases := map[string]struct {
		y     string
		agent func() engine.Executor
	}{
		"success": {guardedTask, func() engine.Executor { return writes(map[string]map[string]string{"g": {"g.go": "g"}}) }},
		"needs human": {"\n  - {id: g, " + agentTask + ", " + reviewSpec + "}\n", func() engine.Executor {
			a := &reviewAgent{review: reviewReply(`{"verdict":"human","reason":"unsure"}`)}
			a.work = func(ctx context.Context, r executor.Request) executor.Result {
				return writes(map[string]map[string]string{"g": {"g.go": "g"}})(ctx, r)
			}
			return a
		}},
		"retry": {"\n  - {id: g, " + agentTask + ", max_attempts: 2, protected_files: [\"*_test.go\"]}\n", func() engine.Executor {
			var n atomic.Int32
			return fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
				if n.Add(1) == 1 {
					return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient, Error: "flaky"}
				}
				return writes(map[string]map[string]string{"g": {"g.go": "g"}})(ctx, r)
			})
		}},
		"iteration": {"\n  - {id: g, " + agentTask + ", max_iterations: 2, protected_files: [\"*_test.go\"], checks: [{name: has, command: \"test -f done\"}]}\n", func() engine.Executor {
			var n atomic.Int32
			return fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
				if n.Add(1) == 2 {
					return writes(map[string]map[string]string{"g": {"done": "d"}})(ctx, r)
				}
				return writes(map[string]map[string]string{"g": {"g.go": "g"}})(ctx, r)
			})
		}},
		"failure": {"\n  - {id: g, " + agentTask + "}\n", func() engine.Executor {
			return replies(map[string]string{"g": `{"verdict":"fail","reason":"no"}`})
		}},
		"cancelled": {"\n  - {id: g, " + agentTask + "}\n", func() engine.Executor {
			return fakeExec(func(context.Context, executor.Request) executor.Result {
				return executor.Result{Outcome: executor.OutcomeCancelled, Error: "context canceled"}
			})
		}},
		"budget stop": {"\n  - {id: g, " + agentTask + "}\n", func() engine.Executor {
			return fakeExec(func(context.Context, executor.Request) executor.Result {
				return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassBudget, Error: "stopped for its spending",
					Agent: executor.AgentResult{SpendStop: &executor.SpendStop{Limit: "max_spend_usd", LimitMicros: 1000, EstimateMicros: 1200}}}
			})
		}},
		"not started": {"\n  - {id: g, " + agentTask + "}\n", func() engine.Executor {
			return fakeExec(func(context.Context, executor.Request) executor.Result {
				return executor.Result{Outcome: executor.OutcomeInfraError, NotStarted: true, Error: "refused at its start"}
			})
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			live, judged := finishOf(t, c.agent, func(t *testing.T) *workflow.Workflow { return parseWF(t, c.y) }, "g")
			if live == "" || judged == "" {
				t.Fatalf("no finishing transition: live %q, judged %q", live, judged)
			}
			if live != judged {
				t.Errorf("finish differs:\nlive   %s\njudged %s", live, judged)
			}
		})
	}
	t.Run("lane", func(t *testing.T) {
		agent := func() engine.Executor {
			return &laneAgent{files: map[string]map[string]string{"g": {"src/g/g.txt": "g\n"}}}
		}
		parse := func(t *testing.T) *workflow.Workflow {
			return laneWF(t, 2, `  - {id: g, executor: agent, runner: fake, prompt: p.md, writes: ["src/g/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
		}
		live, judged := finishOf(t, agent, parse, "g")
		if live == "" || judged == "" {
			t.Fatalf("no finishing transition: live %q, judged %q", live, judged)
		}
		if live != judged {
			t.Errorf("finish differs:\nlive   %s\njudged %s", live, judged)
		}
	})
}

// crashJudgedWithLiveProcess is crashWithLiveProcess for an attempt whose
// result was judged before the run stopped: its process group lives on.
func crashJudgedWithLiveProcess(t *testing.T, e *env, recordStart bool) (runID string, pgid int) {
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
		e.store.set(func(tr runmodel.Transition) bool { return tr.FinishAttempt != nil })
		return ok()
	})
	runID, _, err := run(t, e, ex, wf(t, 1, "id: a"))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	if a := e.lastAttempt(runID, "a"); a.Judgement == "" {
		t.Fatalf("attempt not judged: %+v", a)
	}
	return runID, pgid
}

// A verified orphan of a judged attempt is killed without --kill-orphans
// and the attempt completed; an unverified one still refuses the resume.
func TestJudgedOrphans(t *testing.T) {
	t.Parallel()
	t.Run("verified", func(t *testing.T) {
		e := newEnv(t)
		id, pgid := crashJudgedWithLiveProcess(t, e, true)
		res, err := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })).Resume(context.Background(), id, engine.Decisions{})
		if err != nil || res.Status != runmodel.RunSucceeded {
			t.Fatalf("resume: %+v, %v", res, err)
		}
		for deadline := time.Now().Add(5 * time.Second); syscall.Kill(-pgid, 0) == nil; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the orphan of the judged attempt still runs")
			}
		}
	})
	t.Run("unverified", func(t *testing.T) {
		e := newEnv(t)
		id, _ := crashJudgedWithLiveProcess(t, e, false)
		_, err := e.engine(fakeExec(func(context.Context, executor.Request) executor.Result { return ok() })).Resume(context.Background(), id, engine.Decisions{})
		var oe *engine.OrphanError
		if !errors.As(err, &oe) {
			t.Fatalf("err = %v", err)
		}
		e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Running})
	})
}

// One resume with a judged and an unjudged Running task: the unjudged one
// is reconciled (Interrupted), the judged one completed from its
// judgement, untouched by the reconciliation.
func TestJudgedAndUnjudgedTogether(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	release := make(chan struct{})
	ex := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID == "slow" {
			<-release // still running when gogol stops
			return ok()
		}
		return ok()
	})
	e.store.set(func(tr runmodel.Transition) bool {
		if tr.TaskID == "fast" && tr.FinishAttempt != nil {
			defer close(release)
			return true
		}
		return tr.TaskID == "slow" && tr.Event != "task.running"
	})
	id, _, err := run(t, e, ex, wf(t, 2, "id: fast", "id: slow"))
	if err == nil {
		t.Fatal("expected orchestration error")
	}
	e.store.set(nil)
	if e.lastAttempt(id, "fast").Judgement == "" || e.lastAttempt(id, "slow").Judgement != "" {
		t.Fatalf("judgements: fast %+v slow %+v", e.lastAttempt(id, "fast"), e.lastAttempt(id, "slow"))
	}
	if _, err := e.engine(ex).Resume(context.Background(), id, engine.Decisions{}); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"fast": runmodel.Succeeded, "slow": runmodel.Interrupted})
	if p := e.lastEvent(id, "fast", "task.succeeded"); !strings.Contains(p, `"recovered":true`) {
		t.Errorf("fast: %s", p)
	}
}

// A non-exclusive success completed by resume is not compared with the
// run's tree.
func TestJudgedSharedSuccessNotCompared(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	const y = "\n  - {id: s, executor: shell, command: \"true\"}\n"
	stopAt(t, "attempt:judged:s")
	e.runDying(t, writes(nil), w, y)
	writeIn(t, w.wt.Root, "a.go", "package a // later\n")
	if res, err := e.resume(t, writes(nil), w.id, engine.Decisions{}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if p := e.payload(t, w.id, "s", "task.succeeded"); p["tree_check"] != "not_compared" || p["recovered"] != true {
		t.Errorf("task.succeeded = %v", p)
	}
}

// A lane success judged before gogol stopped: the resume records it
// ready and its integration merges it.
func TestJudgedLaneSuccess(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"README": "r\n"})
	agent := &laneAgent{files: map[string]map[string]string{"a": {"src/a/a.txt": "a\n"}}}
	wfl := laneWF(t, 2, `  - {id: a, executor: agent, runner: fake, prompt: p.md, writes: ["src/a/**"], isolation: worktree, checks: [{name: ok, command: "true"}]}
`)
	stopAt(t, "attempt:judged:a")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.verifyEngine(agent).RunIn(context.Background(), w.id, wfl, w.wt.Root, &w.wt)
	}()
	<-done
	engine.SetAttemptHook(nil)
	res, err := e.resumeLanes(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v; events %v", res, err, e.eventTypes(t, w.id))
	}
	if p := e.payload(t, w.id, "a", runmodel.EventLaneReady); p["recovered"] != true || p["tree_check"] != "commit" {
		t.Errorf("lane.ready = %v", p)
	}
	if e.lanes(t, w.id)["a"].State != runmodel.LaneMerged {
		t.Errorf("lane %+v", e.lanes(t, w.id)["a"])
	}
}

// A rate limit judged and resumed before its reset waits for the reset;
// one judged after max_attempts were used by counted attempts is final.
func TestRateLimitResumedBeforeReset(t *testing.T) {
	e := newEnv(t)
	c := clocktest.New(t0)
	a := newRLAgent(c, func(_ string, n int, now time.Time) executor.Result {
		if n == 1 {
			return limited(now, 2*time.Hour)
		}
		return passed()
	})
	stopAt(t, "attempt:judged:a")
	id := engine.NewRunID(time.Now())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.rlEngine(c, a.exec()).Run(context.Background(), id, parseWF(t, "  - {id: a, "+rlTask+", max_attempts: 1}\n"), t.TempDir())
	}()
	<-done
	engine.SetAttemptHook(nil)
	c.Set(t0.Add(time.Hour)) // before the reset
	stop := make(chan struct{})
	go c.FastForward(stop)
	res, err := e.rlEngine(c, a.exec()).Resume(context.Background(), id, engine.Decisions{})
	close(stop)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	until := t0.Add(2*time.Hour + 30*time.Second)
	if calls := a.of("a"); len(calls) != 2 || !calls[1].at.Equal(until) {
		t.Errorf("calls = %+v, want the second at %s", calls, until)
	}
}

// A judgement changed after its task.judged is not applied: resume stops
// before publishing or finishing anything.
func TestJudgementEditedBeforeResume(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	agent := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	stopAt(t, "attempt:judged:g")
	e.runDying(t, agent, w, guardedTask)
	exec1(t, e, "UPDATE task_attempts SET judgement = replace(judgement, '\"attempt\":1', '\"attempt\": 1') WHERE run_id = '"+w.id+"'")
	_, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err == nil || !strings.Contains(err.Error(), "is not the one task.judged recorded") {
		t.Fatalf("resume: %v", err)
	}
	if w.head(t) != w.wt.BaseCommit {
		t.Errorf("branch moved to %s", w.head(t))
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Running})
	if a := e.lastAttempt(w.id, "g"); a.Outcome != "" {
		t.Errorf("attempt finished: %+v", a)
	}
}

// failingUpdateRef puts a git first on PATH whose update-ref fails while
// the returned file exists; everything else runs the real git.
func failingUpdateRef(t *testing.T) (flag string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	flag = filepath.Join(dir, "fail")
	script := "#!/bin/sh\ncase \" $* \" in *\" update-ref \"*) if [ -e '" + flag + "' ]; then echo 'fatal: cannot lock ref' >&2; exit 128; fi;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return flag
}

// A publish that fails with the branch still at O stops the run with the
// judgement pending; a resume publishes it without running the agent
// again.
func TestJudgedPublishInfraFailure(t *testing.T) {
	e := newEnv(t)
	w := newWTRun(t, e, map[string]string{"a.go": "package a\n"})
	var calls atomic.Int32
	inner := writes(map[string]map[string]string{"g": {"g.go": "g"}})
	agent := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		calls.Add(1)
		return inner(ctx, r)
	})
	flag := failingUpdateRef(t)
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := e.verifyEngine(agent).RunIn(context.Background(), w.id, parseWF(t, guardedTask), w.wt.Root, &w.wt)
	if err == nil || !strings.Contains(err.Error(), "publish") {
		t.Fatalf("run: %v", err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"g": runmodel.Running})
	a := e.lastAttempt(w.id, "g")
	j, jerr := rules.ParseJudgement(a.Judgement)
	if jerr != nil || a.Outcome != "" || w.head(t) != w.wt.BaseCommit {
		t.Fatalf("attempt %+v, head %s, %v", a, w.head(t), jerr)
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	res, err := e.resume(t, agent, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("agent ran %d times", n)
	}
	if a := e.lastAttempt(w.id, "g"); a.N != 1 || a.CommitSHA != j.Anchor.Commit || w.head(t) != j.Anchor.Commit {
		t.Errorf("attempt %+v, head %s", a, w.head(t))
	}
	if p := e.payload(t, w.id, "g", "task.succeeded"); p["recovered"] != true {
		t.Errorf("task.succeeded = %v", p)
	}
}
