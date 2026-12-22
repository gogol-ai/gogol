//go:build unix

package engine_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	jrnl "github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// liveRunnerSpec is a frozen runner with live usage that names models.
func liveRunnerSpec(t testing.TB) string {
	t.Helper()
	s, err := runner.Decode(strings.NewReader(`name: fake
custom_program: true
prompt_via: stdin
command: [fake]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  live_usage: {where: {type: assistant}, id: id, model: model, input: in, output: out}
`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// liveWF parses a workflow with the live spend stop and prices that make
// one input token of model m cost one micro-USD; agent tasks named in
// metered get the runner with live usage frozen into their Config (and
// their review's), the others none (as a codex task).
func liveWF(t *testing.T, execution, tasks string, metered ...string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution:\n  max_parallel: 4\n  live_spend_stop: true\n  token_prices: {m: {input: 1, output: 0}, other: {input: 1, output: 0}}\n" + execution + "tasks:\n" + tasks))
	if err != nil {
		t.Fatal(err)
	}
	spec := liveRunnerSpec(t)
	for i := range w.Tasks {
		for _, id := range metered {
			if w.Tasks[i].ID == id {
				w.Tasks[i].Config[runner.ConfigRunnerSpec] = spec
				if r := w.Tasks[i].Review; r != nil {
					r.Config[runner.ConfigRunnerSpec] = spec
				}
			}
		}
	}
	return w
}

// spend is a usage whose estimate is v USD under liveWF's prices.
func spend(v float64) executor.LiveUsage {
	return executor.LiveUsage{Models: map[string]executor.LiveCounts{"m": {Input: int64(v*1e6 + 0.5)}}, Lines: 1}
}

// meterRun does what the agent executor does with a meter: it observes each
// usage in turn, ends the run as procrun does when the meter asks for a
// stop, and otherwise ends with res; End is called whatever the outcome.
func meterRun(r executor.Request, res executor.Result, usages ...executor.LiveUsage) executor.Result {
	last := executor.LiveUsage{}
	for _, u := range usages {
		last = u
		if r.Agent.Spend == nil {
			continue
		}
		if s := r.Agent.Spend.Observe(u); s != nil {
			res = executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassBudget, Error: s.Text(), Agent: executor.AgentResult{SpendStop: s}}
			break
		}
	}
	if r.Agent.Spend != nil {
		res.Agent.LiveMeter = r.Agent.Spend.End(last, res.Agent.CostUSD != nil)
	}
	return res
}

func okPass() executor.Result {
	return executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}
}

func (e *env) completion(id, task string, attempt int) map[string]any {
	e.t.Helper()
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, ev := range evs {
		var m map[string]any
		json.Unmarshal([]byte(ev.Payload), &m)
		if ev.TaskID == task && m["outcome"] != nil && m["attempt"] == float64(attempt) {
			return m
		}
	}
	e.t.Fatalf("no completion event of %s#%d", task, attempt)
	return nil
}

func (e *env) chainOK(id string) {
	e.t.Helper()
	es, err := e.db.ChainEntries(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	if r := jrnl.Verify(es); r.Break != nil {
		e.t.Fatalf("chain broken at %s", r.Break)
	}
}

// The budget derived from the stored attempts equals the one the run kept:
// a stop and a measured excess change neither.
func (e *env) budgetIs(id string, w *workflow.Workflow, spent float64, unknown bool, runs int) {
	e.t.Helper()
	b, err := engine.LoadBudget(context.Background(), e.db, id, w)
	if err != nil {
		e.t.Fatal(err)
	}
	if b.Spent() != spent || b.Unknown() != unknown || b.AgentRuns() != runs || b.Reserved() != 0 {
		e.t.Errorf("budget = spent %v unknown %v runs %d reserved %v, want %v %v %d", b.Spent(), b.Unknown(), b.AgentRuns(), b.Reserved(), spent, unknown, runs)
	}
}

// An attempt stopped at its cap fails with class budget, is not retried,
// blocks its dependents, and counts its cap with spent marked unknown; the
// event has the stop and the excess, the chain verifies.
func TestSpendStopAtCapInRun(t *testing.T) {
	e := newEnv(t)
	w := liveWF(t, "", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, max_attempts: 3}
  - {id: b, executor: shell, command: "true", depends_on: [a]}
`, "a")
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		return meterRun(r, okPass(), spend(1), spend(1.96), spend(2.03), spend(3))
	})
	eng := e.verifyEngine(agent)
	id := engine.NewRunID(time.Now())
	res, err := eng.Run(context.Background(), id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "b": runmodel.Blocked})
	atts := e.attempts(id, "a")
	if len(atts) != 1 || atts[0].ErrorClass != executor.ClassBudget || atts[0].Outcome != executor.OutcomeFailed || atts[0].CostUSD != nil ||
		atts[0].CostEstimateMicros != nil || atts[0].Usage != nil || !strings.Contains(atts[0].Error, "stopped by gogol") {
		t.Fatalf("attempts = %+v", atts)
	}
	ev := e.completion(id, "a", 1)
	m := runmodel.MetersOf(ev)
	if ev["error_class"] != "budget" || m.SpendStop == nil || m.SpendStop.Limit != "task" || m.SpendStop.LimitUSD != 2 || m.SpendStop.EstimateUSD != 2.03 ||
		m.SpendStop.SpentUSD != nil || m.LiveMeter == nil || m.LiveMeter.ExcessUSD != 0.03 {
		t.Fatalf("event = %v", ev)
	}
	if eng.MetersMade() != 1 {
		t.Errorf("meters made = %d", eng.MetersMade())
	}
	e.budgetIs(id, w, 2, true, 1)
	e.chainOK(id)
}

// A run without the switch never creates a meter.
func TestNoMeterWithoutSwitch(t *testing.T) {
	e := newEnv(t)
	w := liveWF(t, "", "  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2}\n", "a")
	w.LiveSpendStop = false
	var spends atomic.Int32
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.Agent.Spend != nil {
			spends.Add(1)
		}
		return meterRun(r, okPass(), spend(5))
	})
	eng := e.verifyEngine(agent)
	id := engine.NewRunID(time.Now())
	if res, err := eng.Run(context.Background(), id, w, t.TempDir()); err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if eng.MetersMade() != 0 || spends.Load() != 0 {
		t.Errorf("meters %d, requests with a meter %d", eng.MetersMade(), spends.Load())
	}
	if m := runmodel.MetersOf(e.completion(id, "a", 1)); m.Any() {
		t.Errorf("event has live spend fields: %+v", m)
	}
}

// The spec's overshoot: limit 10, A and B capped at 5 run together; A is
// stopped at its cap at 8, and B, at 3, is stopped by its next line once A
// has ended (5 + 3 + 3 > 10): exactly the attempt whose line crossed.
func TestOvershootStopsTheCrossingAttempt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := liveWF(t, "  max_spend_usd: 10\n", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
  - {id: b, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
`, "a", "b")
	bAt3 := make(chan struct{})
	var id string
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" {
			<-bAt3
			return meterRun(r, okPass(), spend(4), spend(8))
		}
		if s := r.Agent.Spend.Observe(spend(3)); s != nil {
			t.Errorf("b stopped at 3 before a ended: %+v", s)
		}
		close(bAt3)
		// Wait until the coordinator has ended a: its figure is then gone
		// from what runs, and b's own 3 is all that is left there. Asking
		// the meter again changes nothing.
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(5 * time.Millisecond) {
			if s := r.Agent.Spend.Observe(spend(3)); s != nil && s.RunningMicros == 3e6 {
				break
			}
			if time.Now().After(deadline) {
				t.Error("a's end never reached b's meter")
				break
			}
		}
		return meterRun(r, okPass(), spend(3), spend(3.01))
	})
	id = engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	a, b := runmodel.MetersOf(e.completion(id, "a", 1)), runmodel.MetersOf(e.completion(id, "b", 1))
	if a.SpendStop == nil || a.SpendStop.Limit != "task" || a.LiveMeter == nil || a.LiveMeter.ExcessUSD != 3 {
		t.Fatalf("a = %+v %+v", a.SpendStop, a.LiveMeter)
	}
	if b.SpendStop == nil || b.SpendStop.Limit != "run" || *b.SpendStop.SpentUSD != 5 || *b.SpendStop.ExcessUSD != 3 || *b.SpendStop.RunningUSD != 3 {
		t.Fatalf("b = %+v", b.SpendStop)
	}
	if b.LiveMeter != nil {
		t.Errorf("b below its cap has an excess: %+v", b.LiveMeter)
	}
	e.budgetIs(id, w, 10, true, 2)
	e.chainOK(id)
}

