package verify_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Judged attempts in verification.

const implTask = `
  - id: impl
    executor: shell
    command: "printf 'x\n' > impl.txt"
    writes: ["impl.txt"]
    checks:
      - {name: has, command: "test -s impl.txt"}
`

// unfinished is a store whose finishing transitions of successes fail
// once armed: gogol "dies" after the judgement, before the finish.
type unfinished struct {
	engine.Store
	armed atomic.Bool
}

func (u *unfinished) Transition(ctx context.Context, t runmodel.Transition) (int64, error) {
	if u.armed.Load() && t.FinishAttempt != nil && t.To == runmodel.Succeeded {
		return 0, errors.New("injected storage failure")
	}
	return u.Store.Transition(ctx, t)
}

// judgedThenDied runs the trusted workflow in a worktree whose finishing
// transaction of a success fails: the run stops with the attempt judged
// and open.
func (f *fixture) judgedThenDied() {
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
	sum := sha256.Sum256(data)
	src := runmodel.WorkflowSource{File: "wf.yaml", SHA256: hex.EncodeToString(sum[:])}
	s := f.store()
	defer s.Close()
	u := &unfinished{Store: s}
	u.armed.Store(true)
	eng := newEngine(u, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, f.state, nil)
	if _, err := eng.RunFrom(context.Background(), f.id, w, f.workDir, f.wt, src); err == nil {
		f.t.Fatal("expected the orchestration to fail")
	}
	f.headSave = f.head()
}

func judgedFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, implTask, map[string]string{"README": "r\n"})
	return f
}

// A run whose success was judged verifies, and the judgement is reported.
func TestJudgedRunVerifies(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "attempt 1 judgement", verify.JudgedCompleted)
}

// A judgement edited after the run is found by its hash.
func TestJudgementEdited(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.run("", nil)
	f.exec(`UPDATE task_attempts SET judgement = replace(judgement, '"verdict":"pass"', '"verdict":"fail"') WHERE run_id = ?`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "impl", "attempt 1 judgement", "it was changed after it was judged")
}

// A judgement deleted after the run: its task.judged has no record.
func TestJudgementDeleted(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.run("", nil)
	f.exec(`UPDATE task_attempts SET judgement = NULL WHERE run_id = ?`, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "attempt 1 judgement", "the journal records a judgement of the attempt that is not stored")
}

// A judged attempt whose finish never happened is pending completion:
// not verifiable, and the task is not verified.
func TestJudgedPendingCompletion(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.judgedThenDied()
	rep, out := f.verify(verify.Request{})
	if exitOf(rep) == 0 {
		t.Fatalf("a pending completion verified:\n%s", out)
	}
	if !strings.Contains(out, verify.JudgedPending) {
		t.Errorf("report lacks the pending completion:\n%s", out)
	}
}

// Completed by resume from the judgement: verifies, reported as recovered.
func TestJudgedRecoveredCompletion(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.judgedThenDied()
	if res := f.resume(nil, engine.Decisions{}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "completed by resume", "tree_check commit")
}

// The branch moved before the commit step: interrupted after its
// judgement, and a retry finishes the run, which verifies.
func TestJudgedBranchMovedVerifies(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.judgedThenDied()
	git(t, f.wt.Root, "commit", "-q", "--allow-empty", "-m", "outside")
	f.resume(nil, engine.Decisions{})
	if a := f.attempt("impl"); a.ErrorClass != executor.ClassBranchMoved {
		t.Fatalf("attempt %+v", a)
	}
	if res := f.resume(nil, engine.Decisions{Retry: []string{"impl"}}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("retry: %+v", res)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, verify.JudgedInterrupted)
}

// A recorded commit whose parent is not the judgement's O.
func TestJudgedCommitWrongParent(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.run("", nil)
	a := f.attempt("impl")
	// A commit of the same tree on another parent, recorded in its place.
	other := git(t, f.wt.Root, "commit-tree", a.CommitSHA+"^{tree}", "-p", a.CommitSHA, "-m", "x")
	git(t, f.wt.Root, "update-ref", "refs/heads/"+f.wt.Branch, other)
	f.exec(`UPDATE task_attempts SET commit_sha = ? WHERE run_id = ?`, other, f.id)
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "the judgement prepared commit")
}

// The prepared commit itself, re-parented by a rewrite of the branch.
func TestJudgedCommitParentRewritten(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.run("", nil)
	a := f.attempt("impl")
	j, err := rules.ParseJudgement(a.Judgement)
	if err != nil {
		t.Fatal(err)
	}
	// Forge a judgement naming another O and rewrite its hash in the
	// journal, as a forger who rechains would.
	forged := strings.Replace(a.Judgement, j.Anchor.Parent, strings.Repeat("0", 40), 1)
	f.exec(`UPDATE task_attempts SET judgement = ? WHERE run_id = ?`, forged, f.id)
	f.exec(`UPDATE execution_events SET payload = replace(replace(payload, ?, ?), ?, ?) WHERE run_id = ?`,
		rules.RecordSHA256(a.Judgement), rules.RecordSHA256(forged), j.Anchor.Parent, strings.Repeat("0", 40), f.id)
	f.rechain()
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "the judgement's expected parent is 000000000000")
}

