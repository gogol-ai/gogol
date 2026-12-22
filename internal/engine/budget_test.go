//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// budgetWF parses a workflow with the given execution settings. Agent tasks
// have a cap of 2 unless they say otherwise.
func budgetWF(t *testing.T, execution, tasks string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution: {max_parallel: 4" + execution + "}\ntasks:\n" + tasks))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

const capped = "executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2"

// costing is a fake agent that passes and reports the given cost, or none
// for a negative one.
func costing(cost float64) fakeExec {
	return func(_ context.Context, r executor.Request) executor.Result {
		res := executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
		if cost >= 0 {
			res.Agent.CostUSD = &cost
		}
		return res
	}
}

func (e *env) refusalOf(runID, task string) *runmodel.Refusal {
	e.t.Helper()
	recs, err := e.db.TaskRuns(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.TaskID == task {
			return r.Refusal
		}
	}
	e.t.Fatalf("no task %s", task)
	return nil
}

// A refused attempt fails its task with class budget and no attempt, blocks
// its dependents, and leaves independent shell tasks alone.
func TestBudgetRefusesFirstAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 3", `
  - {id: a, `+capped+`}
  - {id: b, `+capped+`, depends_on: [a]}
  - {id: after-b, executor: shell, command: "true", depends_on: [b]}
  - {id: shell, executor: shell, command: "true"}
`)
	id, res, _ := e.runVerify(t, costing(1.9), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Failed, "after-b": runmodel.Blocked, "shell": runmodel.Succeeded})
	if n := len(e.attempts(id, "b")); n != 0 {
		t.Errorf("b started %d attempts", n)
	}
	r := e.refusalOf(id, "b")
	if r == nil || r.Kind != runmodel.RefusedSpend || r.LimitUSD != 3 || r.SpentUSD != 1.9 || r.ReservedUSD != 0 || r.NeededUSD != 2 {
		t.Errorf("refusal = %+v", r)
	}
	if e.refusalOf(id, "a") != nil {
		t.Error("a has a refusal")
	}
	evs := e.events(id, "b", "task.failed")
	if len(evs) != 1 || !strings.Contains(evs[0], `"error_class":"budget"`) || !strings.Contains(evs[0], `"refusal"`) {
		t.Errorf("events = %v", evs)
	}
}

// A loop stops when the next iteration does not fit: spent is the reported
// cost of finished attempts.
func TestBudgetRefusesLoopIteration(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 5", `
  - {id: a, `+capped+`, max_iterations: 10, checks: [{name: never, command: "false"}]}
`)
	id, res, _ := e.runVerify(t, costing(1), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	// 0+2, 1+2, 2+2, 3+2 fit 5; 4+2 does not.
	if n := len(e.attempts(id, "a")); n != 4 {
		t.Fatalf("attempts = %d, want 4", n)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed})
	if r := e.refusalOf(id, "a"); r == nil || r.SpentUSD != 4 || r.NeededUSD != 2 || r.LimitUSD != 5 {
		t.Errorf("refusal = %+v", r)
	}
	// The same loop under max_attempts: a retry is refused the same way.
	e2 := newEnv(t)
	w = budgetWF(t, ", max_spend_usd: 3", `
  - {id: a, `+capped+`, max_attempts: 5, retry_delay: 1ms}
`)
	flaky := fakeExec(func(context.Context, executor.Request) executor.Result {
		c := 1.0
		return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassTransient, Agent: executor.AgentResult{CostUSD: &c}}
	})
	id, res, _ = e2.runVerify(t, flaky, w)
	if res.Status != runmodel.RunFailed || len(e2.attempts(id, "a")) != 2 || e2.refusalOf(id, "a") == nil {
		t.Fatalf("retry: res = %+v, attempts = %d", res, len(e2.attempts(id, "a")))
	}
}

// An unknown cost counts as the cap, so the budget runs out sooner.
func TestBudgetUnknownCostCountsAsCap(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 5", `
  - {id: a, `+capped+`, max_iterations: 10, checks: [{name: never, command: "false"}]}
`)
	id, _, _ := e.runVerify(t, costing(-1), w)
	// 0+2, 2+2 fit; 4+2 does not.
	if n := len(e.attempts(id, "a")); n != 2 {
		t.Fatalf("attempts = %d, want 2", n)
	}
	if r := e.refusalOf(id, "a"); r == nil || r.SpentUSD != 4 {
		t.Errorf("refusal = %+v", r)
	}
}

// Tasks that run at once reserve their caps: the one that does not fit
// alongside the running one is refused, whatever the first will cost.
func TestBudgetParallelReservations(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 3", `
  - {id: a, `+capped+`}
  - {id: b, `+capped+`}
`)
	// Both are ready in one scheduling pass: a starts and reserves its cap
	// before b is looked at, and only a result can release it.
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	})
	id, _, _ := e.runVerify(t, agent, w)
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Failed})
	if r := e.refusalOf(id, "b"); r == nil || r.ReservedUSD != 2 || r.SpentUSD != 0 || r.NeededUSD != 2 {
		t.Errorf("refusal = %+v", r)
	}
}

// The agent run limit counts every agent attempt; shell tasks do not count.
func TestBudgetAgentRunLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_agent_runs: 2", `
  - {id: s1, executor: shell, command: "true"}
  - {id: s2, executor: shell, command: "true", depends_on: [s1]}
  - {id: s3, executor: shell, command: "true", depends_on: [s2]}
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_iterations: 10, checks: [{name: never, command: "false"}]}
  - {id: b, executor: agent, runner: fake, prompt: p.md, depends_on: [s3]}
