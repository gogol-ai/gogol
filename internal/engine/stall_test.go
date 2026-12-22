//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// stalled is what the agent executor returns for a stalled attempt.
func stalled(req executor.Request) executor.Result {
	return executor.Result{Outcome: executor.OutcomeTimeout, ErrorClass: executor.ClassStalled,
		Error:        "no output for 10s; stopped as stalled (stall_timeout 10s)",
		StallTimeout: req.Agent.StallTimeout, Silence: req.Agent.StallTimeout}
}

// A stalled first attempt is retried after retry_delay; the task succeeds
// on its second, and the budget counts the stalled one at its cap.
func TestStalledAttemptIsRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 10", `
  - {id: a, `+capped+`, max_attempts: 2, retry_delay: 1ms, timeout: 1h, stall_timeout: 10s}
`)
	var calls atomic.Int32
	var got atomic.Int64
	agent := fakeExec(func(_ context.Context, req executor.Request) executor.Result {
		got.Store(int64(req.Agent.StallTimeout))
		if calls.Add(1) == 1 {
			return stalled(req)
		}
		c := 0.5
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{CostUSD: &c, Reply: `{"verdict":"pass"}`}}
	})
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if time.Duration(got.Load()) != 10*time.Second {
		t.Errorf("request stall_timeout = %s", time.Duration(got.Load()))
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[0].Outcome != executor.OutcomeTimeout || atts[0].ErrorClass != executor.ClassStalled ||
		atts[1].Outcome != executor.OutcomeSucceeded {
		t.Fatalf("attempts = %+v", atts)
	}
	if atts[1].Iteration > 1 {
		t.Errorf("retry started a new iteration: %+v", atts[1])
	}
	evs := e.events(id, "a", "task.retry_waiting")
	if len(evs) != 1 || !strings.Contains(evs[0], `"error_class":"stalled"`) || !strings.Contains(evs[0], `"stall_timeout":10`) || !strings.Contains(evs[0], `"silence":10`) {
		t.Errorf("events = %v", evs)
	}
	run, _ := e.db.GetRun(context.Background(), id)
	var snap workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Tasks[0].StallTimeout != 10*time.Second {
		t.Errorf("snapshot stall_timeout = %s", snap.Tasks[0].StallTimeout)
	}
	b, err := engine.LoadBudget(context.Background(), e.db, id, &snap)
	if err != nil {
		t.Fatal(err)
	}
	// The stalled attempt reported no cost: its cap of 2 counts.
	if b.Spent() != 2.5 || b.AgentRuns() != 2 || !b.Unknown() {
		t.Errorf("budget = spent %v runs %d unknown %v", b.Spent(), b.AgentRuns(), b.Unknown())
	}
}

// A task that stalls in every attempt fails with class stalled.
func TestStalledUntilAttemptsRunOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_attempts: 2, retry_delay: 1ms, timeout: 1h, stall_timeout: 10s}
`)
	id, res, _ := e.runVerify(t, fakeExec(func(_ context.Context, req executor.Request) executor.Result { return stalled(req) }), w)
	if res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v", res)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 || atts[1].ErrorClass != executor.ClassStalled {
		t.Fatalf("attempts = %+v", atts)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed})
}

// A stall noticed while the run is being cancelled does not wait for a
// retry: the task is cancelled. A finalizer with attempts left retries.
func TestStallDuringCancellation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := parseWF(t, `
  - {id: a, `+agentTask+`, max_attempts: 3, retry_delay: 1ms, timeout: 1h, stall_timeout: 10s}
  - {id: fin, `+agentTask+`, always_run: true, depends_on: [a], max_attempts: 2, retry_delay: 1ms, timeout: 1h, stall_timeout: 10s}
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var finCalls atomic.Int32
	agent := fakeExec(func(_ context.Context, req executor.Request) executor.Result {
		if req.TaskID == "a" {
			cancel()
			return stalled(req)
		}
		if finCalls.Add(1) == 1 {
			return stalled(req)
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: `{"verdict":"pass"}`}}
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(ctx, id, w, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Cancelled, "fin": runmodel.Succeeded})
	if n := len(e.attempts(id, "a")); n != 1 {
		t.Errorf("a: %d attempts", n)
	}
	if n := len(e.attempts(id, "fin")); n != 2 {
		t.Errorf("fin: %d attempts", n)
	}
}