// A drift halt written with the recovered completion verifies as far as
// the halt goes; one naming another tree is rejected.
func TestJudgedDriftHalt(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.judgedThenDied()
	write(t, f.wt.Root, "README", "changed\n")
	if res := f.resume(nil, engine.Decisions{}); res.Status != runmodel.RunFailed {
		t.Fatalf("resume: %+v", res)
	}
	_, out := f.verify(verify.Request{})
	if strings.Contains(out, "drift halt") {
		t.Errorf("the drift halt was reported:\n%s", out)
	}
	f.exec(`UPDATE execution_events SET payload = replace(payload, '"tree_sha256":"', '"tree_sha256":"00') WHERE run_id = ? AND type = ?`, f.id, runmodel.EventTreeExpected)
	f.rechain()
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "drift halt", "is not its judged tree")
}

// An attempt started after run.protocol that ends without a judgement is
// a finding; one started before it is legacy.
func TestJudgementRequiredAfterMarker(t *testing.T) {
	t.Parallel()
	f := judgedFixture(t)
	f.run("", nil)
	f.exec(`UPDATE task_attempts SET judgement = NULL WHERE run_id = ?`, f.id)
	f.exec(`DELETE FROM execution_events WHERE run_id = ? AND type = ?`, f.id, runmodel.EventJudged)
	f.exec(`UPDATE execution_events SET payload = json_remove(payload, '$.record_sha256') WHERE run_id = ?`, f.id)
	f.rechain()
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "ended without one")
	// Without the marker the same run is a legacy run.
	f.exec(`DELETE FROM execution_events WHERE run_id = ? AND type = ?`, f.id, runmodel.EventProtocol)
	f.rechain()
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0)
}

// humanAgent writes its task's files and asks for a person.
type humanAgent struct{ passAgent }

func (a humanAgent) Execute(ctx context.Context, r executor.Request) (executor.Result, error) {
	res, err := a.passAgent.Execute(ctx, r)
	res.Agent.Reply = `{"verdict":"human","reason":"unsure"}`
	return res, err
}

// A judged NeedsHuman approved later: the judgement is compared with the
// task.needs_human event, the commit with the approval, and both verify.
func TestJudgedNeedsHumanApproved(t *testing.T) {
	t.Parallel()
	const y = `
  - id: implement
    executor: agent
    runner: fake
    prompt: p.md
    writes: ["impl.txt"]
`
	f := newFixture(t, y, nil)
	agent := humanAgent{passAgent{writes: map[string]map[string]string{"implement": {"impl.txt": "i\n"}}}}
	if res := f.run("", agent); res.Status == runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	if res := f.resume(agent, engine.Decisions{Approve: []string{"implement"}, Reason: "looks right"}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("approve: %+v", res)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, verify.JudgedDecided)
}

// A run begun by a binary before judgements (no marker, no judgements)
// and finished by this one: the early attempt is legacy, the later one
// judged, and the run verifies.
func TestJudgedMixedLegacyRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "", map[string]string{"README": "r\n"})
	allow := filepath.Join(f.ext, "allow")
	write(t, f.top, "wf.yaml", wfHeader+buildTask+`
  - id: later
    executor: shell
    depends_on: [build]
    command: "printf 'l\n' > l.txt"
    writes: ["l.txt"]
    checks:
      - {name: allowed, command: "test -f '`+allow+`'"}
`)
	git(t, f.top, "commit", "-q", "-am", "workflow")
	if res := f.run("", nil); res.Status == runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	// What an older binary would have left: no judgements, no marker.
	f.exec(`UPDATE task_attempts SET judgement = NULL WHERE run_id = ?`, f.id)
	f.exec(`DELETE FROM execution_events WHERE run_id = ? AND type IN (?, ?)`, f.id, runmodel.EventJudged, runmodel.EventProtocol)
	f.exec(`UPDATE execution_events SET payload = json_remove(payload, '$.record_sha256') WHERE run_id = ?`, f.id)
	f.rechain()
	write(t, f.ext, "allow", "")
	if res := f.resume(nil, engine.Decisions{Retry: []string{"later"}}); res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v", res)
	}
	if a := f.attempt("later"); a.N != 2 || a.Judgement == "" {
		t.Fatalf("later attempt %+v", a)
	}
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, verify.JudgedCompleted)
}
