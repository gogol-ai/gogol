package cli_test

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// loopProject is an agent project whose task "implement" loops with the
// given extra fields, checked by a check that passes from iteration 3 on.
func loopProject(t *testing.T, fields string) (dir, wf, state string) {
	t.Helper()
	dir, _ = agentProject(t)
	wf = writeWF(t, dir, `
version: v1
name: loop
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    `+fields+`
    checks:
      - {name: third, command: 'echo "checked iteration $GOGOL_ITERATION"; test "$GOGOL_ITERATION" -ge 3'}
  - id: ship
    executor: shell
    command: "true"
    depends_on: [implement]
`)
	return dir, wf, filepath.Join(dir, "state")
}

func runID(t *testing.T, out string) string {
	t.Helper()
	m := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no run id in %q", out)
	}
	return m[1]
}

func statusLine(t *testing.T, dir, state, id, task string) string {
	t.Helper()
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	for _, l := range strings.Split(st, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == task {
			return l
		}
	}
	t.Fatalf("no status line for %s:\n%s", task, st)
	return ""
}

func TestAgentLoopUntilChecksPass(t *testing.T) {
	t.Parallel()
	dir, wf, state := loopProject(t, "max_iterations: 5")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "succeeded") || !strings.Contains(l, "iteration 3/5") {
		t.Errorf("status: %s", l)
	}
	// Each iteration ran the agent once; the failed checks' output is
	// there for the next one.
	for n := 1; n <= 3; n++ {
		if _, err := os.Stat(filepath.Join(dir, "received."+strconv.Itoa(n))); err != nil {
			t.Errorf("attempt %d did not run the agent: %v", n, err)
		}
	}
	notes, _ := filepath.Glob(filepath.Join(state, "runs", id, "artifacts", "implement", "notes", "checks", "attempt-*.txt"))
	if len(notes) != 3 {
		t.Errorf("check notes = %v", notes)
	}
}

func TestAgentLoopExhaustedThenRetry(t *testing.T) {
	t.Parallel()
	dir, wf, state := loopProject(t, "max_iterations: 2")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "failed after 2 of 2 iterations") {
		t.Errorf("status: %s", l)
	}
	if l := statusLine(t, dir, state, id, "ship"); !strings.Contains(l, "blocked") {
		t.Errorf("status: %s", l)
	}
	// One more iteration, granted by the operator: the third passes.
	out, errOut, code = gogol(t, dir, "resume", id, "--retry", "implement", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "succeeded") || !strings.Contains(l, "iteration 3/2") {
		t.Errorf("status after retry: %s", l)
	}
}

func TestAgentLoopHumanVerdictStopsIt(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	// The first iteration's check fails and makes the agent answer
	// "human" from then on.
	os.WriteFile(filepath.Join(dir, "human-reply"), []byte(`unsure\n{\"verdict\":\"human\",\"reason\":\"unsure\"}`), 0o644)
	wf := writeWF(t, dir, `
version: v1
name: loop
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    max_iterations: 5
    checks:
      - {name: fails, command: "cp human-reply reply.implement; false"}
`)
	state := filepath.Join(dir, "state")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "needs_human") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if l := statusLine(t, dir, state, runID(t, out), "implement"); !strings.Contains(l, "needs_human") || !strings.Contains(l, "iteration 2/5") {
		t.Errorf("status: %s", l)
	}
}

// The orchestrator is killed while the agent of iteration 2 runs; a resume
// of the retry_safe task kills the agent and continues the loop.
func TestAgentLoopKilledThenResumed(t *testing.T) {
	t.Parallel()
	dir, wf, state := loopProject(t, "max_iterations: 4\n    max_attempts: 2\n    retry_safe: true")
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	cmd.Env = append(childEnv(t), "FAKE_HANG_ITERATION=2")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id := runID(t, line)
	waitFile(t, filepath.Join(dir, "agent.started"))
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(dir, "agent.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = cmd.Process.Kill()
	})
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	l := statusLine(t, dir, state, id, "implement")
	// Attempts: iteration 1, 2 (killed), 2 again, 3.
	if f := strings.Fields(l); len(f) < 3 || f[1] != "succeeded" || f[2] != "4" || !strings.Contains(l, "iteration 3/4") {
		t.Errorf("status: %s", l)
	}
}