`)
	id, res, _ := e.runVerify(t, costing(-1), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	// a took the two runs (iterations 1 and 2); b's first attempt or a's
	// third is refused, depending on who asked first: together they started 2.
	total := len(e.attempts(id, "a")) + len(e.attempts(id, "b"))
	if total != 2 {
		t.Fatalf("agent attempts = %d, want 2", total)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"s1": runmodel.Succeeded, "s2": runmodel.Succeeded, "s3": runmodel.Succeeded, "a": runmodel.Failed})
	if r := e.refusalOf(id, "a"); r == nil || r.Kind != runmodel.RefusedAgentRuns || r.Limit != 2 || r.Used != 2 {
		t.Errorf("refusal = %+v", r)
	}
	if got := e.refusalOf(id, "a").String(); !strings.Contains(got, "2 of 2 agent runs") {
		t.Errorf("text = %q", got)
	}
}

// A retry_safe attempt interrupted by a crash counts at its cap: the
// automatic retry after the resume is refused when that leaves no room.
func TestBudgetRecoveryRefusesAutomaticRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 3", `
  - {id: a, `+capped+`, retry_safe: true, max_attempts: 2}
  - {id: after, executor: shell, command: "true", depends_on: [a]}
`)
	var crashed atomic.Bool
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		if !crashed.Swap(true) {
			e.store.set(func(runmodel.Transition) bool { return true })
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err == nil {
		t.Fatal("expected an orchestration error")
	}
	e.store.set(nil)
	res, err := e.verifyEngine(costing(0.1)).Resume(context.Background(), id, engine.Decisions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "after": runmodel.Blocked})
	if n := len(e.attempts(id, "a")); n != 1 {
		t.Errorf("attempts = %d, want the interrupted one only", n)
	}
	if r := e.refusalOf(id, "a"); r == nil || r.SpentUSD != 2 || r.NeededUSD != 2 {
		t.Errorf("refusal = %+v", r)
	}
	// With room (limit 4), the same recovery retries.
	e2 := newEnv(t)
	w2 := budgetWF(t, ", max_spend_usd: 4", `
  - {id: a, `+capped+`, retry_safe: true, max_attempts: 2}
`)
	crashed.Store(false)
	agent2 := fakeExec(func(context.Context, executor.Request) executor.Result {
		if !crashed.Swap(true) {
			e2.store.set(func(runmodel.Transition) bool { return true })
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	})
	id2 := engine.NewRunID(time.Now())
	if _, err := e2.verifyEngine(agent2).Run(context.Background(), id2, w2, t.TempDir()); err == nil {
		t.Fatal("expected an orchestration error")
	}
	e2.store.set(nil)
	res, err = e2.verifyEngine(costing(0.1)).Resume(context.Background(), id2, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

// The budget of a resumed run is what its stored attempts say.
func TestBudgetRebuiltOnResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 5", `
  - {id: a, `+capped+`, max_iterations: 10, checks: [{name: never, command: "false"}]}
