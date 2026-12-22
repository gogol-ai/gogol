package cli

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// Found by review (seventh round): agent text reached the terminal raw, so
// a verdict reason could carry escape sequences (rewrite lines, set the
// clipboard); and an entry of the agent's could pose as gogol's
// "... and N more" marker.
func TestPrintable(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"plain text: ok":           "plain text: ok",
		"a\x1b]52;c;ZXZpbA==\x07b": `a\x1b]52;c;ZXZpbA==\ab`,
		"line\x1b[2K\rapproved":    `line\x1b[2K\rapproved`,
		"tab\tand\nnewline":        `tab\tand\nnewline`,
		"bidi \u202eevil":          "bidi \\u202eevil",
		"unicode stays: привет, ✓": "unicode stays: привет, ✓",
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
	if got := deniedSummary([]string{"Bash: rm x", "... and 1000 more"}); !strings.HasPrefix(got, "2 denied") {
		t.Errorf("a forged marker was counted: %q", got)
	}
	full := make([]string, runner.MaxDenials)
	full[len(full)-1] = "... and 5 more"
	if got := deniedSummary(full); !strings.HasPrefix(got, "24 denied") {
		t.Errorf("gogol's marker: %q", got)
	}
}

// 7 finished agent attempts (12.40, one of them without a cost counted at
// its cap) and one running with cap 2.
func TestBudgetLine(t *testing.T) {
	t.Parallel()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: r, prompt: p.md, max_budget_usd: 2}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cost := func(v float64) runmodel.AttemptRecord {
		return runmodel.AttemptRecord{Outcome: executor.OutcomeSucceeded, CostUSD: &v}
	}
	atts := []runmodel.AttemptRecord{cost(2.4), cost(2), cost(2), cost(2), cost(2), cost(2), cost(0), {}}
	// 12.40 reported, none unknown.
	b := engine.BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": atts})
	l := engine.BudgetLimits{SpendUSD: 20, AgentRuns: 30}
	if got, want := budgetLine(l, b), "12.40 spent + 2.00 reserved of 20.00 · agent runs 8/30"; got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
	atts[6] = runmodel.AttemptRecord{Outcome: executor.OutcomeSucceeded} // no cost: counts as 2.00
	b = engine.BudgetFrom(w, map[string][]runmodel.AttemptRecord{"a": atts})
	if got, want := budgetLine(l, b), "≥ 14.40 spent + 2.00 reserved of 20.00 · agent runs 8/30"; got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
	if got := budgetLine(engine.BudgetLimits{}, b); got != "" {
		t.Errorf("no limits: %q", got)
	}
	if got := budgetLine(engine.BudgetLimits{AgentRuns: 9}, b); got != "agent runs 8/9" {
		t.Errorf("runs only: %q", got)
	}
}

