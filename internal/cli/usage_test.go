//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tokProject is agentProject with a runner "tok" shaped like codex: a
// JSON-lines stream whose turn.completed line reports token usage (the real
// line of a real codex review), no cost, and the
// model and budget capabilities.
func tokProject(t *testing.T) string {
	t.Helper()
	dir, _ := agentProject(t)
	tok := filepath.Join(dir, "fake-tok")
	os.WriteFile(tok, []byte(`#!/bin/sh
cat > /dev/null
echo "$@" > "$PWD/tok-args.$GOGOL_TASK_ID.$GOGOL_ATTEMPT"
echo '{"type":"thread.started","thread_id":"t-1"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"done\n{\"verdict\":\"pass\",\"reason\":\"ok\"}"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":78555,"cached_input_tokens":64128,"cache_write_input_tokens":0,"output_tokens":253,"reasoning_output_tokens":0}}'
`), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "tok.yaml"), []byte(`name: tok
prompt_via: stdin
custom_program: true
command: [`+tok+`, "{@budget}", "{@model}"]
options:
  budget: [--max-budget-usd, "{budget}"]
  model: [--model, "{model}"]
output:
  format: jsonl
  text: {path: item.text, where: {type: item.completed, item.type: agent_message}}
  session: {path: thread_id, where: {type: thread.started}}
  usage:
    input: {path: usage.input_tokens, where: {type: turn.completed}}
    cache_read: {path: usage.cached_input_tokens, where: {type: turn.completed}}
    cache_write: {path: usage.cache_write_input_tokens, where: {type: turn.completed}}
    output: {path: usage.output_tokens, where: {type: turn.completed}}
    reasoning: {path: usage.reasoning_output_tokens, where: {type: turn.completed}}
    input_includes_cache: true
`), 0o644)
	return dir
}

const tokPrices = "  token_prices:\n    gpt-x: {input: 1.25, cache_read: 0.125, output: 10}\n"

