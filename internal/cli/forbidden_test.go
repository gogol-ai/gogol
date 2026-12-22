//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// forbiddenAgent calls a tool its runner forbids, then would run on and report
// success.
const forbiddenAgent = `#!/bin/sh
cat >/dev/null
echo '{"type":"init","session_id":"s1"}'
echo '{"type":"tool_use","tool_name":"exit_plan_mode","tool_id":"t1"}'
sleep 30
echo '{"type":"message","role":"assistant","content":"done"}'
echo '{"type":"result","status":"success"}'
`

const forbiddenRunner = `name: plan-agent
custom_program: true
command: [plan-agent]
prompt_via: stdin
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}, join: true, restart: {type: tool_result}}
  session: {path: session_id, where: {type: init}}
  error: {path: error.message, where: {type: result}}
  completed: {path: status, where: {type: result}, equals: success}
  forbidden_tools: {path: tool_name, where: {type: tool_use}, names: [exit_plan_mode]}
`

// forbidden-tools: a run whose agent calls a forbidden tool is stopped at
// once and fails as fatal; it is exported with a forbidden_tool end and replayed
// with no agent to a match, ending as recorded.
// forbiddenProject is a committed repository with the workflow plan.yaml
// (one guarded agent task p of the runner plan-agent) and the agent on
// PATH; noAgent takes it off.
func forbiddenProject(t *testing.T, agent string) (dir, state string, noAgent func()) {
	t.Helper()
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	state = t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	bin := filepath.Join(t.TempDir(), "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "plan-agent"), []byte(agent), 0o755)
	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "plan-agent.yaml"), []byte(forbiddenRunner), 0o644)
	os.WriteFile(filepath.Join(dir, "go.md"), []byte("Do the task.\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "plan.yaml"), []byte(`version: v1
name: plan
execution:
  worktree: true
tasks:
  - id: p
    executor: agent
    runner: plan-agent
    prompt: go.md
    protected_files: ["runners/**"]
    rollback: task_start
    max_iterations: 2
    checks: [{name: ok, command: "true"}]
`), 0o644)
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	path := getenv(t, "PATH")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+path)

	return dir, state, func() { setenv(t, "PATH", path) }
}

func TestForbiddenToolCassetteRoundTrip(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := forbiddenProject(t, forbiddenAgent)
	_, cas := recordAndExport(t, dir, state, "plan.yaml", 1)
	rec := fileText(t, filepath.Join(cas, "attempts", "p.1", "recording.json"))
	for _, want := range []string{`"kind": "forbidden_tool"`, `the agent called exit_plan_mode, which its runner forbids`, `"replayable": true`} {
		if !strings.Contains(rec, want) {
			t.Errorf("recording lacks %s:\n%s", want, rec)
		}
	}

	noAgent()
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if !strings.Contains(out, "match the recording") || !strings.Contains(out, "failed (fatal): the agent called exit_plan_mode") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
}

// leakyAgent reports an error quoting a secret and its working directory,
// then calls the forbidden tool.
const leakyAgent = `#!/bin/sh
cat >/dev/null
echo '{"type":"init","session_id":"s1"}'
printf '{"type":"result","status":"error","error":{"message":"token SECRET-TOKEN-4711 in %s"}}\n' "$PWD"
echo '{"type":"tool_use","tool_name":"exit_plan_mode","tool_id":"t1"}'
sleep 30
`

// forbidden-tools: the reason of a forbidden_tool end quotes the agent's
// reply, so export treats it as the logs: --scrub values and the run's
// paths do not reach recording.json, and the replay restores the paths.
func TestForbiddenToolEndScrubbed(t *testing.T) {
	t.Parallel()
	dir, state, noAgent := forbiddenProject(t, leakyAgent)
	out, errOut, code := gogol(t, dir, "run", "plan.yaml", "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	cas := filepath.Join(t.TempDir(), "cas")
	out, errOut, code = gogol(t, dir, "cassette", "export", id, cas, "--state-dir", state, "--scrub", "SECRET-TOKEN-4711")
	if code != 0 || strings.Contains(errOut, "still occurs") {
		t.Fatalf("export: %d\n%s\n%s", code, out, errOut)
	}
	rec := fileText(t, filepath.Join(cas, "attempts", "p.1", "recording.json"))
	if strings.Contains(rec, "SECRET-TOKEN-4711") || strings.Contains(rec, dir) || strings.Contains(rec, state) {
		t.Fatalf("recording.json keeps a scrubbed value or a run path:\n%s", rec)
	}
	if !strings.Contains(rec, "token @@GOGOL_SCRUBBED@@ in @@GOGOL_") {
		t.Errorf("recording.json lacks the scrubbed reason:\n%s", rec)
	}
	noAgent()
	out, errOut, code = gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if !strings.Contains(out, "failed (fatal): the agent called exit_plan_mode") || strings.Contains(out, "@@GOGOL_WORKTREE@@") || !strings.Contains(out, "token @@GOGOL_SCRUBBED@@ in /") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
}
