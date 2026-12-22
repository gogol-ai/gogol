//go:build unix

package verify_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Interrupted-attempt rollbacks on real runs: an attempt of
// an eligible task is cut off before its judgement is stored, as if gogol
// died there, and a resume rolls it back.

// dyingStore ends the goroutine storing a judgement while die is set.
type dyingStore struct {
	*sqlite.Store
	die *atomic.Bool
}

func (d dyingStore) RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error {
	if d.die.Load() {
		runtime.Goexit()
	}
	return d.Store.RecordJudgement(ctx, runID, taskID, n, record, detail, at)
}

// stepAgent runs do for each attempt, then passes.
type stepAgent func(r executor.Request)

func (a stepAgent) Execute(_ context.Context, r executor.Request) (executor.Result, error) {
	if r.Started != nil {
		if err := r.Started(executor.Process{PGID: 1}); err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}, nil
		}
	}
	if a != nil {
		a(r)
	}
	now := time.Now()
	return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass","reason":"ok"}`}, StartedAt: now, FinishedAt: now}, nil
}

// selfConfining gives each agent task of w the built-in codex runner, which
// confines itself, so that its attempts are rollback-eligible.
func selfConfining(t *testing.T, w *workflow.Workflow) *workflow.Workflow {
	t.Helper()
	res, err := runner.New("", "").Resolve("codex")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Spec)
	for i := range w.Tasks {
		if w.Tasks[i].Executor == workflow.ExecutorAgent {
			w.Tasks[i].Config[runner.ConfigRunnerSpec] = string(b)
		}
	}
	return w
}

// crashEligible runs the trusted workflow in a new worktree; attempt
// `crashAt` of task g runs first(r) and gogol dies before its judgement.
func (f *fixture) crashEligible(crashAt int, work func(r executor.Request)) {
	f.t.Helper()
	f.id = engine.NewRunID(time.Now())
	base := git(f.t, f.top, "rev-parse", "HEAD")
	root := filepath.Join(f.state, "worktrees", f.id)
	if err := worktree.Create(context.Background(), f.top, root, worktree.Branch(f.id), base); err != nil {
		f.t.Fatal(err)
	}
	f.wt = &runmodel.Worktree{Root: root, Branch: worktree.Branch(f.id), BaseCommit: base}
	f.workDir = root
	data, err := os.ReadFile(filepath.Join(f.top, "wf.yaml"))
	if err != nil {
		f.t.Fatal(err)
	}
	w, err := workflowfile.Parse(strings.NewReader(string(data)))
	if err != nil {
		f.t.Fatal(err)
	}
	selfConfining(f.t, w)
	sum := sha256.Sum256(data)
	src := runmodel.WorkflowSource{File: "wf.yaml", SHA256: hex.EncodeToString(sum[:])}
	s := f.store()
	defer s.Close()
	var die atomic.Bool
	agent := stepAgent(func(r executor.Request) {
		if work != nil {
			work(r)
		}
		if r.TaskID == "g" && r.Attempt == crashAt {
			die.Store(true)
		}
	})
	eng := newEngine(dyingStore{Store: s, die: &die}, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}, workflow.ExecutorAgent: agent}, f.state, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = eng.RunFrom(context.Background(), f.id, w, f.workDir, f.wt, src)
	}()
	<-done
}

const eligibleWF = `
  - id: s
    executor: shell
    command: "printf 's\n' > s.txt"
    writes: ["s.txt"]
  - id: g
    executor: agent
    runner: fake
    prompt: p.md
    depends_on: [s]
    retry_safe: true
    max_attempts: 3
    writes: ["src/**"]
    checks: [{name: has, command: "test -f src/a.txt"}]
`

func editSrc(r executor.Request) {
	if r.Attempt == 1 {
		_ = os.WriteFile(filepath.Join(r.WorkDir, "src", "a.txt"), []byte("attempt 1\n"), 0o644)
		_ = os.WriteFile(filepath.Join(r.WorkDir, "src", "b.txt"), []byte("debris\n"), 0o644)
	}
}

func newEligibleFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixture(t, eligibleWF, map[string]string{"p.md": "p\n", "src/a.txt": "orig\n"})
}

// Rolled back and retried: verified; the stored record and the git
// history agree with the journal.
func TestInterruptedRolledBackVerifies(t *testing.T) {
	t.Parallel()
	f := newEligibleFixture(t)
	f.crashEligible(1, editSrc)
	if res := f.resume(stepAgent(nil), engine.Decisions{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	if r := f.attemptN("g", 1).InterruptedRollback; r == nil || r.Outcome != runmodel.RollbackDone {
		t.Fatalf("attempt 1 not rolled back: %+v", r)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0)

	// The record edited: a mismatch naming tree_after.
	a := f.attemptN("g", 1)
	f.exec(`UPDATE task_attempts SET interrupted_rollback = json_set(interrupted_rollback, '$.tree_after', 'forged') WHERE id = ?`, a.ID)
	rep, out = f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 1, "attempt 1 interrupted rollback tree_after")
}

// What the stored record says about the checkpoint, and whether the
// attempt was eligible, is checked against the journal: changing or
// clearing it in the state directory alone is a mismatch, not a rollback
// that goes unchecked.
func TestInterruptedRollbackStoredFactsVsJournal(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, sql, want string }{
		{"checkpoint head", `UPDATE task_attempts SET interrupted_rollback = json_set(interrupted_rollback, '$.checkpoint.head', 'forged') WHERE id = ?`,
			"attempt 1 interrupted rollback checkpoint_head"},
		{"checkpoint removed", `UPDATE task_attempts SET interrupted_rollback = json_remove(interrupted_rollback, '$.checkpoint') WHERE id = ?`,
			"attempt 1 interrupted rollback checkpoint_head"},
		{"eligibility cleared", `UPDATE task_attempts SET rollback_eligible = NULL WHERE id = ?`, "attempt 1 rollback_eligible"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newEligibleFixture(t)
			f.crashEligible(1, editSrc)
			if res := f.resume(stepAgent(nil), engine.Decisions{}); res.Status != runmodel.RunSucceeded {
				t.Fatalf("resume: %+v", res)
			}
			f.exec(c.sql, f.attemptN("g", 1).ID)
			rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
			wantExit(t, rep, out, 1, c.want)
		})
	}
}

