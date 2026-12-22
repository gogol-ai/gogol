//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// budgetProject is an agent project whose loop "implement" (cap 2 per
// attempt, 0.5 reported per attempt) runs under max_spend_usd 4. Its check
// passes from iteration 6 on. "side" is an independent shell task.
func budgetProject(t *testing.T, execution string) (dir, wf, state string) {
	t.Helper()
	dir, _ = agentProject(t)
	wf = writeWF(t, dir, `
version: v1
name: budget
execution: {`+execution+`}
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    max_budget_usd: 2
    max_iterations: 10
    checks:
      - {name: sixth, command: 'test "$GOGOL_ITERATION" -ge 6'}
  - id: ship
    executor: shell
    command: "true"
    depends_on: [implement]
  - id: side
    executor: shell
    command: "true"
`)
	return dir, wf, filepath.Join(dir, "state")
}

func statusText(t *testing.T, dir, state, id string) string {
	t.Helper()
	st, errOut, code := gogol(t, dir, "status", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("status: %d %s", code, errOut)
	}
	return st
}

// The loop stops when the next iteration does not fit; the refusal is
// shown with numbers and the command to continue, the independent task
// still ran, and resume with a higher limit and --retry finishes the run.
func TestRunBudgetRefusesLoopAndResumeContinues(t *testing.T) {
	t.Parallel()
	dir, wf, state := budgetProject(t, "max_spend_usd: 4, max_agent_runs: 30")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	// 5 attempts of 0.5 reported: 2.50 spent; a sixth needs 2.00 (4.50 > 4).
	for _, want := range []string{"Budget:   2.50 spent + 0.00 reserved of 4.00 · agent runs 5/30"} {
		if !strings.Contains(out, want) {
			t.Errorf("run output lacks %q:\n%s", want, out)
		}
	}
	id := runID(t, out)
	if _, err := os.Stat(filepath.Join(dir, "received.6")); err == nil {
		t.Error("a sixth attempt started")
	}
	st := statusText(t, dir, state, id)
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "failed") ||
		!strings.Contains(l, "budget: refused, needs 2.00, 2.50 of 4.00 spent or reserved") {
		t.Errorf("implement: %s", l)
	}
	if l := statusLine(t, dir, state, id, "ship"); !strings.Contains(l, "blocked") {
		t.Errorf("ship: %s", l)
	}
	if l := statusLine(t, dir, state, id, "side"); !strings.Contains(l, "succeeded") {
		t.Errorf("side: %s", l)
	}
	if !strings.Contains(st, "gogol resume "+id+" --max-spend-usd <at least 4.50> --retry implement") {
		t.Errorf("no resume hint:\n%s", st)
	}

	// A limit below what was used changes nothing.
	out, errOut, code = gogol(t, dir, "resume", id, "--max-spend-usd", "2", "--retry", "implement", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--max-spend-usd 2.00 is below what the run has already used: 2.50") {
		t.Fatalf("below used: %d\n%s\n%s", code, out, errOut)
	}
	for _, bad := range []string{"0", "-1", "1.005", "x"} {
		if _, _, code := gogol(t, dir, "resume", id, "--max-spend-usd", bad, "--retry", "implement", "--state-dir", state); code != 2 {
			t.Errorf("--max-spend-usd %s: exit %d, want 2", bad, code)
		}
	}
	if _, _, code := gogol(t, dir, "resume", id, "--max-agent-runs", "0", "--retry", "implement", "--state-dir", state); code != 2 {
		t.Errorf("--max-agent-runs 0: exit %d, want 2", code)
	}
	if strings.Contains(statusText(t, dir, state, id), "of 40.00") {
		t.Error("a refused resume stored its limit")
	}

	// More money and a retry: the sixth iteration runs and passes.
	out, errOut, code = gogol(t, dir, "resume", id, "--max-spend-usd", "40", "--retry", "implement", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "Budget:   3.00 spent + 0.00 reserved of 40.00 · agent runs 6/30") {
		t.Errorf("resume output:\n%s", out)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "succeeded") {
		t.Errorf("implement: %s", l)
	}
	// The limit stays for a later resume without the flag.
	if st := statusText(t, dir, state, id); !strings.Contains(st, "of 40.00") {
		t.Errorf("limit not kept:\n%s", st)
	}
}

// An attempt that reports no cost counts as its cap, and the budget line
// says its figure is a lower bound.
func TestRunBudgetUnknownCostCountsAsCap(t *testing.T) {
	t.Parallel()
	dir, wf, state := budgetProject(t, "max_spend_usd: 4")
	if err := os.WriteFile(filepath.Join(dir, "nocost.implement.2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	// 0.50 + (unknown: 2.00) = 2.50; the third needs 2.00 more.
	if !strings.Contains(out, "Budget:   ≥ 2.50 spent + 0.00 reserved of 4.00") || strings.Contains(out, "agent runs") {
		t.Errorf("output:\n%s", out)
	}
	id := runID(t, out)
	if _, err := os.Stat(filepath.Join(dir, "received.3")); err == nil {
		t.Error("a third attempt started")
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "needs 2.00, 2.50 of 4.00") {
		t.Errorf("implement: %s", l)
	}
}

// The agent run limit alone: refusal in runs, raised with --max-agent-runs.
func TestRunBudgetAgentRunLimit(t *testing.T) {
	t.Parallel()
	dir, wf, state := budgetProject(t, "max_agent_runs: 3")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "Budget:   agent runs 3/3") || strings.Contains(out, "spent") {
		t.Errorf("output:\n%s", out)
	}
	id := runID(t, out)
	st := statusText(t, dir, state, id)
	if !strings.Contains(st, "budget: refused, agent run limit reached: 3 of 3 agent runs started") ||
		!strings.Contains(st, "--max-agent-runs <at least 4> --retry implement") {
		t.Errorf("status:\n%s", st)
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--max-agent-runs", "10", "--retry", "implement", "--state-dir", state)
	if code != 1 { // iteration 4 fails its check: it needs the sixth
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "Budget:   agent runs 4/10") {
		t.Errorf("resume output:\n%s", out)
	}
}

// A run without limits shows no budget line.
func TestRunWithoutBudgetShowsNoLine(t *testing.T) {
	t.Parallel()
	dir, wf, state := budgetProject(t, "max_parallel: 2")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	if strings.Contains(out, "Budget:") {
		t.Errorf("output:\n%s", out)
	}
}