// "No start after a measured overshoot": refused after an overshoot, an
// unmetered task too, refused again after a plain resume, started after a
// resume with a higher limit.
func TestNoStartAfterOvershoot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := liveWF(t, "  max_spend_usd: 10\n", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
  - {id: b, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, depends_on: [s]}
  - {id: c, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, depends_on: [s]}
  - {id: s, executor: shell, command: "true", depends_on: [a], trigger_rule: all_done}
`, "a", "b")
	cost := 1.0
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" {
			// Ends on its own, without a reported cost, at 12.
			return meterRun(r, okPass(), spend(4), spend(12))
		}
		res := okPass()
		res.Agent.CostUSD = &cost
		return meterRun(r, res, spend(1))
	})
	id := engine.NewRunID(time.Now())
	res, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir())
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	// a was stopped at its cap at 12: 7 above it.
	if m := runmodel.MetersOf(e.completion(id, "a", 1)); m.LiveMeter == nil || m.LiveMeter.ExcessUSD != 7 {
		t.Fatalf("a = %+v", m)
	}
	for _, task := range []string{"b", "c"} {
		r := e.refusalOf(id, task)
		if r == nil || r.Kind != runmodel.RefusedSpend || r.SpentUSD != 5 || r.ExcessUSD != 7 || r.NeededUSD != 2 ||
			!strings.Contains(r.String(), "7.00 measured above the caps") {
			t.Fatalf("%s: refusal = %+v", task, r)
		}
	}
	e.budgetIs(id, w, 5, true, 1)

	// A plain resume keeps the excess: refused again.
	res, err = e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"b"}})
	if err != nil || res.Status != runmodel.RunFailed {
		t.Fatalf("plain resume: %+v, %v", res, err)
	}
	if r := e.refusalOf(id, "b"); r == nil || r.ExcessUSD != 7 {
		t.Fatalf("after a plain resume: %+v", r)
	}
	if len(e.attempts(id, "b")) != 0 {
		t.Fatal("b started")
	}
	// With a limit that covers it (5 + 7 + 2 <= 14), b starts.
	res, err = e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{MaxSpendUSD: f64(14), Retry: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"b": runmodel.Succeeded})
	if atts := e.attempts(id, "b"); len(atts) != 1 || atts[0].CostUSD == nil {
		t.Fatalf("b = %+v", atts)
	}
	e.budgetIs(id, w, 6, true, 2)
	e.chainOK(id)
}

// "The check before a start rests on recorded figures only": C starts while
// A is being stopped, checked with A's reservation; D, due after A ended,
// is checked with A's excess.
func TestStartWhileAnotherIsStopped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := liveWF(t, "  max_spend_usd: 10\n", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 4}
  - {id: b, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2}
  - {id: c, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, depends_on: [b]}
  - {id: d, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, depends_on: [a, c], trigger_rule: all_done}
`, "a", "b", "c", "d")
	w.MaxParallel = 2
	aStopped, cStarted := make(chan struct{}), make(chan struct{})
	cost := 1.0
	var once sync.Once
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		switch r.TaskID {
		case "a":
			// The stop is decided at 9, then the program takes its time to end.
			s := r.Agent.Spend.Observe(spend(9))
			if s == nil {
				t.Error("a not stopped")
			}
			once.Do(func() { close(aStopped) })
			<-cStarted
			return executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassBudget, Agent: executor.AgentResult{LiveMeter: r.Agent.Spend.End(spend(9), false), SpendStop: s}, Error: s.Text()}
		case "b":
			<-aStopped
		case "c":
			// Started while a is being stopped; it prints no usage, since
			// a's live figure of 9 still counts for the running attempts.
			close(cStarted)
			res := okPass()
			res.Agent.CostUSD = &cost
			return meterRun(r, res)
		}
		res := okPass()
		res.Agent.CostUSD = &cost
		return meterRun(r, res, spend(0.5))
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// C: spent 1 + A's reservation 4 + 2 <= 10, without A's excess.
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.Failed, "b": runmodel.Succeeded, "c": runmodel.Succeeded, "d": runmodel.Failed})
	// D: spent 1 + 1 + 4 + excess 5 + 2 > 10.
	if r := e.refusalOf(id, "d"); r == nil || r.ExcessUSD != 5 || r.SpentUSD != 6 {
		t.Fatalf("d = %+v", r)
	}
}

