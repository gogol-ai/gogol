package engine

import (
	"math"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

func budgetWF(t *testing.T, y string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution: {max_parallel: 4}\ntasks:\n" + y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func done(cost *float64) runmodel.AttemptRecord {
	return runmodel.AttemptRecord{Outcome: executor.OutcomeSucceeded, CostUSD: cost}
}

func usd(v float64) *float64 { return &v }

func TestBudgetFrom(t *testing.T) {
	t.Parallel()
	w := budgetWF(t, `
  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 2}
  - {id: b, executor: agent, runner: r, prompt: p.md, max_budget_usd: 3}
  - {id: sh, executor: shell, command: x}
`)
	b := BudgetFrom(w, map[string][]runmodel.AttemptRecord{
		"a": {
			done(usd(0.5)),                     // known
			done(nil),                          // unknown: counts as the cap, 2
			done(usd(2.3)),                     // overshoot: counts as reported
			{Outcome: executor.OutcomeUnknown}, // interrupted: counts as the cap, 2
			{},                                 // running: reserved at the cap, 2
		},
		"b":  {done(usd(0.1)), done(usd(0.2))},
		"sh": {done(usd(99)), {}}, // shell tasks are not counted
	})
	if got := b.Spent(); math.Abs(got-(0.5+2+2.3+2+0.1+0.2)) > 1e-9 {
		t.Errorf("spent = %v", got)
	}
	if b.Reserved() != 2 || b.AgentRuns() != 7 || !b.Unknown() {
		t.Errorf("reserved = %v, runs = %d, unknown = %v", b.Reserved(), b.AgentRuns(), b.Unknown())
	}
	if b := BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": {done(usd(1))}}); b.Unknown() || b.Spent() != 1 {
		t.Errorf("known cost only: %+v", b)
	}
}

func TestBudgetKeepsCentsExact(t *testing.T) {
	t.Parallel()
	// 0.1 + 0.2 != 0.3 in floats; in micro-USD it is.
	w := budgetWF(t, "  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 0.1}\n")
	b := BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": {done(usd(0.1)), done(usd(0.2))}})
	task, _ := w.Task("a")
	if r := budgetFits(BudgetLimits{SpendUSD: 0.4}, b, task); r != nil {
		t.Errorf("0.1+0.2+0.1 must fit 0.4: %+v", r)
	}
	if r := budgetFits(BudgetLimits{SpendUSD: 0.39}, b, task); r == nil {
		t.Error("0.1+0.2+0.1 must not fit 0.39")
	}
}

func TestBudgetFits(t *testing.T) {
	t.Parallel()
	w := budgetWF(t, `
  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 2}
  - {id: loose, executor: agent, runner: r, prompt: p.md}
`)
	a, _ := w.Task("a")
	loose, _ := w.Task("loose")
	// spent 12 + running cap 2 + needed 2 = 16 <= 20.
	b := BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": {done(usd(12)), {}}})
	if r := budgetFits(BudgetLimits{SpendUSD: 20}, b, a); r != nil {
		t.Errorf("fits: %+v", r)
	}
	// Exactly at the limit still fits; a cent over does not.
	if r := budgetFits(BudgetLimits{SpendUSD: 16}, b, a); r != nil {
		t.Errorf("at the limit: %+v", r)
	}
	r := budgetFits(BudgetLimits{SpendUSD: 15.99}, b, a)
	if r == nil || r.Kind != runmodel.RefusedSpend || r.SpentUSD != 12 || r.ReservedUSD != 2 || r.NeededUSD != 2 || r.LimitUSD != 15.99 {
		t.Errorf("refusal = %+v", r)
	}
	if got := r.String(); got != "needs 2.00, 14.00 of 15.99 spent or reserved" {
		t.Errorf("text = %q", got)
	}
	// No limit: always fits, whatever was spent; no cap needed.
	if r := budgetFits(BudgetLimits{}, b, loose); r != nil {
		t.Errorf("no limits: %+v", r)
	}
	// Agent runs: 2 started so far.
	if r := budgetFits(BudgetLimits{AgentRuns: 3}, b, loose); r != nil {
		t.Errorf("runs 3: %+v", r)
	}
	r = budgetFits(BudgetLimits{AgentRuns: 2}, b, loose)
	if r == nil || r.Kind != runmodel.RefusedAgentRuns || r.Used != 2 || r.Limit != 2 {
		t.Errorf("runs 2: %+v", r)
	}
	if got := r.String(); got != "agent run limit reached: 2 of 2 agent runs started" {
		t.Errorf("text = %q", got)
	}
}

func TestRunningBudgetCopy(t *testing.T) {
	t.Parallel()
	w := budgetWF(t, "  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 2}\n")
	a, _ := w.Task("a")
	var b Budget
	b.startAttempt(a)
	b.startAttempt(a)
	if b.Reserved() != 4 || b.AgentRuns() != 2 {
		t.Fatalf("%+v", b)
	}
	b.endAttempt(a, usd(0.5), nil, false)
	b.endAttempt(a, nil, nil, false)
	if b.Reserved() != 0 || b.Spent() != 2.5 || !b.Unknown() {
		t.Fatalf("%+v", b)
	}
	// The running copy equals what the store derives.
	want := BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": {done(usd(0.5)), done(nil)}})
	if b != want {
		t.Errorf("running copy %+v != derived %+v", b, want)
	}
}

func TestCheckLimits(t *testing.T) {
	t.Parallel()
	w := budgetWF(t, `
  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 2}
`)
	used := BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": {done(usd(8)), {}}}) // 8 spent + 2 reserved, 2 runs
	ten, nine, five, sub, one := 10.0, 9.99, 0.0, 10.005, 1
	two := 2
	for name, c := range map[string]struct {
		spend *float64
		runs  *int
		want  string
	}{
		"exactly used":    {&ten, nil, ""},
		"below used":      {&nine, nil, "below what the run has already used: 10.00"},
		"zero":            {&five, nil, "positive amount"},
		"sub-cent":        {&sub, nil, "at most 2 decimals"},
		"runs equal used": {nil, &two, ""},
		"runs below used": {nil, &one, "below the 2 agent runs already started"},
	} {
		if got := CheckLimits(w, used, c.spend, c.runs); (c.want == "" && got != "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	// A spend limit needs every agent task capped, within the limit.
	loose := budgetWF(t, "  - {id: l, executor: agent, runner: r, prompt: p.md}\n")
	if got := CheckLimits(loose, Budget{}, &ten, nil); !strings.Contains(got, `task "l" has no max_budget_usd`) {
		t.Errorf("uncapped: %q", got)
	}
	one0 := 1.0
	if got := CheckLimits(w, Budget{}, &one0, nil); !strings.Contains(got, `below max_budget_usd 2.00 of task "a"`) {
		t.Errorf("cap above limit: %q", got)
	}
}
