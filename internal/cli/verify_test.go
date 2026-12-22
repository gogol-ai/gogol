package cli_test

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// waitingProject runs a workflow whose agent asks for a person; "ship"
// depends on it and has a check.
func waitingProject(t *testing.T) (dir, state, id string) {
	t.Helper()
	dir, _ = agentProject(t)
	wf := writeWF(t, dir, `
version: v1
name: review
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    checks:
      - {name: exists, command: "echo checked"}
  - id: ship
    executor: shell
    command: "true"
    depends_on: [implement]
`)
	state = filepath.Join(dir, "state")
	setenv(t, "FAKE_REPLY", `I changed the schema.\n{\"verdict\":\"human\",\"reason\":\"schema change\"}`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "needs_human") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id = regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	return dir, state, id
}

func TestWaitingRunStatusAndApprove(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingProject(t)
	st, _, code := gogol(t, dir, "status", id, "--state-dir", state)
	for _, want := range []string{
		"Status:   needs_human",
		"agent asks for a person: schema change",
		"waits for implement (needs a person)",
		"gogol resume " + id + " --approve <task>",
	} {
		if code != 0 || !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	lg, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(lg, "# verdict: human: schema change") {
		t.Errorf("logs lack the verdict:\n%s", lg)
	}

	out, errOut, code := gogol(t, dir, "resume", id, "--approve", "implement", "--reason", "schema reviewed", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "succeeded") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "approved by operator (verdict: human)") {
		t.Errorf("status after approval:\n%s", st)
	}
	// Found by review: logs kept saying the task needs a person.
	lg, _, _ = gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(lg, "attempt 1: approved by operator (verdict: human)") {
		t.Errorf("logs after approval:\n%s", lg)
	}
}

func TestRejectAndRetryWaitingTask(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingProject(t)
	out, errOut, code := gogol(t, dir, "resume", id, "--reject", "implement", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "failed") {
		t.Fatalf("reject: %d\n%s\n%s", code, out, errOut)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "unmet: rejected by operator (verdict: human)") || !strings.Contains(st, "blocked by implement") {
		t.Errorf("status after rejection:\n%s", st)
	}

	dir, state, id = waitingProject(t)
	setenv(t, "FAKE_REPLY", `fixed\n{\"verdict\":\"pass\",\"reason\":\"migration added\"}`)
	out, errOut, code = gogol(t, dir, "resume", id, "--retry", "implement", "--reason", "add a migration", "--state-dir", state)
	if code != 0 {
		t.Fatalf("retry: %d\n%s\n%s", code, out, errOut)
	}
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "verdict pass (migration added); checks 1/1 passed: exists") {
		t.Errorf("status after retry:\n%s", st)
	}
	lg, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(lg, "==> check exists (passed): echo checked <==\nchecked") {
		t.Errorf("logs lack the check output:\n%s", lg)
	}
}

