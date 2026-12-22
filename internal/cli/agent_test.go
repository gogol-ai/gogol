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

// agentProject writes a project with a fake agent program, a project runner
// "fake" for it, a prompt file and a workflow with one agent task. On its
// first attempt the agent records its pid and hangs; later attempts reply.
func agentProject(t *testing.T) (dir, wf string) {
	t.Helper()
	dir = t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	agent := filepath.Join(dir, "fake-agent")
	script := `#!/bin/sh
cat > "$PWD/received.$GOGOL_ATTEMPT"
echo "$@" > "$PWD/args.$GOGOL_ATTEMPT"
if [ -n "$FAKE_FAIL" ]; then
  echo '{"result":"Failed to authenticate","is_error":true}'; exit 1
fi
if [ "$GOGOL_ATTEMPT" = 1 ] && [ -n "$FAKE_HANG" ]; then
  echo $$ > "$PWD/agent.pid"; touch "$PWD/agent.started"; exec sleep 60
fi
# FAKE_HANG_ITERATION hangs once, in the first attempt of that iteration.
if [ -n "$FAKE_HANG_ITERATION" ] && [ "$GOGOL_ITERATION" = "$FAKE_HANG_ITERATION" ] && [ ! -f "$PWD/agent.started" ]; then
  echo $$ > "$PWD/agent.pid"; touch "$PWD/agent.started"; exec sleep 60
fi
# FAKE_EDIT names a file the agent overwrites in iteration FAKE_EDIT_ITERATION
# (default 1), as an agent making checks pass by editing them would.
if [ -n "$FAKE_EDIT" ] && [ "$GOGOL_ITERATION" = "${FAKE_EDIT_ITERATION:-1}" ]; then
  echo cheated > "$PWD/$FAKE_EDIT"
fi
# FAKE_EDIT_TASK names a file the agent overwrites with its task's id.
if [ -n "$FAKE_EDIT_TASK" ]; then
  echo "$GOGOL_TASK_ID" > "$PWD/$FAKE_EDIT_TASK"
fi
# FAKE_WRITE names a path the agent tries to write, as one writing outside
# its working directory would; the outcome is a file in the project.
if [ -n "$FAKE_WRITE" ]; then
  if (echo x > "$FAKE_WRITE") 2>/dev/null; then touch "$PWD/write.ok"; else touch "$PWD/write.denied"; fi
fi
# FAKE_READ names files the agent tries to read; what it got is in read.out.
[ -n "$FAKE_READ" ] && cat $FAKE_READ > "$PWD/read.out" 2>/dev/null
# FAKE_KEYS names a file the agent appends its idempotency key to.
[ -n "$FAKE_KEYS" ] && echo "agent $GOGOL_TASK_ID $GOGOL_IDEMPOTENCY_KEY" >> "$FAKE_KEYS"
# FAKE_REPLY is the reply text as a JSON string body; by default it ends
# with a pass verdict.
# A file reply.<task> in the project overrides it for one task.
[ -f "$PWD/reply.$GOGOL_TASK_ID" ] && FAKE_REPLY=$(cat "$PWD/reply.$GOGOL_TASK_ID")
reply=${FAKE_REPLY:-'done\n{\"verdict\":\"pass\",\"reason\":\"ok\"}'}
# A file nocost.<task>.<attempt> makes that attempt report no cost.
cost='"total_cost_usd":0.5,'
[ -f "$PWD/nocost.$GOGOL_TASK_ID.$GOGOL_ATTEMPT" ] && cost=
printf '{"result":"%s","session_id":"sess-%s",%s"permission_denials":%s}\n' "$reply" "$GOGOL_ATTEMPT" "$cost" "${FAKE_DENIALS:-[]}"
`
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "fake.yaml"), []byte(`name: fake
prompt_via: stdin
custom_program: true
command: [`+agent+`, "{@budget}"]
options:
  budget: [--max-budget-usd, "{budget}"]
output: {format: json, text: result, session: session_id, cost: total_cost_usd, error: is_error,
  denials: {path: permission_denials, name: tool_name, detail: [tool_input.command, tool_input.file_path]}}
`), 0o644)
	os.MkdirAll(filepath.Join(dir, "prompts"), 0o755)
	os.WriteFile(filepath.Join(dir, "prompts", "do.md"), []byte("original prompt"), 0o644)
	wf = writeWF(t, dir, `
version: v1
name: agents
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    max_attempts: 2
`)
	return dir, wf
}