// status after an iteration that ended schema_unmet.
func TestLoopDetailSchemaUnmet(t *testing.T) {
	t.Parallel()
	def := func(n int) workflow.Task { return workflow.Task{MaxIterations: n} }
	att := func(iter int, class executor.ErrorClass, rc *runmodel.ResultCheck) runmodel.AttemptRecord {
		return runmodel.AttemptRecord{Iteration: iter, Outcome: executor.OutcomeSucceeded, ErrorClass: class, ResultCheck: rc}
	}
	mismatch := &runmodel.ResultCheck{Kind: runmodel.ResultMismatch}
	unmet := att(1, executor.ClassUnmet, nil)
	cases := []struct {
		name  string
		def   workflow.Task
		state runmodel.TaskState
		atts  []runmodel.AttemptRecord
		want  string
	}{
		{"in progress", def(5), runmodel.Running, []runmodel.AttemptRecord{unmet, att(2, executor.ClassUnmet, nil), {Iteration: 3}}, "iteration 3/5"},
		{"next after a mismatch", def(5), runmodel.RetryWaiting, []runmodel.AttemptRecord{unmet, att(2, executor.ClassSchemaUnmet, mismatch)}, "iteration 3/5"},
		{"exhausted on checks", def(3), runmodel.Failed, []runmodel.AttemptRecord{unmet, att(2, executor.ClassUnmet, nil), att(3, executor.ClassUnmet, nil)}, "failed after 3 of 3 iterations"},
		{"exhausted on the result", def(3), runmodel.Failed, []runmodel.AttemptRecord{unmet, unmet, att(3, executor.ClassSchemaUnmet, mismatch)},
			"failed after 3 of 3 iterations, result did not match its schema"},
		{"exhausted on a missing result", def(2), runmodel.Failed, []runmodel.AttemptRecord{unmet, att(2, executor.ClassSchemaUnmet, &runmodel.ResultCheck{Kind: runmodel.ResultMissing})},
			"failed after 2 of 2 iterations, result missing"},
		{"no loop", def(1), runmodel.Failed, []runmodel.AttemptRecord{att(1, executor.ClassSchemaUnmet, mismatch)}, ""},
	}
	for _, c := range cases {
		if got := loopDetail(c.def, c.state, c.atts); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if !endedIteration(def(3), &cases[1].atts[1]) {
		t.Error("schema_unmet did not end the iteration")
	}
}

// A stall is shown from the class and the snapshot, never from the error
// text; a timeout without a class is shown as before.
func TestStallDetail(t *testing.T) {
	t.Parallel()
	def := workflow.Task{Executor: workflow.ExecutorAgent, Timeout: 3600e9, StallTimeout: 300e9}
	stalled := runmodel.AttemptRecord{Outcome: executor.OutcomeTimeout, ErrorClass: executor.ClassStalled, Error: "anything at all"}
	if got := failureDetail(stalled, def); got != "stalled: no output for 5m0s (stall_timeout)" {
		t.Errorf("stalled: %q", got)
	}
	if got := failureDetail(runmodel.AttemptRecord{Outcome: executor.OutcomeTimeout}, def); got != "timed out after 1h0m0s" {
		t.Errorf("timeout: %q", got)
	}
}

// The review diff line names its base, or, for a review recorded before
// bases were stored, the start of its own attempt.
func TestReviewDiffDetail(t *testing.T) {
	t.Parallel()
	zero, two := 0, 2
	for _, tc := range []struct {
		r    runmodel.ReviewRecord
		want string
	}{
		{runmodel.ReviewRecord{ChangedPaths: 3, DiffBytes: 120}, "3 paths, 120 bytes, since the start of attempt 2"},
		{runmodel.ReviewRecord{ChangedPaths: 3, DiffBytes: 120, BaseAttempt: 1, BaseTreeSHA256: "0123456789abcdef", AttemptChangedPaths: 1, BetweenChangedPaths: &zero},
			"3 paths, 120 bytes, since task start (attempt 1, tree 0123456789ab); this attempt changed 1"},
		{runmodel.ReviewRecord{ChangedPaths: 3, DiffBytes: 120, BaseAttempt: 1, BaseTreeSHA256: "0123456789abcdef", BetweenChangedPaths: &two},
			"3 paths, 120 bytes, since task start (attempt 1, tree 0123456789ab); this attempt changed 0; changed between attempts, not by it: 2"},
		{runmodel.ReviewRecord{BaseAttempt: 2, BaseTreeSHA256: "0123456789abcdef"},
			"0 paths, 0 bytes, since task start (attempt 2, tree 0123456789ab); this attempt changed 0; changed between attempts: unknown; empty diff"},
	} {
		if got := reviewDiffDetail(2, tc.r); got != tc.want {
			t.Errorf("got  %q\nwant %q", got, tc.want)
		}
	}
}

// A sum over runs of which one left a count unknown is a lower bound and
// says so; a sum over complete reports does not.
func TestTokenTotalLowerBounds(t *testing.T) {
	t.Parallel()
	n := func(v int64) *int64 { return &v }
	var whole tokenTotal
	whole.add(&executor.Usage{Input: n(1000), Output: n(500)})
	whole.add(&executor.Usage{Input: n(500), Output: n(300)})
	if got := whole.String(); got != "1.5k in / 800 out" {
		t.Errorf("complete: %q", got)
	}
	var part tokenTotal
	part.add(&executor.Usage{Input: n(1000), Output: n(500)})
	part.add(&executor.Usage{Output: n(300)})
	if got := part.String(); got != "≥1.0k in / 800 out" {
		t.Errorf("input unknown in one run: %q", got)
	}
	var out tokenTotal
	out.add(&executor.Usage{Input: n(1000), Output: n(500)})
	out.add(&executor.Usage{Input: n(200)})
	if got := out.String(); got != "1.2k in / ≥500 out" {
		t.Errorf("output unknown in one run: %q", got)
	}
	var cache tokenTotal
	cache.add(&executor.Usage{Input: n(100), CacheRead: n(900), Output: n(5)})
	cache.add(&executor.Usage{Input: n(100), Output: n(5)})
	if got := cache.String(); !strings.Contains(got, "≥") || !strings.Contains(got, "cached") {
		t.Errorf("cache read unknown in one run: %q", got)
	}
}

// Show the completion probe. What a probe answered, as status and
// resume show it; text a program produced is escaped by printable.
func TestProbeText(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		p    runmodel.ProbeRecord
		want string
	}{
		{runmodel.ProbeRecord{Result: runmodel.ProbeDone}, "done"},
		{runmodel.ProbeRecord{Result: runmodel.ProbeNotDone}, "not done"},
		{runmodel.ProbeRecord{Result: runmodel.ProbeUndetermined, Error: "exit 127"}, "no answer (exit 127)"},
		{runmodel.ProbeRecord{Result: runmodel.ProbeUndetermined, Error: engine.ProbeSkippedLive},
			"no answer (not probed: processes of the attempt may still be running)"},
		{runmodel.ProbeRecord{Result: runmodel.ProbeUndetermined}, "no answer"},
	} {
		if got := probeText(c.p); got != c.want {
			t.Errorf("%+v: %q, want %q", c.p, got, c.want)
		}
	}
	if got := printable(probeText(runmodel.ProbeRecord{Result: runmodel.ProbeUndetermined, Error: "bad \x1b[31m start"})); strings.ContainsRune(got, 0x1b) {
		t.Errorf("control character shown: %q", got)
	}
}
