//go:build unix

package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func iterations(atts []runmodel.AttemptRecord) []int {
	var out []int
	for _, a := range atts {
		out = append(out, a.Iteration)
	}
	return out
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (e *env) events(runID, task, typ string) []string {
	e.t.Helper()
	evs, err := e.db.Events(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.TaskID == task && ev.Type == typ {
			out = append(out, ev.Payload)
		}
	}
	return out
}

// agentByAttempt is a fake agent whose reply depends on the attempt number
// (1-based); attempts past the list pass.
func agentByAttempt(replies ...string) fakeExec {
	return func(_ context.Context, r executor.Request) executor.Result {
		reply := `{"verdict":"pass"}`
		if r.Attempt <= len(replies) {
			reply = replies[r.Attempt-1]
		}
		if reply == "!transient" {
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: reply}}
	}
}

// A loop task redoes its work after a failed check, at once, until the
// check passes; the work and its checks see the iteration.
func TestLoopUntilChecksPass(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - id: fix
    executor: shell
    command: 'echo "$GOGOL_ITERATION" > "iter-$GOGOL_ATTEMPT"'
    max_iterations: 5
    retry_delay: 1h
    checks: [{name: third, command: 'echo "iteration $GOGOL_ITERATION"; test "$GOGOL_ITERATION" -ge 3'}]
  - {id: after, executor: shell, command: "true", depends_on: [fix]}
`)
	id, res, dir := e.runVerify(t, agentByAttempt(), w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"fix": runmodel.Succeeded, "after": runmodel.Succeeded})
	atts := e.attempts(id, "fix")
	if got := iterations(atts); !sameInts(got, []int{1, 2, 3}) {
		t.Fatalf("iterations = %v", got)
	}
	for i, a := range atts[:2] {
		if a.ErrorClass != executor.ClassUnmet {
			t.Errorf("attempt %d class = %q, want unmet", i+1, a.ErrorClass)
		}
	}
	for n, want := range map[string]string{"iter-1": "1\n", "iter-2": "2\n", "iter-3": "3\n"} {
		if got, _ := os.ReadFile(filepath.Join(dir, n)); string(got) != want {
			t.Errorf("%s = %q, want %q", n, got, want)
		}
	}
	evs := e.events(id, "fix", "task.iteration")
	if len(evs) != 2 || !strings.Contains(evs[0], `"iteration":2`) || !strings.Contains(evs[1], `"max_iterations":5`) {
		t.Errorf("iteration events = %v", evs)
	}
	notes, err := os.ReadFile(filepath.Join(e.stateDir, "runs", id, "artifacts", "fix", "notes", "checks", "attempt-2.txt"))
	if err != nil || !strings.Contains(string(notes), "iteration 2") {
		t.Errorf("notes of attempt 2 = %q, %v", notes, err)
	}
}

// Exhausted iterations fail the task with class unmet; an operator retry
// then grants one more iteration with one attempt.
func TestLoopExhaustedThenRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: fix, executor: shell, command: "true", max_iterations: 3, max_attempts: 2, checks: [{name: never, command: "false"}]}
  - {id: after, executor: shell, command: "true", depends_on: [fix]}
`)
	id, res, _ := e.runVerify(t, agentByAttempt(), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"fix": runmodel.Failed, "after": runmodel.Blocked})
	atts := e.attempts(id, "fix")
	if got := iterations(atts); !sameInts(got, []int{1, 2, 3}) || atts[2].ErrorClass != executor.ClassUnmet {
		t.Fatalf("attempts = %+v", atts)
	}

	res, err := e.verifyEngine(agentByAttempt()).Resume(context.Background(), id, engine.Decisions{Retry: []string{"fix"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := iterations(e.attempts(id, "fix")); !sameInts(got, []int{1, 2, 3, 4}) {
		t.Fatalf("iterations after retry = %v", got)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"fix": runmodel.Failed, "after": runmodel.Blocked})
}

// max_attempts applies within an iteration; a transient failure does not
// end the iteration.
func TestLoopTransientWithinIteration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 3, max_attempts: 2, checks: [{name: second, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	id, res, _ := e.runVerify(t, agentByAttempt(`{"verdict":"pass"}`, "!transient"), w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if got := iterations(e.attempts(id, "a")); !sameInts(got, []int{1, 2, 2}) {
		t.Fatalf("iterations = %v", got)
	}
}

// A fail verdict also ends an iteration; a human verdict stops the loop.
func TestLoopFailVerdictAndHuman(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 5, checks: [{name: ok, command: "true"}]}
`)
	id, res, _ := e.runVerify(t, agentByAttempt(`{"verdict":"fail"}`, `{"verdict":"human","reason":"unsure"}`), w)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.NeedsHuman})
	if got := iterations(e.attempts(id, "a")); !sameInts(got, []int{1, 2}) {
		t.Fatalf("iterations = %v", got)
	}
}

// crashInIteration runs w with a fake agent that always passes, and makes
// the store fail (the orchestrator "dies") during the first attempt of the
// given iteration.
func crashInIteration(t *testing.T, e *env, w *workflow.Workflow, iteration int) (string, engine.Executor) {
	t.Helper()
	var crashed atomic.Bool
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.Iteration == iteration && !crashed.Swap(true) {
			e.store.set(func(runmodel.Transition) bool { return true })
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err == nil {
		t.Fatal("expected an orchestration error")
	}
	e.store.set(nil)
	return id, agent
}

// A retry_safe loop task interrupted in iteration 3 continues there after a
// resume, and its loop goes on.
func TestLoopResumesAfterCrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, retry_safe: true, max_attempts: 2, max_iterations: 5, checks: [{name: fourth, command: 'test "$GOGOL_ITERATION" -ge 4'}]}
`)
	id, agent := crashInIteration(t, e, w, 3)
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := iterations(e.attempts(id, "a")); !sameInts(got, []int{1, 2, 3, 3, 4}) {
		t.Fatalf("iterations = %v", got)
	}
}

// An operator retry of an interrupted loop task grants one attempt in the
// same iteration, and no new iteration follows on its own.
func TestLoopOperatorRetryAfterCrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_iterations: 5, checks: [{name: fourth, command: 'test "$GOGOL_ITERATION" -ge 4'}]}
`)
	id, agent := crashInIteration(t, e, w, 3)
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunInterrupted {
		t.Fatalf("resume without decision: res=%+v err=%v", res, err)
	}
	res, err = e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"a"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := iterations(e.attempts(id, "a")); !sameInts(got, []int{1, 2, 3, 3}) {
		t.Fatalf("iterations = %v", got)
	}
}