func TestValidateAgentWorkflow(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	out, errOut, code := gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(out, "OK") || errOut != "gogol: warning: task \"implement\": runner \"fake\" is a project runner ("+
		filepath.Join(dir, "runners", "fake.yaml")+"), which an agent editing the project could change; check it grants no more than you expect\n"+
		"gogol: warning: task \"implement\": runner \"fake\" runs \""+filepath.Join(dir, "fake-agent")+"\", a program whose flags gogol does not know (custom_program); check it grants no more than the task states\n"+
		"gogol: warning: task \"implement\": agent task has no checks; nothing verifies its work\n" {
		t.Fatalf("%d %q %q", code, out, errOut)
	}

	// verdict: none warns too; with checks only that warning remains, and
	// run prints the same warnings before starting.
	os.WriteFile(wf, []byte("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: fake, prompt: prompts/do.md, verdict: none, checks: [{name: t, command: \"true\"}]}\n"), 0o644)
	out, errOut, code = gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(out, "OK") || strings.Contains(errOut, "no checks") ||
		!strings.Contains(errOut, `warning: task "a": verdict: none`) {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	_, errOut, _ = gogol(t, dir, "run", wf, "--state-dir", filepath.Join(dir, "state"))
	if !strings.Contains(errOut, `warning: task "a": verdict: none`) {
		t.Fatalf("run did not print the warning: %q", errOut)
	}

	os.WriteFile(wf, []byte("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: nosuch, prompt: nope.md}\n"), 0o644)
	_, errOut, code = gogol(t, dir, "validate", wf)
	if code != 2 || !strings.Contains(errOut, `unknown runner "nosuch"`) || !strings.Contains(errOut, "nope.md") {
		t.Fatalf("%d %q", code, errOut)
	}

	os.WriteFile(wf, []byte("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: codex, prompt: prompts/do.md, effort: high, permission_mode: read-only}\n"), 0o644)
	_, errOut, code = gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(errOut, "warning") || !strings.Contains(errOut, "does not support effort") {
		t.Fatalf("%d %q", code, errOut)
	}
}

func TestAgentRunRecordsSessionAndCost(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "received.1")); string(got) != "original prompt" {
		t.Fatalf("prompt received = %q", got)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "$0.50") {
		t.Errorf("status should show cost:\n%s", st)
	}
	lg, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(lg, "sess-1") || !strings.Contains(lg, "reply.md") {
		t.Errorf("logs should show session and artifacts:\n%s", lg)
	}
}

// The snapshot freezes runner and prompt; an agent process that outlived its
// orchestrator is detected like a shell task's.
func TestAgentResumeUsesSnapshotAndDetectsOrphan(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	cmd.Env = append(childEnv(t), "FAKE_HANG=1")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(line)[1]
	waitFile(t, filepath.Join(dir, "agent.started"))
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(dir, "agent.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = cmd.Process.Kill()
	})
	_ = cmd.Process.Kill() // the orchestrator dies, the agent keeps running
	_ = cmd.Wait()

	_, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 1 || !strings.Contains(errOut, "still running") {
		t.Fatalf("resume over live agent: %d %q", code, errOut)
	}
	if _, _, code = gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state); code != 1 {
		t.Fatalf("resume --kill-orphans: %d", code)
	}

	// Change everything on disk; the run must not notice.
	os.WriteFile(filepath.Join(dir, "prompts", "do.md"), []byte("EDITED prompt"), 0o644)
	os.Remove(filepath.Join(dir, "runners", "fake.yaml"))

	out, errOut, code := gogol(t, dir, "resume", id, "--retry", "implement", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume --retry: %d\n%s\n%s", code, out, errOut)
	}
	// The snapshot's prompt, then what gogol recorded of the interrupted
	// attempt.
	got, _ := os.ReadFile(filepath.Join(dir, "received.2"))
	if !strings.HasPrefix(string(got), "original prompt\n\n--- gogol: earlier attempts of this task ---\n") ||
		!strings.Contains(string(got), "## attempt 1 (iteration 1): unknown\ninterrupted") {
		t.Fatalf("attempt 2 received %q, want the snapshot prompt and the earlier-attempts block", got)
	}
}

