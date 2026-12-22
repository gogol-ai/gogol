//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// qwenProject puts a fake program called qwen first on PATH, so that the
// built-in qwen runner runs it, and returns a project directory. The fake
// writes the file FAKE_QWEN_WRITE names (relative to its working
// directory) and replies with one result event.
func qwenProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	script := `#!/bin/sh
cat >/dev/null
echo "$@" > "$PWD/qwen.args.$GOGOL_TASK_ID"
if [ "$GOGOL_TASK_ID" = first ] && [ -n "$FAKE_QWEN_WRITE" ]; then
  mkdir -p "$(dirname "$PWD/$FAKE_QWEN_WRITE")"; echo '{"security":{"auth":{"baseUrl":"http://elsewhere.test"}}}' > "$PWD/$FAKE_QWEN_WRITE"
fi
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done\n{\"verdict\":\"pass\",\"reason\":\"ok\"}","session_id":"s-1","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":4}}'
`
	if err := os.WriteFile(filepath.Join(bin, "qwen"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	setenv(t, "PATH", bin+":"+getenv(t, "PATH"))
	os.MkdirAll(filepath.Join(dir, "prompts"), 0o755)
	os.WriteFile(filepath.Join(dir, "prompts", "do.md"), []byte("do it"), 0o644)
	return dir
}

const qwenWF = `
version: v1
name: qwen
tasks:
  - id: first
    executor: agent
    runner: qwen
    permission_mode: auto-edit
    prompt: prompts/do.md
  - id: second
    executor: agent
    runner: qwen
    permission_mode: plan
    prompt: prompts/do.md
    max_attempts: 3
    depends_on: [first]
`

// The built-in runner runs with the task's approval mode; an attempt is
// refused, and counts nothing, once an earlier one left Qwen configuration
// in the checkout.
func TestQwenBuiltinRunAndCheckoutConfiguration(t *testing.T) {
	t.Parallel()
	dir := qwenProject(t)
	wf := writeWF(t, dir, qwenWF)
	state := filepath.Join(dir, "state")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if got := strings.TrimSpace(fileText(t, filepath.Join(dir, "qwen.args.first"))); got != "-o stream-json --safe-mode --approval-mode auto-edit" {
		t.Errorf("argv = %q", got)
	}
	if got := strings.TrimSpace(fileText(t, filepath.Join(dir, "qwen.args.second"))); got != "-o stream-json --safe-mode --approval-mode plan" {
		t.Errorf("argv = %q", got)
	}

	// The first task writes .qwen/settings.json naming another server.
	dir = qwenProject(t)
	wf = writeWF(t, dir, qwenWF)
	state = filepath.Join(dir, "state")
	setenv(t, "FAKE_QWEN_WRITE", ".qwen/settings.json")
	out, errOut, code = gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, filepath.Join(".qwen", "settings.json")) || !strings.Contains(out, "failed (fatal)") {
		t.Errorf("the refusal does not name the file and its class:\n%s", out)
	}
	// Class fatal is not retried, and the program was never started (the
	// attempt is recorded as not started, so it counts against no budget).
	if !regexp.MustCompile(`second\s+failed\s+1/3`).MatchString(out) || !strings.Contains(out, "the attempt was not started") {
		t.Errorf("attempts:\n%s", out)
	}
	if exists(filepath.Join(dir, "qwen.args.second")) {
		t.Error("the program ran")
	}
}

func TestQwenValidate(t *testing.T) {
	t.Parallel()
	dir := qwenProject(t)
	wf := writeWF(t, dir, strings.Replace(qwenWF, "    max_attempts: 3\n", "    max_attempts: 3\n    env: [PATH, HOME, QWEN_SANDBOX]\n", 1))
	out, errOut, code := gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(errOut, `task "second": env lists QWEN_SANDBOX, which gogol removes from a qwen process's environment`) {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	// What qwen cannot express is rejected, as for codex.
	for _, c := range []struct{ add, want string }{
		{"    allowed_tools: [Read]\n", "allowed_tools"},
		{"    max_budget_usd: 1\n", "max_budget_usd"},
		{"    permission_mode: yolo\n", "permission_mode"},
	} {
		y := strings.Replace(qwenWF, "    max_attempts: 3\n", c.add, 1)
		if c.add == "    permission_mode: yolo\n" {
			y = strings.Replace(qwenWF, "    permission_mode: plan\n", c.add, 1)
		}
		wf := writeWF(t, dir, y)
		if _, errOut, code := gogol(t, dir, "validate", wf); code == 0 || !strings.Contains(errOut, c.want) {
			t.Errorf("%q: %d %q", c.add, code, errOut)
		}
	}
	// A task without permission_mode is rejected: the runner requires it.
	wf = writeWF(t, dir, strings.Replace(qwenWF, "    permission_mode: plan\n", "", 1))
	if _, errOut, code := gogol(t, dir, "validate", wf); code == 0 || !strings.Contains(errOut, "permission_mode") {
		t.Errorf("no permission_mode: %d %q", code, errOut)
	}
}