// Excess is recorded however the run ended (timeout, cancellation) above
// the cap, none below it or with a reported cost; the meter's notes go
// into the event whatever the outcome; a fully priced run adds nothing.
func TestMeterNotesAndExcessInEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := liveWF(t, "", `
  - {id: timeout, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
  - {id: below, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
  - {id: reported, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
  - {id: unpriced, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
  - {id: priced, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 5}
`, "timeout", "below", "reported", "unpriced", "priced")
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		switch r.TaskID {
		case "timeout":
			// A run whose figure passed its cap between two lines of the
			// meter's decisions cannot be shown; the end's excess is what
			// counts: End is given the final usage.
			res := executor.Result{Outcome: executor.OutcomeTimeout}
			res.Agent.LiveMeter = r.Agent.Spend.End(spend(6.20), false)
			return res
		case "below":
			return meterRun(r, executor.Result{Outcome: executor.OutcomeCancelled}, spend(3.10))
		case "reported":
			c := 5.10
			res := okPass()
			res.Agent.CostUSD = &c
			res.Agent.LiveMeter = r.Agent.Spend.End(spend(5.40), true)
			return res
		case "unpriced":
			u := executor.LiveUsage{Models: map[string]executor.LiveCounts{"m-other": {Input: 9e6}}, Lines: 3, Discarded: 100, Unreadable: 3, ModelConflict: true}
			return meterRun(r, okPass(), u)
		}
		return meterRun(r, okPass(), spend(1))
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if m := runmodel.MetersOf(e.completion(id, "timeout", 1)); m.LiveMeter == nil || m.LiveMeter.ExcessUSD != 1.2 || m.SpendStop != nil {
		t.Errorf("timeout: %+v", m.LiveMeter)
	}
	for _, task := range []string{"below", "reported", "priced"} {
		if m := runmodel.MetersOf(e.completion(id, task, 1)); m.Any() {
			t.Errorf("%s: %+v", task, m.LiveMeter)
		}
	}
	m := runmodel.MetersOf(e.completion(id, "unpriced", 1))
	if m.LiveMeter == nil || strings.Join(m.LiveMeter.UnpricedModels, ",") != "m-other" || m.LiveMeter.DiscardedUsageLines != 100 ||
		m.LiveMeter.UnreadableStreamLines != 3 || !m.LiveMeter.ModelConflict || m.LiveMeter.ExcessUSD != 0 {
		t.Errorf("unpriced: %+v", m.LiveMeter)
	}
	if e.states(id)["unpriced"] != runmodel.Succeeded {
		t.Error("the notes changed the outcome")
	}
}