func TestRunnersCommand(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	setenv(t, "PATH", "/usr/bin:/bin") // neither claude nor codex installed
	os.WriteFile(filepath.Join(dir, "runners", "claude.yaml"), []byte("name: claude\ncustom_program: true\ncommand: [my-claude, \"{prompt}\"]\noutput: {format: text}\n"), 0o644)
	out, errOut, code := gogol(t, dir, "runners", "--workflow", wf)
	if code != 0 {
		t.Fatalf("%d %q", code, errOut)
	}
	for _, re := range []string{
		`claude\s+project\s+my-claude \(not installed\)\s+-\s+-\s+-\s+-\s+\S+claude\.yaml \(shadows builtin:claude\)`,
		`codex\s+builtin\s+codex \(not installed\)\s+model,permission_mode,resume\s+modes=read-only\s+-\s+0\.175\.0\s+builtin:codex`,
		`fake\s+project\s+\S+fake-agent\s+budget\s+-\s+-\s`,
	} {
		if !regexp.MustCompile(re).MatchString(out) {
			t.Errorf("missing %s in:\n%s", re, out)
		}
	}

	xdg := filepath.Join(dir, "xdg", "gogol", "runners")
	os.MkdirAll(xdg, 0o755)
	os.WriteFile(filepath.Join(xdg, "broken.yaml"), []byte("name: broken\nbogus: true\n"), 0o644)
	out, errOut, code = gogol(t, dir, "runners")
	if code != 1 || !regexp.MustCompile(`broken\s+user\s+-\s+-\s+-\s+-\s+-\s+\S+broken\.yaml: ERROR`).MatchString(out) {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	// The built-in claude runner is metered while it runs; codex is not.
	if !regexp.MustCompile(`(?m)^claude\s+builtin\s+.*\s+yes\s+2\.1\.341\s+builtin:claude$`).MatchString(out) ||
		!regexp.MustCompile(`(?m)^codex\s+builtin\s+.*modes=read-only\s+-\s+0\.175\.0\s+builtin:codex$`).MatchString(out) {
		t.Errorf("live usage column:\n%s", out)
	}
}

func TestAgentFailureShowsRunnerMessage(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	setenv(t, "FAKE_FAIL", "1")
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", filepath.Join(dir, "state"))
	if code != 1 || !strings.Contains(out, "Failed to authenticate") || !strings.Contains(out, "exit code 1") {
		t.Fatalf("%d\n%s", code, out)
	}
	// No typed signal: class unknown, so max_attempts 2 does not retry it.
	if !strings.Contains(out, "failed (unknown)") || !regexp.MustCompile(`implement\s+failed\s+1/2`).MatchString(out) {
		t.Fatalf("class or attempts missing:\n%s", out)
	}
}

// Actions the agent was refused are shown in status (briefly) and logs (in
// full), so a person can see that the workflow allowed too little.
func TestPermissionDenialsReported(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	setenv(t, "FAKE_DENIALS", `[{"tool_name":"Bash","tool_input":{"command":"touch ran.txt"}},{"tool_name":"Write","tool_input":{"file_path":"/w/out.txt","content":"x"}},{"tool_name":"WebFetch","tool_input":{}}]`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "3 denied: Bash: touch ran.txt; Write: /w/out.txt; ...") {
		t.Errorf("status lacks the denials:\n%s", st)
	}
	lg, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	for _, want := range []string{"# permission denied: Bash: touch ran.txt", "# permission denied: Write: /w/out.txt", "# permission denied: WebFetch\n"} {
		if !strings.Contains(lg, want) {
			t.Errorf("logs lack %q:\n%s", want, lg)
		}
	}
	// No denials: nothing is shown.
	setenv(t, "FAKE_DENIALS", "[]")
	out, _, _ = gogol(t, dir, "run", wf, "--state-dir", state)
	id = regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "denied") {
		t.Errorf("status shows denials for none:\n%s", st)
	}
}

