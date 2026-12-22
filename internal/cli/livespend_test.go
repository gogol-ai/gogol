//go:build unix

package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// meterAgent is a stand-in agent whose stream has Claude-like assistant
// lines with usage, by task: "over" prints 0.60 then 2.10 of usage at
// m's price and would run on (a spend stop at a cap of 1 leaves an excess
// of 1.10), "notes"
// names a model without a price, "self" fails as its CLI does when it
// stops at its own budget, any other task prints a little usage and
// ends.
const meterAgent = `#!/bin/sh
cat >/dev/null
line() { printf '{"type":"assistant","message":{"id":"%s","model":"%s","usage":{"input_tokens":%s,"output_tokens":0}}}\n' "$1" "$2" "$3"; }
result() { printf '{"type":"result","result":"done\\n{\\"verdict\\":\\"pass\\",\\"reason\\":\\"ok\\"}","total_cost_usd":%s}\n' "$1"; }
case "$GOGOL_TASK_ID" in
  over) line m1 m 600000; sleep 0.2; line m2 m 1500000; sleep 30; result 2 ;;
  notes) line n1 unpriced 10; result 0.01 ;;
  self) line s1 m 1000; printf '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":"budget","total_cost_usd":0.01}\n'; exit 1 ;;
  *) line x1 m 1000; result 0.01 ;;
esac
`

const meterRunner = `name: meter-agent
custom_program: true
command: [meter-agent, "{@budget}"]
prompt_via: stdin
options:
  budget: [--max-budget-usd, "{budget}"]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  cost: {path: total_cost_usd, where: {type: result}}
  error: {path: is_error, where: {type: result}}
  classes:
    - {path: subtype, where: {type: result}, equals: error_max_budget_usd, class: budget}
  live_usage:
    where: {type: assistant}
    id: message.id
    model: message.model
    input: message.usage.input_tokens
    output: message.usage.output_tokens
`

// liveTask is a guarded task of meter-agent that rolls back, so that a
// run of it can be exported whatever its attempts' ends.
func liveTask(id string, budget float64, extra string) string {
	return fmt.Sprintf(`  - id: %s
    executor: agent
    runner: meter-agent
    prompt: go.md
    max_budget_usd: %g
    protected_files: ["runners/**"]
    rollback: task_start
    max_iterations: 2
    checks: [{name: ok, command: "true"}]
%s`, id, budget, extra)
}

// liveProject is a committed git repository with the workflow live.yaml
// (the live spend stop on, m priced at 1 USD per million input tokens, a
// worktree run) of the given limit, parallelism and tasks, the runner
// meter-agent and its stand-in on PATH until noAgent is called.
func liveProject(t *testing.T, maxSpend float64, parallel int, tasks ...string) (dir, state string, noAgent func()) {
	t.Helper()
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	bin := filepath.Join(t.TempDir(), "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "meter-agent"), []byte(meterAgent), 0o755)
	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "meter-agent.yaml"), []byte(meterRunner), 0o644)
	os.WriteFile(filepath.Join(dir, "go.md"), []byte("Do the task.\n"), 0o644)
	wf := fmt.Sprintf(`version: v1
name: live
execution:
  max_parallel: %d
  worktree: true
  live_spend_stop: true
  max_spend_usd: %g
  token_prices: {m: {input: 1, output: 0}}
tasks:
%s`, parallel, maxSpend, strings.Join(tasks, ""))
	os.WriteFile(filepath.Join(dir, "live.yaml"), []byte(wf), 0o644)
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	path := getenv(t, "PATH")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+path)
	return dir, t.TempDir(), func() { setenv(t, "PATH", path) }
}

// completionEvent is the completion event of task#n in run id.
func completionEvent(t *testing.T, state, id, task string, n int) (map[string]any, int64) {
	t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	evs, err := s.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		var m map[string]any
		json.Unmarshal([]byte(ev.Payload), &m)
		if ev.TaskID == task && m["outcome"] != nil && m["attempt"] == float64(n) {
			return m, ev.Seq
		}
	}
	t.Fatalf("run %s: no completion event of %s#%d", id, task, n)
	return nil, 0
}