// A reviewer stopped for its spending puts the task in NeedsHuman, with
// the stop as its reason, and counts the review's cap.
func TestStoppedReviewer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := gitRepo(t, map[string]string{"a.go": "package a\n"})
	w := liveWF(t, "", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, review: {runner: fake, prompt: r.md, max_budget_usd: 0.5}}
`, "a")
	cost := 1.0
	agent := &reviewAgent{
		work: func(_ context.Context, r executor.Request) executor.Result {
			res := okPass()
			res.Agent.CostUSD = &cost
			return meterRun(r, res, spend(0.9))
		},
		review: func(_ context.Context, r executor.Request) executor.Result {
			if r.Agent.Spend == nil {
				t.Error("review not metered")
				return okPass()
			}
			return meterRun(r, executor.Result{Outcome: executor.OutcomeSucceeded, Agent: executor.AgentResult{Reply: pass}}, spend(0.3), spend(0.52))
		},
	}
	id, res, _ := runWFIn(t, e, agent, w, dir)
	if e.states(id)["a"] != runmodel.NeedsHuman {
		t.Fatalf("res = %+v", res)
	}
	e.wantStates(id, map[string]runmodel.TaskState{"a": runmodel.NeedsHuman})
	atts := e.attempts(id, "a")
	if len(atts) != 1 || atts[0].Review == nil || atts[0].Review.ErrorClass != executor.ClassBudget ||
		!strings.Contains(atts[0].Error, "estimate 0.52 passed its max_budget_usd 0.50") {
		t.Fatalf("attempt = %+v review %+v", atts, atts[0].Review)
	}
	m := runmodel.MetersOf(e.completion(id, "a", 1))
	if m.ReviewSpendStop == nil || m.ReviewSpendStop.EstimateUSD != 0.52 || m.ReviewLiveMeter == nil || m.ReviewLiveMeter.ExcessUSD != 0.02 {
		t.Fatalf("event = %+v %+v", m.ReviewSpendStop, m.ReviewLiveMeter)
	}
	e.budgetIs(id, w, 1.5, true, 2)
	e.chainOK(id)
}

// Recovery: a run killed during a metered attempt reconciles it as unknown
// with its cap counted and no spend stop or excess; the excess recorded for
// an earlier attempt is restored after resume; the next attempt is metered
// from zero.
func TestLiveSpendRecovery(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := liveWF(t, "  max_spend_usd: 20\n", `
  - {id: a, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2}
  - {id: b, executor: agent, runner: fake, prompt: p.md, max_budget_usd: 2, depends_on: [a], trigger_rule: all_done}
