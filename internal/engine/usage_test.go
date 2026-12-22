//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// tokRunner maps token usage but no cost and can pass a model, like codex.
const tokRunner = `name: fake
custom_program: true
command: [tok, "{@resume}", "{@model}", --, "{prompt}"]
output: {format: json, text: r, session: s, usage: {input: i, output: o, cache_read: c, cache_write: w, input_includes_cache: true}}
options: {model: [--model, "{model}"], resume: [--resume, "{session}"]}
`

// tokRunnerOld is the same runner as frozen before usage existed.
const tokRunnerOld = `name: fake
custom_program: true
command: [tok, "{@resume}", "{@model}", --, "{prompt}"]
output: {format: json, text: r, session: s}
options: {model: [--model, "{model}"], resume: [--resume, "{session}"]}
`

// freezeRunner stores a resolved runner definition in every agent task's
// and review's Config, as runner.Prepare does before the snapshot.
func freezeRunner(t *testing.T, w *workflow.Workflow, def string) {
	t.Helper()
	spec, err := runner.Decode(strings.NewReader(def))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(spec)
	for _, task := range w.Tasks {
		if task.Executor != workflow.ExecutorAgent {
			continue
		}
		task.Config[runner.ConfigRunnerSpec] = string(b)
		if task.Review != nil {
			task.Review.Config[runner.ConfigRunnerSpec] = string(b)
		}
	}
}

func n64(v int64) *int64 { return &v }

// A real codex review, normalized.
func codexUsage() *executor.Usage {
	return &executor.Usage{Input: n64(14427), CacheRead: n64(64128), CacheWrite: n64(0), Output: n64(253), Reasoning: n64(0)}
}

const gptX = "token_prices: {gpt-x: {input: 1.25, cache_read: 0.125, output: 10}}"

// usageAgent passes, reports usage and no cost.
func usageAgent(u func() *executor.Usage) fakeExec {
	return func(context.Context, executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Usage: u(), Reply: `{"verdict":"pass"}`}}
	}
}

// Estimate kept apart; the completion event
// carries usage and cost_estimate_usd, never cost_usd.
func TestEstimateKeptApart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", "+gptX, `
  - {id: a, `+agentTask+`, model: gpt-x}
  - {id: nomodel, `+agentTask+`}
  - {id: noprice, `+agentTask+`, model: gpt-y}
`)
	freezeRunner(t, w, tokRunner)
	id, res, _ := e.runVerify(t, usageAgent(codexUsage), w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	a := e.attempts(id, "a")[0]
	if a.CostUSD != nil || a.CostEstimateMicros == nil || *a.CostEstimateMicros != 28580 || a.Usage == nil || *a.Usage.Input != 14427 {
		t.Fatalf("attempt: cost %v estimate %v usage %+v", a.CostUSD, a.CostEstimateMicros, a.Usage)
	}
	for _, task := range []string{"nomodel", "noprice"} {
		if a := e.attempts(id, task)[0]; a.CostEstimateMicros != nil || a.Usage == nil {
			t.Errorf("%s: estimate %v usage %+v", task, a.CostEstimateMicros, a.Usage)
		}
	}
	p := e.payload(t, id, "a", "task.succeeded")
	if _, ok := p["cost_usd"]; ok || p["cost_estimate_usd"] != 0.02858 {
		t.Fatalf("payload = %v", p)
	}
	if u, _ := p["usage"].(map[string]any); u["input"] != float64(14427) || u["cache_read"] != float64(64128) || u["output"] != float64(253) {
		t.Fatalf("usage in payload = %v", p["usage"])
	}
	if p := e.payload(t, id, "nomodel", "task.succeeded"); p["cost_estimate_usd"] != nil || p["usage"] == nil {
		t.Fatalf("nomodel payload = %v", p)
	}
}