func TestDecisionUsageErrors(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingProject(t)
	for _, args := range [][]string{
		{"--approve", "implement", "--reject", "implement"},
		{"--approve", "implement", "--retry", "implement"},
		{"--reason", "because"},
	} {
		_, errOut, code := gogol(t, dir, append([]string{"resume", id, "--state-dir", state}, args...)...)
		if code != 2 || !strings.Contains(errOut, "usage") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	// A decision that does not fit the task's state changes nothing.
	out, errOut, code := gogol(t, dir, "resume", id, "--approve", "ship", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "not needs_human") || out != "" {
		t.Errorf("approve pending task: %d %q, stdout %q", code, errOut, out)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "Status:   needs_human") {
		t.Errorf("status changed:\n%s", st)
	}
}

// One run with every way an agent's work can end; then the orchestrator is
// killed while a task waits for a person, and the run is resumed.
func TestEndToEndVerdicts(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	for task, reply := range map[string]string{
		"gives-up":  `{\"verdict\":\"fail\",\"reason\":\"cannot build\"}`,
		"silent":    `all done`,
		"overclaim": `{\"verdict\":\"pass\"}`,
	} {
		os.WriteFile(filepath.Join(dir, "reply."+task), []byte(reply), 0o644)
	}
	agent := "executor: agent, runner: fake, prompt: prompts/do.md"
	wf := writeWF(t, dir, `
version: v1
name: e2e
tasks:
  - {id: good, `+agent+`, checks: [{name: ok, command: "true"}]}
  - {id: gives-up, `+agent+`, max_attempts: 3}
  - {id: overclaim, `+agent+`, checks: [{name: tests, command: "echo FAIL >&2; exit 1"}]}
  - {id: silent, `+agent+`}
  - {id: after, executor: shell, command: "sleep 30", depends_on: [good]}
`)
	state := filepath.Join(dir, "state")
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(line)[1]

	// Wait until the agents are done and "after" is running, then kill the
	// orchestrator.
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
		if regexp.MustCompile(`after\s+running`).MatchString(st) && strings.Contains(st, "silent     needs_human") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not reach the expected point:\n%s", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	for _, re := range []string{
		`good\s+succeeded\s+1/1\s+\S+\s+verdict pass \(ok\); checks 1/1 passed: ok`,
		`gives-up\s+failed\s+1/3\s+\S+\s+unmet: verdict fail: cannot build`,
		`overclaim\s+failed\s+1/1\s+\S+\s+unmet: check "tests" failed \(exit code 1\)`,
		`silent\s+needs_human\s+1/1\s+\S+\s+no verdict on the last line of the reply`,
	} {
		if !regexp.MustCompile(re).MatchString(st) {
			t.Errorf("status lacks %s:\n%s", re, st)
		}
	}
	// The logs header tells how the attempt ended for the task, not only
	// how the program exited.
	if lg, _, _ := gogol(t, dir, "logs", id, "overclaim", "--state-dir", state); !strings.Contains(lg, `failed: unmet: check "tests" failed`) {
		t.Errorf("logs header of overclaim:\n%s", lg)
	}
	if lg, _, _ := gogol(t, dir, "logs", id, "silent", "--state-dir", state); !strings.Contains(lg, "needs a person (verdict: missing)") {
		t.Errorf("logs header of silent:\n%s", lg)
	}
	notes, err := os.ReadFile(filepath.Join(state, "runs", id, "artifacts", "overclaim", "notes", "checks", "attempt-1.txt"))
	if err != nil || !strings.Contains(string(notes), "FAIL") {
		t.Errorf("check notes = %q, %v", notes, err)
	}

	// The killed shell task is interrupted; the waiting task still waits.
	// Both are decided in one resume.
	out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--fail", "after", "--approve", "silent",
		"--reason", "checked by hand", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "Status:   failed") {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !regexp.MustCompile(`silent\s+succeeded`).MatchString(st) || !regexp.MustCompile(`after\s+failed`).MatchString(st) {
		t.Errorf("status after resume:\n%s", st)
	}
}

func TestStatusShowsLoopProgress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, `
version: v1
name: loop
tasks:
  - id: fix
    executor: shell
    command: 'echo "$GOGOL_ITERATION" > iteration'
    max_iterations: 3
    checks:
      - {name: second, command: 'test "$(cat iteration)" -ge 2'}
  - id: stuck
    executor: shell
    command: "true"
    max_iterations: 2
    checks:
      - {name: never, command: "false"}
  - id: plain
    executor: shell
    command: "true"
`)
	state := filepath.Join(dir, "state")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	lines := map[string]string{}
	for _, l := range strings.Split(st, "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			lines[f[0]] = l
		}
	}
	for task, want := range map[string]string{
		"fix":   "iteration 2/3",
		"stuck": `failed after 2 of 2 iterations; unmet: check "never" failed (exit code 1)`,
	} {
		if !strings.Contains(lines[task], want) {
			t.Errorf("status line of %s lacks %q:\n%s", task, want, st)
		}
	}
	if strings.Contains(lines["plain"], "iteration") {
		t.Errorf("task without a loop shows an iteration:\n%s", st)
	}
	if f := strings.Fields(lines["fix"]); len(f) < 3 || f[2] != "2" {
		t.Errorf("attempts of fix: %q", lines["fix"])
	}
}