`, "a", "b")
	var bRuns atomic.Int32
	var bFirst atomic.Pointer[executor.SpendStop]
	agent := fakeExec(func(_ context.Context, r executor.Request) executor.Result {
		if r.TaskID == "a" {
			return meterRun(r, okPass(), spend(3)) // stopped at 3: 1.00 over
		}
		if bRuns.Add(1) == 1 {
			// The orchestrator dies while b runs above its cap.
			r.Agent.Spend.Observe(spend(2.5))
			e.store.set(func(runmodel.Transition) bool { return true })
			return okPass()
		}
		// Metered from zero: 1.9 alone is below the cap and the limit
		// (spent 2 + 2 + excess 1 + 1.9 <= 20).
		s := r.Agent.Spend.Observe(spend(1.9))
		bFirst.Store(s)
		res := okPass()
		res.Agent.LiveMeter = r.Agent.Spend.End(spend(1.9), false)
		return res
	})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(agent).Run(context.Background(), id, w, t.TempDir()); err == nil {
		t.Fatal("expected the orchestrator to fail")
	}
	e.store.set(nil)
	res, err := e.verifyEngine(agent).Resume(context.Background(), id, engine.Decisions{Retry: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	atts := e.attempts(id, "b")
	if len(atts) != 2 || atts[0].Outcome != executor.OutcomeUnknown || res.Status != runmodel.RunFailed && e.states(id)["b"] != runmodel.Succeeded {
		t.Fatalf("res %+v, b = %+v", res, atts)
	}
	if m := runmodel.MetersOf(e.completion(id, "b", 1)); m.Any() {
		t.Errorf("interrupted attempt has a meter record: %+v", m)
	}
	if bFirst.Load() != nil {
		t.Errorf("resumed attempt stopped: %+v", bFirst.Load())
	}
	// a's excess is still the run's: 1.00.
	evs, _ := e.db.Events(context.Background(), id)
	total := 0.0
	for _, m := range runmodel.CompletionMeters(evs) {
		if m.LiveMeter != nil {
			total += m.LiveMeter.ExcessUSD
		}
	}
	if total != 1 {
		t.Errorf("recorded excess = %v", total)
	}
	e.budgetIs(id, w, 6, true, 3)
}