// A reported cost always wins, and an attempt without usage (a stalled one,
// whose reply was not read) has neither usage nor an estimate.
func TestEstimateReportedAndNoReply(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", "+gptX, `
  - {id: reported, `+agentTask+`, model: gpt-x}
  - {id: stalled, `+agentTask+`, model: gpt-x}
`)
	freezeRunner(t, w, tokRunner)
	zero := 0.0
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "stalled" {
			return executor.Result{Outcome: executor.OutcomeTimeout, ErrorClass: executor.ClassStalled}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Usage: codexUsage(), CostUSD: &zero, Reply: `{"verdict":"pass"}`}}
	})
	id, _, _ := e.runVerify(t, agent, w)
	if a := e.attempts(id, "reported")[0]; a.CostUSD == nil || *a.CostUSD != 0 || a.CostEstimateMicros != nil || a.Usage == nil {
		t.Fatalf("reported: %+v", a)
	}
	if a := e.attempts(id, "stalled")[0]; a.Usage != nil || a.CostEstimateMicros != nil {
		t.Fatalf("stalled: %+v", a)
	}
	if p := e.payload(t, id, "stalled", "task.failed"); p["usage"] != nil || p["cost_estimate_usd"] != nil {
		t.Fatalf("stalled payload = %v", p)
	}
}

// A review's usage and estimate are stored with it and journaled under
// review_usage and review_cost_estimate_usd.
func TestReviewEstimate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	w := budgetWF(t, ", "+gptX, `
  - {id: a, `+agentTask+`, review: {runner: fake, prompt: r.md, model: gpt-x}}
`)
	freezeRunner(t, w, tokRunner)
	cost := 0.5
	agent := &reviewAgent{
		work: func(context.Context, executor.Request) executor.Result {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{CostUSD: &cost, Reply: pass}}
		},
		review: func(context.Context, executor.Request) executor.Result {
			return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Usage: codexUsage(), Reply: pass}}
		},
	}
	id, res, _ := runWFIn(t, e, agent, w, dir)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	a := e.attempts(id, "a")[0]
	r := a.Review
	if r == nil || r.CostUSD != nil || r.CostEstimateMicros == nil || *r.CostEstimateMicros != 28580 || r.Usage == nil || *r.Usage.CacheRead != 64128 {
		t.Fatalf("review = %+v", r)
	}
	if a.CostEstimateMicros != nil || a.CostUSD == nil || *a.CostUSD != 0.5 {
		t.Fatalf("work: cost %v estimate %v", a.CostUSD, a.CostEstimateMicros)
	}
	p := e.payload(t, id, "a", "task.succeeded")
	if p["review_cost_estimate_usd"] != 0.02858 || p["review_usage"] == nil || p["review_cost_usd"] != nil || p["cost_usd"] != 0.5 {
		t.Fatalf("payload = %v", p)
	}
}

// Estimate below the cap, Recovered accounting.
func TestEstimateNotInBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", max_spend_usd: 10, token_prices: {m: {input: 1, output: 1}}", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, model: m, max_budget_usd: 3}
`)
	freezeRunner(t, w, tokRunner)
	id, res, _ := e.runVerify(t, usageAgent(func() *executor.Usage {
		return &executor.Usage{Input: n64(400000), Output: n64(0)}
	}), w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	a := e.attempts(id, "a")[0]
	if a.CostEstimateMicros == nil || *a.CostEstimateMicros != 400000 {
		t.Fatalf("estimate = %v", a.CostEstimateMicros)
	}
	snap := *w
	b, err := engine.LoadBudget(context.Background(), e.db, id, &snap)
	if err != nil {
		t.Fatal(err)
	}
	if b.Spent() != 3 || b.AgentRuns() != 1 {
		t.Fatalf("spent %v runs %d, want the cap 3", b.Spent(), b.AgentRuns())
	}
	// The budget derived from the stored attempts equals the one derived
	// from the same attempts without their estimates and usage.
	atts := map[string][]runmodel.AttemptRecord{"a": e.attempts(id, "a")}
	stripped := map[string][]runmodel.AttemptRecord{}
	for k, list := range atts {
		for _, at := range list {
			at.CostEstimateMicros, at.Usage = nil, nil
			stripped[k] = append(stripped[k], at)
		}
	}
	with, without := engine.BudgetFrom(&snap, atts), engine.BudgetFrom(&snap, stripped)
	if with.Spent() != without.Spent() || with.Unknown() != without.Unknown() || with.AgentRuns() != without.AgentRuns() || with.Reserved() != without.Reserved() {
		t.Fatalf("with %+v without %+v", with, without)
	}
	// Without a cap the spent figure stays unknown, estimate or not.
	e2 := newEnv(t)
	w2 := budgetWF(t, ", token_prices: {m: {input: 1, output: 1}}", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, model: m}
`)
	freezeRunner(t, w2, tokRunner)
	id2, _, _ := e2.runVerify(t, usageAgent(codexUsage), w2)
	snap2 := *w2
	b2, err := engine.LoadBudget(context.Background(), e2.db, id2, &snap2)
	if err != nil || !b2.Unknown() || b2.Spent() != 0 {
		t.Fatalf("uncapped: spent %v unknown %v err %v", b2.Spent(), b2.Unknown(), err)
	}
}

