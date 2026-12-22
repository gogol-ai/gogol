//go:build unix

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// reviewProject is agentProject with a read-only reviewer runner "rev": a
// fake program that saves what it was sent outside the project and replies
// with $REVIEW_REPLY (a pass by default); $REVIEW_WRITE names a project
// file it overwrites. The task "implement" edits a.go and is reviewed.
func reviewProject(t *testing.T, git bool) (dir, wf, state, out string) {
	t.Helper()
	dir, _ = agentProject(t)
	out = t.TempDir()
	setenv(t, "REVIEW_OUT", out)
	rev := filepath.Join(dir, "fake-reviewer")
	os.WriteFile(rev, []byte(`#!/bin/sh
cat > "$REVIEW_OUT/received.$GOGOL_ATTEMPT"
echo "$@" > "$REVIEW_OUT/args.$GOGOL_ATTEMPT"
[ -n "$REVIEW_WRITE" ] && echo reviewer > "$PWD/$REVIEW_WRITE"
[ -n "$FAKE_KEYS" ] && echo "reviewer $GOGOL_TASK_ID $GOGOL_IDEMPOTENCY_KEY" >> "$FAKE_KEYS"
reply='{\"verdict\":\"pass\",\"reason\":\"fine\"}'
[ -n "$REVIEW_REPLY" ] && reply=$REVIEW_REPLY
printf '{"result":"%s","session_id":"rev-%s","total_cost_usd":0.25}\n' "$reply" "$GOGOL_ATTEMPT"
`), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "rev.yaml"), []byte(`name: rev
prompt_via: stdin
custom_program: true
command: [`+rev+`, "{@permission_mode}"]
options:
  permission_mode: [--mode, "{permission_mode}"]
permission_modes: [look, edit]
read_only: {permission_modes: [look]}
output: {format: json, text: result, session: session_id, cost: total_cost_usd}
`), 0o644)
	os.WriteFile(filepath.Join(dir, "prompts", "review.md"), []byte("Judge the change."), 0o644)
	if git {
		gitInit(t, dir, map[string]string{"a.go": "package a\n"})
	}
	setenv(t, "FAKE_EDIT", "a.go")
	wf = writeWF(t, dir, `
version: v1
name: reviewed
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    checks: [{name: build, command: "true"}]
    review:
      runner: rev
      prompt: prompts/review.md
      model: m2
      permission_mode: look
`)
	return dir, wf, filepath.Join(dir, "state"), out
}

func TestReviewEndToEnd(t *testing.T) {
	t.Parallel()
	dir, wf, state, out := reviewProject(t, true)
	stdout, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, stdout, errOut)
	}
	id := runID(t, stdout)
	sent, _ := os.ReadFile(filepath.Join(out, "received.1"))
	for _, want := range []string{"Judge the change.", "--- gogol: review facts ---", "check build: passed", "modified a.go", "+cheated"} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("reviewer was not sent %q:\n%s", want, sent)
		}
	}
	if args, _ := os.ReadFile(filepath.Join(out, "args.1")); strings.TrimSpace(string(args)) != "--mode look" {
		t.Errorf("reviewer args = %q", args)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "review pass (rev m2)") || !strings.Contains(l, "$0.50+$0.25") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	for _, want := range []string{"# review: pass: fine", "# review runner: rev m2", "# review session: rev-1",
		"# review cost: ", "# review tree: sha256 ", "# review diff: ", "paths, ", "==> review stdout <=="} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
}

// A reviewer's fail and a reviewer that writes are shown as such; a
// reviewer's "human" waits for a person with its reason.
func TestReviewVerdictsInStatus(t *testing.T) {
	t.Parallel()
	dir, wf, state, _ := reviewProject(t, true)
	setenv(t, "REVIEW_REPLY", `{\"verdict\":\"human\",\"reason\":\"schema change\"}`)
	stdout, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, stdout, errOut)
	}
	id := runID(t, stdout)
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "review: schema change") || !strings.Contains(l, "review human (rev m2)") {
		t.Errorf("status: %s", l)
	}

	setenv(t, "REVIEW_REPLY", "")
	setenv(t, "REVIEW_WRITE", "a.go")
	stdout, _, code = gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, stdout)
	}
	id = runID(t, stdout)
	if got, _ := os.ReadFile(filepath.Join(dir, "a.go")); string(got) != "cheated\n" {
		t.Errorf("a.go = %q, want the worker's version back", got)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "violation by the reviewer (1 path)") || !strings.Contains(l, "review violation") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(logs, "# review violation: a.go: modified, changed by the reviewer, restored") {
		t.Errorf("logs:\n%s", logs)
	}
}

func TestReviewNeedsGitWorkTree(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir, wf, state, _ := reviewProject(t, false)
	stdout, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "implement" has a review, which needs the working directory to be a git work tree`) {
		t.Fatalf("%d\n%s\n%s", code, stdout, errOut)
	}
}

// validate reports a reviewer whose runner or mode could write.
func TestValidateReviewRunner(t *testing.T) {
	t.Parallel()
	dir, wf, _, _ := reviewProject(t, false)
	body, _ := os.ReadFile(wf)
	os.WriteFile(wf, []byte(strings.Replace(string(body), "permission_mode: look", "permission_mode: edit", 1)), 0o644)
	_, errOut, code := gogol(t, dir, "validate", wf)
	if code != 2 || !strings.Contains(errOut, `review: permission_mode "edit" can change files`) {
		t.Fatalf("%d %q", code, errOut)
	}
	os.WriteFile(wf, []byte(strings.Replace(string(body), "runner: rev", "runner: fake", 1)), 0o644)
	_, errOut, code = gogol(t, dir, "validate", wf)
	if code != 2 || !strings.Contains(errOut, `runner "fake" declares no read_only`) {
		t.Fatalf("%d %q", code, errOut)
	}
}
