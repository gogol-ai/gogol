//go:build unix

package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// replies is a fake agent: each task answers with the reply of its id, and
// tasks whose reply is "!fail" fail as a process with the given class.
func replies(m map[string]string) fakeExec {
	return func(_ context.Context, r executor.Request) executor.Result {
		reply := m[r.TaskID]
		if reply == "!transient" {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
}

// verifyEngine runs agent tasks with agent and shell tasks and every check
// with the real shell executor.
func (e *env) verifyEngine(agent engine.Executor) *engine.Engine {
	return newEngine(e.store, map[string]engine.Executor{
		workflow.ExecutorShell: &shell.Executor{},
		workflow.ExecutorAgent: agent,
	}, e.stateDir, nil)
}

func parseWF(t *testing.T, y string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution: {max_parallel: 4}\ntasks:\n" + y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

const agentTask = "executor: agent, runner: fake, prompt: p.md"

func (e *env) runVerify(t *testing.T, agent engine.Executor, w *workflow.Workflow) (string, engine.Result, string) {
	t.Helper()
	id := engine.NewRunID(time.Now())
	dir := t.TempDir()
	if slices.ContainsFunc(w.Tasks, func(t workflow.Task) bool { return t.Exclusive() || t.UnderAssumptionApproval() }) {
		// The engine runs these only in a git work tree.
		dir = gitRepo(t, nil)
	}
	res, err := e.verifyEngine(agent).Run(context.Background(), id, w, dir)
	if err != nil {
		t.Fatal(err)
	}
	return id, res, dir
}

func TestVerdictDecidesOutcome(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: pass, `+agentTask+`}
  - {id: fail, `+agentTask+`, max_attempts: 3}
  - {id: human, `+agentTask+`}
  - {id: missing, `+agentTask+`}
  - {id: invalid, `+agentTask+`}
  - {id: trusted, `+agentTask+`, verdict: none}
  - {id: flaky, `+agentTask+`, max_attempts: 2, retry_delay: 1ms}
  - {id: after-human, executor: shell, command: "true", depends_on: [human]}
  - {id: after-fail, executor: shell, command: "true", depends_on: [fail]}
  - {id: sh-ok, executor: shell, command: "true"}
  - {id: sh-fail, executor: shell, command: "exit 3", max_attempts: 2, retry_delay: 1ms}
`)
	var flakyCalls atomic.Int32
	agent := fakeExec(func(ctx context.Context, r executor.Request) executor.Result {
		if r.TaskID == "flaky" && flakyCalls.Add(1) == 1 {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
		}
		return replies(map[string]string{
			"pass":    "Done.\n{\"verdict\":\"pass\",\"reason\":\"tests added\"}",
			"fail":    `{"verdict":"fail","reason":"cannot build"}`,
			"human":   `{"verdict":"human","reason":"schema change needs review"}`,
			"missing": "All done!",
			"invalid": `{"verdict":"maybe"}`,
			"trusted": "done",
			"flaky":   `{"verdict":"pass"}`,
		})(ctx, r)
	})
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunNeedsHuman || strings.Join(res.Waiting, ",") != "human,missing,invalid" || len(res.Awaiting) != 0 {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{
		"pass": runmodel.Succeeded, "fail": runmodel.Failed, "human": runmodel.NeedsHuman, "missing": runmodel.NeedsHuman,
		"invalid": runmodel.NeedsHuman, "trusted": runmodel.Succeeded, "flaky": runmodel.Succeeded,
		// A task waiting for a person holds back its dependents without
		// blocking them; unrelated tasks run.
		"after-human": runmodel.Pending, "after-fail": runmodel.Blocked,
		"sh-ok": runmodel.Succeeded, "sh-fail": runmodel.Failed,
	})
	type want struct {
		n       int
		verdict runmodel.Verdict
		reason  string
		class   executor.ErrorClass
	}
	for task, w := range map[string]want{
		"pass":    {1, runmodel.VerdictPass, "tests added", ""},
		"fail":    {1, runmodel.VerdictFail, "cannot build", executor.ClassUnmet}, // unmet is not retried
		"human":   {1, runmodel.VerdictHuman, "schema change needs review", ""},
		"missing": {1, runmodel.VerdictMissing, "", ""},
		"invalid": {1, runmodel.VerdictInvalid, "", ""},
		"trusted": {1, runmodel.VerdictPass, "", ""},
		"flaky":   {2, runmodel.VerdictPass, "", ""}, // a process failure keeps its retry rules
		"sh-ok":   {1, runmodel.VerdictPass, "", ""},
		"sh-fail": {2, runmodel.VerdictFail, "", ""}, // shell failures are retried as before
	} {
		atts := e.attempts(id, task)
		last := atts[len(atts)-1]
		if len(atts) != w.n || last.Verdict != w.verdict || last.VerdictReason != w.reason || last.ErrorClass != w.class {
			t.Errorf("%s: %d attempts, last = %+v; want %+v", task, len(atts), last, w)
		}
	}
	if a := e.attempts(id, "flaky")[0]; a.Verdict != "" {
		t.Errorf("a failed process has no verdict, got %q", a.Verdict)
	}
	if a := e.attempts(id, "fail")[0]; a.Outcome != executor.OutcomeSucceeded || a.Error != "verdict fail: cannot build" {
		t.Errorf("fail attempt = %+v", a)
	}
}

func TestLegacySnapshotWithoutVerdictMode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, "  - {id: a, "+agentTask+"}\n")
	w.Tasks[0].Verdict = "" // as decoded from a snapshot written before verdicts
	id, res, _ := e.runVerify(t, replies(map[string]string{"a": "done"}), w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if a := e.attempts(id, "a")[0]; a.Verdict != runmodel.VerdictPass {
		t.Fatalf("attempt = %+v", a)
	}
}

func TestChecksRunAfterPass(t *testing.T) {
	e := newEnv(t)
	t.Setenv("VERIFY_SECRET", "s3cret")
	w := parseWF(t, `
  - id: good
    executor: shell
    command: "echo work > out.txt"
    env: [PATH]
    checks:
      - {name: exists, command: "test -f out.txt && echo found"}
      - {name: no-secret, command: "test -z \"$VERIFY_SECRET\""}
  - id: claimed
    executor: agent
    runner: fake
    prompt: p.md
    checks:
      - {name: tests, command: "echo 'FAIL: TestX' >&2; exit 1"}
      - {name: never, command: "touch never-ran"}
  - id: gave-up
    executor: agent
    runner: fake
    prompt: p.md
    checks: [{name: never2, command: "touch never-ran-2"}]
`)
	id, res, dir := e.runVerify(t, replies(map[string]string{
		"claimed": "All tests pass.\n{\"verdict\":\"pass\",\"reason\":\"tests pass\"}",
		"gave-up": `{"verdict":"fail"}`,
	}), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"good": runmodel.Succeeded, "claimed": runmodel.Failed, "gave-up": runmodel.Failed})

	checks := e.checks(id, "good")
	if len(checks) != 2 || !checks[0].Passed() || !checks[1].Passed() || checks[0].Command != "test -f out.txt && echo found" {
		t.Fatalf("good checks = %+v", checks)
	}
	if out, _ := os.ReadFile(filepath.Join(e.stateDir, checks[0].StdoutPath)); string(out) != "found\n" {
		t.Errorf("check stdout = %q", out)
	}

	// The agent's claim does not count: the failing check stops the rest.
	a := e.attempts(id, "claimed")[0]
	if a.Verdict != runmodel.VerdictPass || a.ErrorClass != executor.ClassUnmet || a.Error != `check "tests" failed (exit code 1)` {
		t.Errorf("claimed attempt = %+v", a)
	}
	checks = e.checks(id, "claimed")
	if len(checks) != 1 || checks[0].Passed() || *checks[0].ExitCode != 1 {
		t.Errorf("claimed checks = %+v", checks)
	}
	for _, f := range []string{"never-ran", "never-ran-2"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s: check ran although it must not", f)
		}
	}
	if got := e.checks(id, "gave-up"); len(got) != 0 {
		t.Errorf("checks ran after a fail verdict: %+v", got)
	}

	// The check output is kept in the notes directory, which every attempt
	// of the task receives as GOGOL_ARTIFACT_DIR.
	notes, err := os.ReadFile(filepath.Join(e.stateDir, "runs", id, "artifacts", "claimed", "notes", "checks", "attempt-1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(notes); !strings.Contains(s, `== check tests: check "tests" failed (exit code 1)`) || !strings.Contains(s, "FAIL: TestX") {
		t.Errorf("notes = %q", s)
	}
}

func TestCheckTimeoutFailsAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - id: a
    executor: shell
    command: "true"
    kill_grace: 0s
    checks: [{name: slow, command: "sleep 30", timeout: 200ms}]
`)
	start := time.Now()
	id, res, _ := e.runVerify(t, replies(nil), w)
	if res.Status != runmodel.RunFailed || time.Since(start) > 10*time.Second {
		t.Fatalf("res = %+v after %v", res, time.Since(start))
	}
	c := e.checks(id, "a")
	if len(c) != 1 || c[0].Outcome != executor.OutcomeTimeout {
		t.Fatalf("checks = %+v", c)
	}
	if a := e.attempts(id, "a")[0]; a.ErrorClass != executor.ClassUnmet || a.Error != `check "slow" timed out` {
		t.Fatalf("attempt = %+v", a)
	}
}

func TestCancelDuringCheck(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - id: a
    executor: shell
    command: "true"
    kill_grace: 0s
    checks: [{name: slow, command: "touch check-started; sleep 30"}]
  - {id: b, executor: shell, command: "true", depends_on: [a]}
`)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(filepath.Join(dir, "check-started")); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	id := engine.NewRunID(time.Now())
	res, err := e.verifyEngine(replies(nil)).Run(ctx, id, w, dir)
	if err != nil || res.Status != runmodel.RunCancelled {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "b": runmodel.Cancelled})
	c := e.checks(id, "a")
	if len(c) != 1 || c[0].Outcome != executor.OutcomeCancelled {
		t.Fatalf("checks = %+v", c)
	}
}

func TestResumeNeedsHumanRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, "  - {id: a, "+agentTask+"}\n  - {id: b, executor: shell, command: \"true\", depends_on: [a]}\n")
	id, res, _ := e.runVerify(t, replies(map[string]string{"a": "no verdict"}), w)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	run, _ := e.db.GetRun(context.Background(), id)
	if run.Status != runmodel.RunNeedsHuman {
		t.Fatalf("stored status = %s", run.Status)
	}
	// Resuming without a decision is allowed and changes nothing.
	res, err := e.verifyEngine(replies(nil)).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunNeedsHuman || len(res.Waiting) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.NeedsHuman, "b": runmodel.Pending})
}

func (e *env) checks(runID, task string) []runmodel.CheckRecord {
	e.t.Helper()
	atts := e.attempts(runID, task)
	if len(atts) == 0 {
		e.t.Fatalf("task %s has no attempts", task)
	}
	c, err := e.db.Checks(context.Background(), atts[len(atts)-1].ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// waitingRun leaves task "review" NeedsHuman, with "ship" depending on it.
func waitingRun(t *testing.T, e *env) string {
	t.Helper()
	w := parseWF(t, `
  - {id: review, `+agentTask+`, max_attempts: 1}
  - {id: ship, executor: shell, command: "true", depends_on: [review]}
  - {id: other, executor: shell, command: "true"}
`)
	id, res, _ := e.runVerify(t, replies(map[string]string{"review": `{"verdict":"human","reason":"needs a look"}`}), w)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	return id
}

func (e *env) lastEvent(runID, task, typ string) string {
	e.t.Helper()
	evs, err := e.db.Events(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].TaskID == task && evs[i].Type == typ {
			return evs[i].Payload
		}
	}
	return ""
}

func TestApproveWaitingTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := waitingRun(t, e)
	res, err := e.verifyEngine(replies(nil)).Resume(context.Background(), id,
		engine.Decisions{Approve: []string{"review"}, Reason: "reads fine"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.Succeeded, "ship": runmodel.Succeeded, "other": runmodel.Succeeded})
	ev := e.lastEvent(id, "review", "task.approved")
	for _, want := range []string{`"operator_reason":"reads fine"`, `"overrides_verdict":"human"`, `"verdict_reason":"needs a look"`, `"reason":"operator_approve"`} {
		if !strings.Contains(ev, want) {
			t.Errorf("approval event %q lacks %s", ev, want)
		}
	}
	if n := len(e.attempts(id, "review")); n != 1 {
		t.Errorf("approval ran the task again: %d attempts", n)
	}
}

func TestRejectWaitingTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := waitingRun(t, e)
	res, err := e.verifyEngine(replies(nil)).Resume(context.Background(), id, engine.Decisions{Reject: []string{"review"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.Failed, "ship": runmodel.Blocked})
	if a := e.attempts(id, "review")[0]; a.ErrorClass != executor.ClassUnmet || a.Verdict != runmodel.VerdictHuman {
		t.Errorf("attempt = %+v", a)
	}
	if ev := e.lastEvent(id, "review", "task.rejected"); !strings.Contains(ev, `"error_class":"unmet"`) {
		t.Errorf("rejection event = %q", ev)
	}
}

func TestRetryWaitingTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := waitingRun(t, e)
	res, err := e.verifyEngine(replies(map[string]string{"review": `{"verdict":"pass"}`})).Resume(context.Background(), id,
		engine.Decisions{Retry: []string{"review"}, Reason: "clarified the prompt"})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if atts := e.attempts(id, "review"); len(atts) != 2 || atts[1].Verdict != runmodel.VerdictPass {
		t.Fatalf("attempts = %+v", atts)
	}
	if ev := e.lastEvent(id, "review", "task.pending"); !strings.Contains(ev, `"reason":"operator_retry"`) ||
		!strings.Contains(ev, `"operator_reason":"clarified the prompt"`) {
		t.Errorf("retry event = %q", ev)
	}
}

func TestBadDecisionsChangeNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := waitingRun(t, e)
	before, _ := e.db.Events(context.Background(), id)
	eng := e.verifyEngine(replies(nil))
	for name, d := range map[string]engine.Decisions{
		"approve and reject":   {Approve: []string{"review"}, Reject: []string{"review"}},
		"approve and retry":    {Approve: []string{"review"}, Retry: []string{"review"}},
		"approve finished":     {Approve: []string{"other"}},
		"reject pending":       {Reject: []string{"ship"}},
		"fail waiting":         {Fail: []string{"review"}},
		"unknown task":         {Approve: []string{"nope"}},
		"reason, no decision":  {Reason: "why not"},
		"valid then a problem": {Approve: []string{"review"}, Reject: []string{"other"}},
	} {
		if _, err := eng.Resume(context.Background(), id, d); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	after, _ := e.db.Events(context.Background(), id)
	if len(after) != len(before) {
		t.Fatalf("rejected decisions changed the journal: %d -> %d events", len(before), len(after))
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.NeedsHuman, "ship": runmodel.Pending})
	run, _ := e.db.GetRun(context.Background(), id)
	if run.Status != runmodel.RunNeedsHuman {
		t.Errorf("run status = %s", run.Status)
	}
}

// A task waiting for a person survives an orchestrator crash; the task that
// was running is reconciled as usual.
func TestKillWhileWaitingThenResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: review, `+agentTask+`}
  - {id: slow, executor: shell, command: "true", depends_on: [review-done]}
  - {id: review-done, executor: shell, command: "true"}
`)
	// "review" ends NeedsHuman; then "slow"'s result cannot be stored, as if
	// the orchestrator died while it ran.
	agent := replies(map[string]string{"review": "no verdict here"})
	store := e.store
	var crashed atomic.Bool
	shellEx := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "slow" && !crashed.Swap(true) {
			store.set(func(runmodel.Transition) bool { return true })
		}
		return ok()
	})
	id := engine.NewRunID(time.Now())
	eng := newEngine(e.store, map[string]engine.Executor{workflow.ExecutorShell: shellEx, workflow.ExecutorAgent: agent}, e.stateDir, nil)
	if _, err := eng.Run(context.Background(), id, w, t.TempDir()); err == nil {
		t.Fatal("expected an orchestration error")
	}
	store.set(nil)
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.NeedsHuman, "slow": runmodel.Running})

	res, err := eng.Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunInterrupted || len(res.Awaiting) != 1 || len(res.Waiting) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"review": runmodel.NeedsHuman, "slow": runmodel.Interrupted})
	res, err = eng.Resume(context.Background(), id, engine.Decisions{Retry: []string{"slow"}, Approve: []string{"review"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}