// With a follow-up prompt, iteration 2 resumes iteration 1's agent session
// and receives the follow-up and the failed check's output; status and logs
// say so.
func TestAgentLoopContinuesSession(t *testing.T) {
	t.Parallel()
	dir, wf, state := loopProject(t, "max_iterations: 5\n    followup_prompt: prompts/fix.md")
	os.WriteFile(filepath.Join(dir, "prompts", "fix.md"), []byte("The checks failed; fix it."), 0o644)
	// The fake runner, plus the resume capability.
	agent := filepath.Join(dir, "fake-agent")
	os.WriteFile(filepath.Join(dir, "runners", "fake.yaml"), []byte(`name: fake
prompt_via: stdin
custom_program: true
command: [`+agent+`, "{@resume}"]
output: {format: json, text: result, session: session_id, cost: total_cost_usd}
options:
  resume: [--resume, "{session}"]
`), 0o644)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return string(b)
	}
	if read("args.1") != "\n" || read("received.1") != "original prompt" {
		t.Errorf("iteration 1: args %q, stdin %q", read("args.1"), read("received.1"))
	}
	for n, base := range map[int]string{2: "sess-1", 3: "sess-2"} {
		args, got := read("args."+strconv.Itoa(n)), read("received."+strconv.Itoa(n))
		if args != "--resume "+base+"\n" {
			t.Errorf("iteration %d args = %q", n, args)
		}
		for _, want := range []string{"The checks failed; fix it.\n\n--- gogol: why iteration " + strconv.Itoa(n-1),
			"check third: failed (exit code 1)", "checked iteration " + strconv.Itoa(n-1)} {
			if !strings.Contains(got, want) {
				t.Errorf("iteration %d stdin lacks %q:\n%s", n, want, got)
			}
		}
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "iteration 3/5, continued") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(logs, "# continued session: sess-2\n# session: sess-3") {
		t.Errorf("logs:\n%s", logs)
	}
}

// A follow-up prompt needs a runner that can continue a session.
func TestFollowupNeedsResume(t *testing.T) {
	t.Parallel()
	dir, wf, _ := loopProject(t, "max_iterations: 5\n    followup_prompt: prompts/do.md")
	_, errOut, code := gogol(t, dir, "validate", wf)
	if code != 2 || !strings.Contains(errOut, `runner "fake" cannot continue a session`) {
		t.Fatalf("%d %q", code, errOut)
	}
}

// A runner that reports the cost of the whole session (cost_scope: session)
// is charged only what each continued iteration added: three iterations of
// a session whose total grows by $0.25 each cost $0.75, not $1.50.
func TestContinuedSessionCostCountedOnce(t *testing.T) {
	t.Parallel()
	dir, wf, state := loopProject(t, "max_iterations: 5\n    followup_prompt: prompts/fix.md")
	os.WriteFile(filepath.Join(dir, "prompts", "fix.md"), []byte("Fix it."), 0o644)
	agent := filepath.Join(dir, "session-agent")
	os.WriteFile(agent, []byte(`#!/bin/sh
cat >/dev/null
case $GOGOL_ITERATION in 1) total=0.25;; 2) total=0.5;; *) total=0.75;; esac
printf '{"result":"done\\n{\\"verdict\\":\\"pass\\",\\"reason\\":\\"ok\\"}","session_id":"s","total_cost_usd":%s}\n' "$total"
`), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "fake.yaml"), []byte(`name: fake
prompt_via: stdin
custom_program: true
command: [`+agent+`, "{@resume}"]
output: {format: json, text: result, session: session_id, cost: total_cost_usd, cost_scope: session}
options:
  resume: [--resume, "{session}"]
`), 0o644)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "Cost:     $0.75") {
		t.Errorf("status should count each iteration's increase once:\n%s", st)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(logs, "# cost: $0.25") {
		t.Errorf("logs of attempt 3:\n%s", logs)
	}
	note, _ := os.ReadFile(filepath.Join(state, "runs", id, "artifacts", "implement", "3", "notes.txt"))
	if !strings.Contains(string(note), "reported $0.75 for the whole session; $0.5 of it was counted") {
		t.Errorf("note of attempt 3: %q", note)
	}
}