// Show token usage and the estimated cost in status and logs; the
// journal still verifies; validate warns for the run without a model.
func TestTokenUsageStatusAndLogs(t *testing.T) {
	t.Parallel()
	dir := tokProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: tokens
execution:
`+tokPrices+`tasks:
  - {id: priced, executor: agent, runner: tok, prompt: prompts/do.md, model: gpt-x}
  - {id: nomodel, executor: agent, runner: tok, prompt: prompts/do.md}
  - {id: claude-like, executor: agent, runner: fake, prompt: prompts/do.md}
`)
	vout, verr, code := gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(vout+verr, `task "nomodel": its cost cannot be estimated: it sets no model`) ||
		strings.Contains(vout+verr, `task "priced": its cost`) || strings.Contains(vout+verr, `task "claude-like": its cost`) {
		t.Fatalf("validate: %d\n%s\n%s", code, vout, verr)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if args, _ := os.ReadFile(filepath.Join(dir, "tok-args.priced.1")); strings.TrimSpace(string(args)) != "--model gpt-x" {
		t.Errorf("args = %q", args)
	}
	st := statusText(t, dir, state, id)
	for _, want := range []string{
		"Cost:     ≥ $0.53 (some attempts or reviews did not report a cost, shown as -; includes estimated costs, marked ~, from execution.token_prices)",
		"Tokens:   157.1k in (128.3k cached) / 506 out; 1 agent run reported no usage",
	} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	for task, cost := range map[string]string{"priced": "~$0.03", "nomodel": "-", "claude-like": "$0.50"} {
		if f := strings.Fields(statusLine(t, dir, state, id, task)); len(f) < 4 || f[3] != cost {
			t.Errorf("%s: cost cell %q, want %q", task, f, cost)
		}
	}
	logs, _, _ := gogol(t, dir, "logs", id, "priced", "--state-dir", state)
	for _, want := range []string{"# usage: 78.6k in (64.1k cached) / 253 out",
		"# cost: ~$0.03 (estimated from execution.token_prices, model gpt-x; not reported by the runner)"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	logs, _, _ = gogol(t, dir, "logs", id, "nomodel", "--state-dir", state)
	if !strings.Contains(logs, "# usage: 78.6k in (64.1k cached) / 253 out") || strings.Contains(logs, "# cost:") {
		t.Errorf("nomodel logs:\n%s", logs)
	}
	logs, _, _ = gogol(t, dir, "logs", id, "claude-like", "--state-dir", state)
	if !strings.Contains(logs, "# cost: $0.50") || strings.Contains(logs, "# usage:") {
		t.Errorf("claude-like logs:\n%s", logs)
	}
	if jout, jerr, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Fatalf("journal: %d\n%s\n%s", code, jout, jerr)
	}
}

// Budget line unchanged. Under max_spend_usd an attempt with an
// estimate and no reported cost counts at its cap, marked ≥, exactly as
// without token_prices; Cost: shows the estimate.
func TestTokenPricesBudgetLineUnchanged(t *testing.T) {
	t.Parallel()
	budgetLines := map[string]string{}
	for _, prices := range []string{"", tokPrices} {
		dir := tokProject(t)
		state := filepath.Join(dir, "state")
		wf := writeWF(t, dir, `
version: v1
name: tokens
execution:
  max_spend_usd: 10
`+prices+`tasks:
  - {id: a, executor: agent, runner: tok, prompt: prompts/do.md, model: gpt-x, max_budget_usd: 3}
`)
		out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		st := statusText(t, dir, state, runID(t, out))
		for _, l := range strings.Split(st, "\n") {
			if strings.HasPrefix(l, "Budget:") {
				budgetLines[prices] = l
			}
		}
		wantCost := "Cost:     unknown (not reported by the runner)"
		if prices != "" {
			wantCost = "Cost:     ~$0.03 (includes estimated costs, marked ~, from execution.token_prices)"
		}
		if !strings.Contains(st, wantCost) {
			t.Errorf("status lacks %q:\n%s", wantCost, st)
		}
	}
	if budgetLines[""] != "Budget:   ≥ 3.00 spent + 0.00 reserved of 10.00" || budgetLines[tokPrices] != budgetLines[""] {
		t.Fatalf("budget lines: %q", budgetLines)
	}
}

// State directory from before; Run from
// before. A run recorded before migration 24 shows the same status (no
// token line, its costs as before) and the same journal report after the
// upgrade.
func TestRunFromBeforeUsageStorage(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	os.WriteFile(filepath.Join(dir, "nocost.implement.1"), nil, 0o644)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	statusBefore := statusText(t, dir, state, id)
	journalBefore, _, code := gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("journal before: %d %s", code, journalBefore)
	}
	db := stateDB(t, state)
	for _, q := range []string{`ALTER TABLE task_attempts DROP COLUMN rollback_eligible`, `ALTER TABLE task_attempts DROP COLUMN interrupted_rollback`,
		`DELETE FROM schema_migrations WHERE version = 31`, `ALTER TABLE task_attempts DROP COLUMN judgement`, `DELETE FROM schema_migrations WHERE version = 30`,
		`DROP TABLE lanes`, `ALTER TABLE workflow_runs DROP COLUMN tree_expected`, `ALTER TABLE workflow_runs DROP COLUMN halt`,
		`DELETE FROM schema_migrations WHERE version = 29`,
		`ALTER TABLE task_attempts DROP COLUMN probe`, `ALTER TABLE task_attempts DROP COLUMN not_started`,
		`DELETE FROM schema_migrations WHERE version = 28`,
		`DROP TABLE group_events`, `DROP TABLE group_landings`, `DROP TABLE group_intent_members`, `DROP TABLE group_intents`,
		`DROP TABLE group_results`, `DROP TABLE group_operations`, `DROP TABLE group_members`, `DROP TABLE groups`, `DELETE FROM schema_migrations WHERE version = 27`,
		`DROP TABLE task_assumptions`, `ALTER TABLE task_attempts DROP COLUMN wait_cause`, `ALTER TABLE task_attempts DROP COLUMN assumptions_reported`,
		`ALTER TABLE task_attempts DROP COLUMN review_assumptions_reported`, `ALTER TABLE task_attempts DROP COLUMN assumptions_check`,
		`DELETE FROM schema_migrations WHERE version = 26`,
		`ALTER TABLE workflow_runs DROP COLUMN replay`, `DELETE FROM schema_migrations WHERE version = 25`,
		`ALTER TABLE task_attempts DROP COLUMN usage`, `ALTER TABLE task_attempts DROP COLUMN cost_estimate_micros`,
		`ALTER TABLE attempt_reviews DROP COLUMN usage`, `ALTER TABLE attempt_reviews DROP COLUMN cost_estimate_micros`,
		`DELETE FROM schema_migrations WHERE version = 24`} {
		exec1(t, db, q)
	}
	db.Close()

	statusAfter := statusText(t, dir, state, id) // migrates 23 -> latest
	if statusAfter != statusBefore || strings.Contains(statusAfter, "Tokens:") || !strings.Contains(statusAfter, "Cost:     unknown") {
		t.Fatalf("status changed by the upgrade:\n%s\n---\n%s", statusBefore, statusAfter)
	}
	journalAfter, _, code := gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 0 || journalAfter != journalBefore {
		t.Fatalf("journal changed by the upgrade: %d\n%s\n---\n%s", code, journalBefore, journalAfter)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if strings.Contains(logs, "# usage:") || strings.Contains(logs, "# cost:") {
		t.Fatalf("logs:\n%s", logs)
	}
	var v int
	db = stateDB(t, state)
	defer db.Close()
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != 31 {
		t.Fatalf("version %d %v", v, err)
	}
}