func meterOf(ev map[string]any, key string) string {
	b, _ := json.Marshal(ev[key])
	return string(b)
}

// A run with an attempt stopped at its cap, one whose
// meter could not price a model, and a task refused for the measured
// excess is exported (format 3, a spend_stop end) and replayed with no
// agent: the replay ends the stopped attempt as recorded, carries the same
// notes, refuses the same task without asking for an attempt of it, and
// matches.
func TestLiveSpendCassetteRoundTrip(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := liveProject(t, 2.2, 1, liveTask("notes", 0.1, ""), liveTask("over", 1, ""), liveTask("later", 1, ""))
	src, cas := recordAndExport(t, dir, state, "live.yaml", 1)
	var m struct{ Format int }
	json.Unmarshal([]byte(fileText(t, filepath.Join(cas, "cassette.json"))), &m)
	if m.Format != 3 {
		t.Errorf("cassette format %d, want 3", m.Format)
	}
	rec := fileText(t, filepath.Join(cas, "attempts", "over.1", "recording.json"))
	for _, want := range []string{`"kind": "spend_stop"`, `"limit": "task"`, `"estimate_usd": 2.1`, `"excess_usd": 1.1`} {
		if !strings.Contains(rec, want) {
			t.Errorf("over's recording lacks %s:\n%s", want, rec)
		}
	}
	if exists(filepath.Join(cas, "attempts", "later.1")) {
		t.Error("the refused task has a recording")
	}

	noAgent()
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "2 attempts and 0 reviews match the recording") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	for _, want := range []string{"failed (budget): stopped by gogol: its live estimate 2.10 passed its max_budget_usd 1.00",
		"later  failed     0", "1.10 measured above the caps"} {
		if !strings.Contains(out, want) {
			t.Errorf("replay output lacks %q:\n%s", want, out)
		}
	}
	for _, task := range []string{"notes", "over"} {
		recorded, _ := completionEvent(t, state, src, task, 1)
		replayed, _ := completionEvent(t, state, id, task, 1)
		for _, key := range []string{"spend_stop", "live_meter"} {
			if a, b := meterOf(recorded, key), meterOf(replayed, key); a != b {
				t.Errorf("%s %s: recorded %s, replayed %s", task, key, a, b)
			}
		}
	}
	if ev, _ := completionEvent(t, state, id, "notes", 1); !strings.Contains(meterOf(ev, "live_meter"), `"unpriced_models":["unpriced"]`) {
		t.Errorf("the replayed notes: %v", ev["live_meter"])
	}
}

// A run without the setting exports a cassette of the
// format it had before, with no metering data.
func TestNoMeteringOldFormat(t *testing.T) {
	t.Parallel()
	dir, state, _ := liveProject(t, 10, 1, liveTask("x", 1, ""))
	wf := fileText(t, filepath.Join(dir, "live.yaml"))
	os.WriteFile(filepath.Join(dir, "plain.yaml"), []byte(strings.Replace(wf, "  live_spend_stop: true\n", "", 1)), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "plain")
	_, cas := recordAndExport(t, dir, state, "plain.yaml", 0)
	var m struct{ Format int }
	json.Unmarshal([]byte(fileText(t, filepath.Join(cas, "cassette.json"))), &m)
	if m.Format != 1 || strings.Contains(fileText(t, filepath.Join(cas, "attempts", "x.1", "recording.json")), "live_meter") {
		t.Errorf("cassette of a run without the setting: format %d", m.Format)
	}
}