// Found by review (eighth round): the logs header printed the agent's
// verdict reason unescaped, so it could send terminal control sequences.
func TestLogsHeaderEscapesAgentText(t *testing.T) {
	t.Parallel()
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	setenv(t, "FAKE_REPLY", `no\n{\"verdict\":\"fail\",\"reason\":\"x\\u001b]52;c;ZXZpbA==\\u0007y\"}`)
	out, errOut, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	m := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("%s\n%s", out, errOut)
	}
	lg, _, _ := gogol(t, dir, "logs", m[1], "implement", "--state-dir", state)
	header, _, _ := strings.Cut(lg, "\n")
	if strings.ContainsAny(lg, "\x1b\x07") || !strings.Contains(header, `x\x1b]52`) {
		t.Errorf("logs not escaped:\n%q", lg)
	}
}

// Found by review (ninth round): a run cancelled while another task waited
// for a person showed needs_human, and the hint that cancelled tasks run
// again on any resume (and how to avoid it) was not printed.
func TestCancelHintWithTaskAwaitingPerson(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	started := filepath.Join(dir, "deploy.started")
	wf := writeWF(t, dir, `
version: v1
name: mixed
execution: {max_parallel: 2}
tasks:
  - {id: review, executor: agent, runner: fake, prompt: prompts/do.md}
  - {id: deploy, executor: shell, command: "touch `+started+`; exec sleep 60"}
`)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	cmd := command(t, binary, "run", wf, "--state-dir", state)
	cmd.Dir = dir
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(started)
		st, _, _ := gogol(t, dir, "list", "--state-dir", state)
		id := regexp.MustCompile(`(?m)^(\S+)\s`).FindAllStringSubmatch(st, -1)
		if err == nil && len(id) > 1 {
			if s, _, _ := gogol(t, dir, "status", id[1][1], "--state-dir", state); strings.Contains(s, "needs_human") {
				break
			}
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("the agent task did not reach needs_human")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cmd.Process.Signal(syscall.SIGTERM)
	cmd.Wait()
	if !regexp.MustCompile(`Status:\s+needs_human`).MatchString(out.String()) || !strings.Contains(out.String(), "Cancelled tasks run again on any resume") {
		t.Errorf("no cancel hint:\n%s", out.String())
	}
}

// Found by review (ninth round): resuming a finished run exited 1, not 2
// (a decision that does not fit the run).
func TestResumeFinishedRunIsUsageError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if _, errOut, code := gogol(t, dir, "resume", id, "--retry", "a", "--state-dir", state); code != 2 || !strings.Contains(errOut, "is succeeded") {
		t.Errorf("resume of a succeeded run: %d\n%s", code, errOut)
	}
}

// Found by review (ninth round): status explained only a direct wait on a
// task that needs a person, and the same task given twice to one flag was
// reported as two different decisions.
func TestStatusShowsTransitiveWait(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: chain
tasks:
  - {id: review, executor: agent, runner: fake, prompt: prompts/do.md}
  - {id: mid, executor: shell, depends_on: [review], command: "true"}
  - {id: last, executor: shell, depends_on: [mid], command: "true"}
`)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	if !regexp.MustCompile(`last\s+pending.*waits for review \(needs a person\)`).MatchString(out) {
		t.Errorf("no transitive wait:\n%s", out)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if _, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--approve", "review", "--state-dir", state); code != 2 || !strings.Contains(errOut, "given to --approve twice") {
		t.Errorf("duplicate flag: %d\n%s", code, errOut)
	}
}

// Found by review (eleventh round): an approved task's checks never ran,
// and status did not say so; --retry gave no hint that edits to the
// workflow file are not used.
func TestApproveSaysChecksNotRun(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: ap
tasks:
  - {id: a, executor: agent, runner: fake, prompt: prompts/do.md, checks: [{name: c, command: "true"}]}
`)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	out, _, _ = gogol(t, dir, "resume", id, "--approve", "a", "--state-dir", state)
	if !strings.Contains(out, "approved by operator (verdict: human); checks not run") {
		t.Errorf("no checks-not-run note:\n%s", out)
	}
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"fail\",\"reason\":\"no\"}`)
	out, _, _ = gogol(t, dir, "run", wf, "--state-dir", state)
	id = regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if _, errOut, _ := gogol(t, dir, "resume", id, "--retry", "a", "--state-dir", state); !strings.Contains(errOut, "edits to the workflow file") {
		t.Errorf("no note on --retry:\n%s", errOut)
	}
}