`)
	id, _, _ := e.runVerify(t, costing(1), w)
	run, _ := e.db.GetRun(context.Background(), id)
	var snap workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	b, err := engine.LoadBudget(context.Background(), e.db, id, &snap)
	if err != nil {
		t.Fatal(err)
	}
	if b.Spent() != 4 || b.Reserved() != 0 || b.AgentRuns() != 4 || b.Unknown() {
		t.Errorf("budget = spent %v reserved %v runs %d", b.Spent(), b.Reserved(), b.AgentRuns())
	}
}

func f64(v float64) *float64 { return &v }

func (e *env) runStatus(runID string) runmodel.RunStatus {
	e.t.Helper()
	r, err := e.db.GetRun(context.Background(), runID)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Status
}

// Raising the limit and retrying a refused task runs it; the new limit is
// stored, journaled, and the refusal is gone.
func TestResumeRaisesLimitAndRetries(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 3", `
  - {id: a, `+capped+`}
  - {id: b, `+capped+`, depends_on: [a]}
  - {id: after, executor: shell, command: "true", depends_on: [b]}
`)
	id, res, _ := e.runVerify(t, costing(1.9), w)
	if res.Status != runmodel.RunFailed || e.refusalOf(id, "b") == nil {
		t.Fatalf("res = %+v", res)
	}
	// A raised limit alone does not run a refused task: the run stays failed.
	if _, err := e.verifyEngine(costing(1.9)).Resume(context.Background(), id, engine.Decisions{MaxSpendUSD: f64(40)}); err == nil {
		t.Fatal("resume of a failed run without --retry should be refused")
	}
	if r, _ := e.db.GetRun(context.Background(), id); r.MaxSpendUSD != nil {
		t.Errorf("limit stored by a refused resume: %v", *r.MaxSpendUSD)
	}
	res, err := e.verifyEngine(costing(1.9)).Resume(context.Background(), id, engine.Decisions{MaxSpendUSD: f64(40), Retry: []string{"b"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"b": runmodel.Succeeded, "after": runmodel.Succeeded})
	if e.refusalOf(id, "b") != nil {
		t.Error("refusal kept after the retry")
	}
	r, _ := e.db.GetRun(context.Background(), id)
	if r.MaxSpendUSD == nil || *r.MaxSpendUSD != 40 || r.MaxAgentRuns != nil {
		t.Errorf("run limits = %v, %v", r.MaxSpendUSD, r.MaxAgentRuns)
	}
	evs := e.events(id, "", "run.limits")
	if len(evs) != 1 || !strings.Contains(evs[0], `"max_spend_usd":{"new":40,"old":3}`) {
		t.Errorf("run.limits events = %v", evs)
	}
}

// A limit below what the run has used is refused, and nothing changes.
func TestResumeLimitBelowSpendRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 3, max_agent_runs: 5", `
  - {id: a, `+capped+`}
  - {id: b, `+capped+`, depends_on: [a]}
`)
	id, _, _ := e.runVerify(t, costing(1.9), w)
	before, _ := e.db.TaskRuns(context.Background(), id)
	evsBefore, _ := e.db.Events(context.Background(), id)
	for name, d := range map[string]engine.Decisions{
		"spend":      {MaxSpendUSD: f64(1.8), Retry: []string{"b"}},
		"agent runs": {MaxAgentRuns: new(int), Retry: []string{"b"}},
		"zero spend": {MaxSpendUSD: f64(0), Retry: []string{"b"}},
	} {
		_, err := e.verifyEngine(costing(1.9)).Resume(context.Background(), id, d)
		if !errors.Is(err, engine.ErrBadDecision) || !strings.Contains(err.Error(), "--max-") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	after, _ := e.db.TaskRuns(context.Background(), id)
	evsAfter, _ := e.db.Events(context.Background(), id)
	if len(evsAfter) != len(evsBefore) || len(after) != len(before) || after[1].State != runmodel.Failed || after[1].Refusal == nil {
		t.Errorf("state changed: %+v, %d -> %d events", after, len(evsBefore), len(evsAfter))
	}
	if r, _ := e.db.GetRun(context.Background(), id); r.MaxSpendUSD != nil || r.MaxAgentRuns != nil || r.Status != runmodel.RunFailed {
		t.Errorf("run = %+v", r)
	}
}

// Limits set on one resume hold on the next one, which gives none.
func TestResumeLimitsPersist(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 5", `
  - {id: a, `+capped+`, max_iterations: 10, checks: [{name: never, command: "false"}]}