// A run stops an attempt above
// its cap and refuses a later task for the measured excess; status and logs
// say so and how to continue; a plain resume is refused again, one with a
// limit that covers the excess continues; verify and journal pass; the run
// exported after the resume replays to a match. A budget failure the CLI
// reported itself shows as before.
func TestLiveSpendStopEndToEnd(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := liveProject(t, 2.2, 1, liveTask("notes", 0.1, ""), liveTask("over", 1, ""),
		liveTask("later", 1, ""), liveTask("self", 0.05, ""))
	out, errOut, code := gogol(t, dir, "run", "live.yaml", "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	status, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	for _, want := range []string{
		"failed (budget): stopped by gogol: its live estimate 2.10 passed its max_budget_usd 1.00 (gogol's estimate",
		"budget: refused, needs 1.00, 1.01 of 2.20 spent or reserved, and 1.10 measured above the caps counted for earlier agent runs (gogol's estimate)",
		"Warning: the live spend stop did not cover all spending:\n  notes: tokens of unpriced were not priced",
		"Stopped by gogol for its spending, at gogol's estimate of it. To continue:\n  gogol resume " + id + " --retry over   # the retry keeps the cap of 1.00",
		"gogol resume " + id + " --max-spend-usd <at least 3.11> --retry later",
	} {
		if !strings.Contains(status, want) {
			t.Errorf("status lacks %q:\n%s", want, status)
		}
	}
	// The runner's own budget stop: failed (budget), no spend stop.
	if !strings.Contains(status, "self   failed") || strings.Contains(status, "--retry self") {
		t.Errorf("a budget failure the CLI reported:\n%s", status)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "over", "--state-dir", state)
	for _, want := range []string{"# spend stop: gogol stopped it at its max_budget_usd 1.00: its live estimate was 2.10 (gogol's estimate",
		"it counts as its cap, 1.00, in the run budget", "# measured excess: 1.10 above its cap"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs of over lack %q:\n%s", want, logs)
		}
	}
	if logs, _, _ := gogol(t, dir, "logs", id, "notes", "--state-dir", state); !strings.Contains(logs, "# live spend stop: tokens of unpriced were not priced") {
		t.Errorf("logs of notes:\n%s", logs)
	}
	if logs, _, _ := gogol(t, dir, "logs", id, "self", "--state-dir", state); strings.Contains(logs, "spend stop") {
		t.Errorf("logs of self:\n%s", logs)
	}

	// A plain retry is refused again for the excess; a higher limit runs it
	// (3.12: self spent 0.01 after the refusal whose figures the hint shows).
	out, _, _ = gogol(t, dir, "resume", id, "--retry", "later", "--state-dir", state)
	if !strings.Contains(out, "budget: refused") || !strings.Contains(out, "1.10 measured above the caps") {
		t.Errorf("plain resume:\n%s", out)
	}
	out, errOut, _ = gogol(t, dir, "resume", id, "--max-spend-usd", "3.12", "--retry", "later", "--state-dir", state)
	if !strings.Contains(out, "later  succeeded") {
		t.Fatalf("resume with a higher limit:\n%s\n%s", out, errOut)
	}
	// A retry of the stopped task keeps its cap and its prices: stopped again.
	out, errOut, _ = gogol(t, dir, "resume", id, "--max-spend-usd", "10", "--retry", "over", "--state-dir", state)
	if !strings.Contains(out, "over   failed     2") || !strings.Contains(out, "stopped by gogol: its live estimate 2.10 passed its max_budget_usd 1.00") {
		t.Errorf("retry of the stopped task:\n%s\n%s", out, errOut)
	}
	if logs, _, _ := gogol(t, dir, "logs", id, "over", "--state-dir", state); !strings.Contains(logs, "attempt 2: failed") || !strings.Contains(logs, "# spend stop:") {
		t.Errorf("logs of the retried task:\n%s", logs)
	}
	out, errOut, _ = gogol(t, dir, "verify", id, "--workflow", "live.yaml", "--state-dir", state)
	if !strings.Contains(out, "over   state") || !strings.Contains(out, "verify: verified") {
		t.Errorf("verify of a run with a stopped and retried task:\n%s\n%s", out, errOut)
	}
	if out, errOut, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Errorf("journal: %d\n%s\n%s", code, out, errOut)
	}

	cas := filepath.Join(t.TempDir(), "cas")
	if out, errOut, code := gogol(t, dir, "cassette", "export", id, cas, "--state-dir", state); code != 0 {
		t.Fatalf("export: %d\n%s\n%s", code, out, errOut)
	}
	noAgent()
	out, errOut, code = gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "match the recording") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
}