// Workflow edited before resume; Frozen
// on resume. The resumed attempt is estimated with the frozen prices, and
// the stored estimate keeps its value.
func TestEstimateFrozenOnResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", "+gptX, `
  - {id: a, `+agentTask+`, model: gpt-x}
`)
	freezeRunner(t, w, tokRunner)
	calls := 0
	agent := fakeExec(func(context.Context, executor.Request) executor.Result {
		calls++
		reply := `{"verdict":"pass"}`
		if calls == 1 {
			reply = `{"verdict":"human","reason":"look"}`
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Usage: codexUsage(), Reply: reply}}
	})
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunNeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	// The operator edits the workflow file: nothing reads it on resume.
	edited := budgetWF(t, ", token_prices: {gpt-x: {input: 100, cache_read: 100, output: 100}}", `
  - {id: a, `+agentTask+`, model: gpt-x}
`)
	_ = edited
	if res, err := e.resume(t, agent, id, engine.Decisions{Retry: []string{"a"}, Reason: "again"}); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	atts := e.attempts(id, "a")
	if len(atts) != 2 {
		t.Fatalf("attempts = %d", len(atts))
	}
	for _, a := range atts {
		if a.CostEstimateMicros == nil || *a.CostEstimateMicros != 28580 {
			t.Fatalf("attempt %d estimate = %v", a.N, a.CostEstimateMicros)
		}
	}
	run, err := e.db.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var snap workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	if p := snap.TokenPrices["gpt-x"]; p.Input != 1250000 || p.Output != 10000000 {
		t.Fatalf("snapshot prices = %+v", snap.TokenPrices)
	}
}

// A continued session's cost counts reported costs only: an iteration with
// an estimate and no reported cost leaves the session's counted cost
// unknown.
func TestEstimateNotSessionCost(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", "+gptX, `
  - {id: a, `+followTask+`, model: gpt-x, max_iterations: 2, checks: [{name: t, command: 'test "$GOGOL_ITERATION" -ge 2'}]}
`)
	freezeRunner(t, w, tokRunner)
	agent := &sessionAgent{reply: func(executor.Request) executor.Result {
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Usage: codexUsage(), Reply: `{"verdict":"pass"}`}}
	}}
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if len(agent.reqs) != 2 || agent.reqs[1].Agent.ContinueSession != "s1" || agent.reqs[1].Agent.SessionCostUSD != nil {
		t.Fatalf("second request: continue %q session cost %v", agent.reqs[1].Agent.ContinueSession, agent.reqs[1].Agent.SessionCostUSD)
	}
	if a := e.attempts(id, "a")[0]; a.CostEstimateMicros == nil {
		t.Fatal("iteration 1 has no estimate")
	}
}

// Run resumed across the upgrade. A run whose runner was
// frozen without a usage mapping records unknown usage after a resume by a
// binary that maps it: what the frozen definition reads, not the built-in.
func TestFrozenRunnerWithoutUsage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := budgetWF(t, ", "+gptX, `
  - {id: a, `+agentTask+`, model: gpt-x}
`)
	freezeRunner(t, w, tokRunnerOld)
	// The real agent executor reads the reply under the frozen mapping; a
	// fake reports what that mapping gives: no usage.
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		spec, err := runner.SpecFromConfig(r.Config)
		if err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}
		}
		resp, err := runner.ParseResponse(spec.Output, []byte(`{"r":"{\"verdict\":\"pass\"}","s":"x","i":100,"o":5}`))
		if err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error()}
		}
		return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Usage: resp.Usage, Reply: resp.Text}}
	})
	id, res, _ := e.runVerify(t, agent, w)
	if res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if a := e.attempts(id, "a")[0]; a.Usage != nil || a.CostEstimateMicros != nil {
		t.Fatalf("attempt = %+v", a)
	}
}