`)
	id, _, _ := e.runVerify(t, costing(1), w)
	if n := len(e.attempts(id, "a")); n != 4 {
		t.Fatalf("attempts = %d", n)
	}
	agent := costing(1)
	retry := engine.Decisions{Retry: []string{"a"}}
	// spent 4 + 2 <= 7: one more attempt, which fails its check.
	retry.MaxSpendUSD = f64(7)
	if _, err := e.verifyEngine(agent).Resume(context.Background(), id, retry); err != nil {
		t.Fatal(err)
	}
	if n := len(e.attempts(id, "a")); n != 5 {
		t.Fatalf("attempts = %d, want 5", n)
	}
	// No flag: the stored 7 applies. 5 + 2 <= 7: one more.
	retry.MaxSpendUSD = nil
	if _, err := e.verifyEngine(agent).Resume(context.Background(), id, retry); err != nil {
		t.Fatal(err)
	}
	if n := len(e.attempts(id, "a")); n != 6 {
		t.Fatalf("attempts = %d, want 6", n)
	}
	// 6 + 2 > 7: refused again, with limit 7.
	if _, err := e.verifyEngine(agent).Resume(context.Background(), id, retry); err != nil {
		t.Fatal(err)
	}
	if n := len(e.attempts(id, "a")); n != 6 {
		t.Fatalf("attempts = %d, want 6", n)
	}
	if r := e.refusalOf(id, "a"); r == nil || r.LimitUSD != 7 || r.SpentUSD != 6 {
		t.Errorf("refusal = %+v", r)
	}
}

// The agent run limit is raised the same way.
func TestResumeRaisesAgentRuns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_agent_runs: 1", `
  - {id: a, executor: agent, runner: fake, prompt: p.md}
  - {id: b, executor: agent, runner: fake, prompt: p.md, depends_on: [a]}
`)
	id, res, _ := e.runVerify(t, costing(-1), w)
	if res.Status != runmodel.RunFailed || e.refusalOf(id, "b") == nil || e.refusalOf(id, "b").Kind != runmodel.RefusedAgentRuns {
		t.Fatalf("res = %+v, refusal = %+v", res, e.refusalOf(id, "b"))
	}
	three := 3
	res, err := e.verifyEngine(costing(-1)).Resume(context.Background(), id, engine.Decisions{MaxAgentRuns: &three, Retry: []string{"b"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

// A reported cost too large to count in micro-USD (a broken runner, or a
// stray figure in its reply) is the largest amount, never a wrapped or
// negative one: the next agent attempt is refused, at any limit.
func TestBudgetCostTooLarge(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{"3", "92233720368547"} {
		e := newEnv(t)
		w := budgetWF(t, ", max_spend_usd: "+limit, `
  - {id: a, `+capped+`}
  - {id: b, `+capped+`, depends_on: [a]}
`)
		id, res, _ := e.runVerify(t, costing(1e20), w)
		if res.Status != runmodel.RunFailed {
			t.Fatalf("limit %s: res = %+v", limit, res)
		}
		e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Succeeded, "b": runmodel.Failed})
		if n := len(e.attempts(id, "b")); n != 0 {
			t.Errorf("limit %s: b started %d attempts", limit, n)
		}
		if r := e.refusalOf(id, "b"); r == nil || r.Kind != runmodel.RefusedSpend || r.SpentUSD <= 0 {
			t.Errorf("limit %s: refusal = %+v", limit, r)
		}
	}
}
