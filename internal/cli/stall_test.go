//go:build unix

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
	"time"
)

// stallProject writes a project with a fake agent whose first attempt of a
// task writes one line and then hangs silently, and a codex-shaped project
// runner "fake" that declares progress: output.
func stallProject(t *testing.T, tasks string) (dir, wf, state string) {
	t.Helper()
	dir = t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	agent := filepath.Join(dir, "fake-agent")
	script := `#!/bin/sh
cat >/dev/null
if [ "$GOGOL_ATTEMPT" = 1 ]; then
  echo '{"type":"thread.started","thread_id":"t-1"}'
  echo $$ > "$PWD/agent.$GOGOL_TASK_ID.pid"
  exec sleep 120
fi
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"done\n{\"verdict\":\"pass\"}"}}'
`
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "fake.yaml"), []byte(`name: fake
prompt_via: stdin
custom_program: true
command: [`+agent+`]
progress: output
output:
  format: jsonl
  text: {path: item.text, where: {type: item.completed, item.type: agent_message}}
  session: {path: thread_id, where: {type: thread.started}}
`), 0o644)
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("work"), 0o644)
	wf = writeWF(t, dir, "version: v1\nname: stalls\nexecution: {max_parallel: 4}\ntasks:\n"+tasks)
	t.Cleanup(func() {
		pids, _ := filepath.Glob(filepath.Join(dir, "agent.*.pid"))
		for _, p := range pids {
			if b, err := os.ReadFile(p); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	return dir, wf, filepath.Join(dir, "state")
}

const stallTask = "executor: agent, runner: fake, prompt: p.md, timeout: 1m, stall_timeout: 10s"

// A silent first attempt is stopped after its stall_timeout, well before
// its timeout, and retried; status and logs show the stall.
func TestStallEndToEnd(t *testing.T) {
	t.Parallel()
	dir, wf, state := stallProject(t, `
  - {id: retried, `+stallTask+`, max_attempts: 2, retry_delay: 1ms}
  - {id: once, `+stallTask+`, max_attempts: 1}
  - {id: waiting, `+stallTask+`, max_attempts: 3, retry_delay: 1h}
`)
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	stdout, _ := cmd.StdoutPipe()
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id := runID(t, line)

	// Wait until the stalls have been handled: retried succeeded, once
	// failed, waiting waits an hour for its retry.
	var st string
	for deadline := time.Now().Add(45 * time.Second); ; {
		st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
		if regexp.MustCompile(`retried\s+succeeded`).MatchString(st) && regexp.MustCompile(`once\s+failed`).MatchString(st) &&
			regexp.MustCompile(`waiting\s+retry_waiting`).MatchString(st) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stalls not handled in time:\n%s", st)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if d := time.Since(start); d > 40*time.Second {
		t.Errorf("stalls took %v; the timeout is 1m", d)
	}
	if l := statusLine(t, dir, state, id, "once"); !strings.Contains(l, "stalled: no output for 10s (stall_timeout)") {
		t.Errorf("once: %s", l)
	}
	if l := statusLine(t, dir, state, id, "waiting"); !strings.Contains(l, "stalled: no output for 10s (stall_timeout)") || !strings.Contains(l, "retry at") {
		t.Errorf("waiting: %s", l)
	}
	lg, _, _ := gogol(t, dir, "logs", id, "once", "--state-dir", state)
	before, stallLine := strings.Index(lg, "thread.started"), strings.Index(lg, "gogol: no output for ")
	if before < 0 || stallLine < before || !strings.Contains(lg, "stopped as stalled (stall_timeout 10s)") {
		t.Errorf("logs of a stalled attempt:\n%s", lg)
	}
}

// stall_timeout needs a runner that declares progress: a project runner
// shadowing claude with JSON output does not; the built-in claude does.
func TestValidateStallTimeoutRunner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("work"), 0o644)
	wf := writeWF(t, dir, `version: v1
name: x
tasks:
  - {id: a, executor: agent, runner: claude, prompt: p.md, allowed_tools: [Read], timeout: 1h, stall_timeout: 10m}
`)
	if out, errOut, code := gogol(t, dir, "validate", wf); code != 0 {
		t.Fatalf("built-in claude: %d\n%s\n%s", code, out, errOut)
	}
	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "claude.yaml"), []byte(`name: claude
prompt_via: stdin
command: [claude, -p, --restricted, --strict-mcp-config, --output-format, json, "{@tools}"]
options:
  tools: [--tools, "{tool_names}", --allowedTools, "{tools}"]
output: {format: json, text: result}
`), 0o644)
	_, errOut, code := gogol(t, dir, "validate", wf)
	if code == 0 || !strings.Contains(errOut, `runner "claude" declares no progress signal`) {
		t.Fatalf("json claude: %d %q", code, errOut)
	}
}

// An orchestrator that dies during a silent attempt leaves it to recovery:
// it is reconciled as unknown, not recorded as stalled.
func TestStallClockDiesWithOrchestrator(t *testing.T) {
	t.Parallel()
	dir, wf, state := stallProject(t, `
  - {id: silent, `+stallTask+`, max_attempts: 2}
`)
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id := runID(t, line)
	waitFile(t, filepath.Join(dir, "agent.silent.pid"))
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	out, _, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code != 1 || !regexp.MustCompile(`silent\s+interrupted`).MatchString(out) {
		t.Fatalf("resume --kill-orphans: %d\n%s", code, out)
	}
	if l := statusLine(t, dir, state, id, "silent"); strings.Contains(l, "stalled") || !strings.Contains(l, "unknown") {
		t.Errorf("an interrupted attempt: %s", l)
	}
}