// The next attempt's agent committed before gogol's run commit: the
// checkpoint's head is still in its history.
func TestInterruptedNextAgentCommitted(t *testing.T) {
	t.Parallel()
	f := newEligibleFixture(t)
	f.crashEligible(1, editSrc)
	agent := stepAgent(func(r executor.Request) {
		_ = os.WriteFile(filepath.Join(r.WorkDir, "src", "c.txt"), []byte("c\n"), 0o644)
		git(t, r.WorkDir, "add", "-A")
		git(t, r.WorkDir, "commit", "-q", "-m", "agent's own")
		_ = os.WriteFile(filepath.Join(r.WorkDir, "src", "d.txt"), []byte("d\n"), 0o644)
	})
	if res := f.resume(agent, engine.Decisions{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0)
}

// The next recorded commit without the checkpoint's head in its history:
// previous_commit_missing.
func TestInterruptedCheckpointLostFromHistory(t *testing.T) {
	t.Parallel()
	f := newEligibleFixture(t)
	f.crashEligible(1, editSrc)
	if res := f.resume(stepAgent(nil), engine.Decisions{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	// The branch rewritten past the checkpoint (s's run commit), and the
	// retried attempt's commit recorded as one made there.
	git(t, f.wt.Root, "reset", "-q", "--hard", f.wt.BaseCommit)
	write(t, f.wt.Root, "src/other.txt", "x\n")
	git(t, f.wt.Root, "add", "-A")
	git(t, f.wt.Root, "commit", "-q", "-m", "rewrite")
	a := f.attemptN("g", 2)
	f.exec(`UPDATE task_attempts SET commit_sha = ? WHERE id = ?`, git(t, f.wt.Root, "rev-parse", "HEAD"), a.ID)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "previous_commit_missing")
}

// A rollback that failed on a corrupted copy, and one the operator
// abandoned, verify as what they are.
func TestInterruptedFailedAndAbandonedVerify(t *testing.T) {
	t.Parallel()
	f := newEligibleFixture(t)
	f.crashEligible(1, editSrc)
	write(t, filepath.Join(f.state, "runs", f.id, "guard", "g.1", "files"), "src/a.txt", "corrupt\n")
	if res := f.resume(stepAgent(nil), engine.Decisions{}); res.Status != runmodel.RunFailed {
		t.Fatalf("resume: %+v", res)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "failed: not recomputed")

	g := newEligibleFixture(t)
	g.crashEligible(1, func(r executor.Request) {
		editSrc(r)
		if r.Attempt == 1 {
			git(t, r.WorkDir, "add", "-A")
			git(t, r.WorkDir, "commit", "-q", "-m", "agent's own")
		}
	})
	g.resume(stepAgent(nil), engine.Decisions{})
	rep, out = g.verify(verify.Request{})
	wantExit(t, rep, out, 2, verify.RollbackPending)
	if res := g.resume(stepAgent(nil), engine.Decisions{Fail: []string{"g"}}); res.Status != runmodel.RunFailed {
		t.Fatalf("--fail: %+v", res)
	}
	rep, out = g.verify(verify.Request{ExpectHead: g.headSave})
	wantExit(t, rep, out, 0, "failed: not recomputed")
}

const loopEligibleWF = `
  - id: g
    executor: agent
    runner: fake
    prompt: p.md
    retry_safe: true
    max_attempts: 2
    max_iterations: 3
    rollback: task_start
    writes: ["src/**"]
    checks: [{name: it, command: "test -f src/ok.txt"}]
`

// Attempt 2 started with a loop rollback of attempt 1, was interrupted and
// rolled back to its own start: both rollbacks verify, each against its
// own record and event.
func TestInterruptedAfterLoopRollbackVerifies(t *testing.T) {
	t.Parallel()
	f := newFixture(t, loopEligibleWF, map[string]string{"p.md": "p\n", "src/a.txt": "orig\n"})
	f.crashEligible(2, func(r executor.Request) {
		_ = os.WriteFile(filepath.Join(r.WorkDir, "src", "a.txt"), []byte("attempt\n"), 0o644)
	})
	agent := stepAgent(func(r executor.Request) {
		_ = os.WriteFile(filepath.Join(r.WorkDir, "src", "ok.txt"), []byte("ok\n"), 0o644)
	})
	if res := f.resume(agent, engine.Decisions{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	a2 := f.attemptN("g", 2)
	if a2.Rollback == nil || a2.InterruptedRollback == nil || a2.InterruptedRollback.Outcome != runmodel.RollbackDone {
		t.Fatalf("attempt 2: %+v", a2)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "rolled back before attempts 2")
}

func (f *fixture) attemptN(task string, n int) runmodel.AttemptRecord {
	f.t.Helper()
	s := f.store()
	defer s.Close()
	atts, err := s.Attempts(context.Background(), f.id, task)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, a := range atts {
		if a.N == n {
			return a
		}
	}
	f.t.Fatalf("no attempt %d of %s", n, task)
	return runmodel.AttemptRecord{}
}
