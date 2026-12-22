//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A loop that rolls back, from the command line.

// rollbackProject is a committed git repository holding examples/rollback.yaml
// as rollback.yaml; the state directory is ignored.
func rollbackProject(t *testing.T) (dir, wf, state string) {
	t.Helper()
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	example, err := os.ReadFile(filepath.Join("..", "..", "examples", "rollback.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	wf = filepath.Join(dir, "rollback.yaml")
	for p, c := range map[string]string{"rollback.yaml": string(example), ".gitignore": "state/\n", "README": "readme\n"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir, wf, filepath.Join(dir, "state")
}

// The example validates without a warning, runs in its worktree, rolls
// iteration 1 back and passes in iteration 2; status, logs and verify say
// so. Run with --no-worktree it does not start.
func TestRollbackExample(t *testing.T) {
	t.Parallel()
	dir, wf, state := rollbackProject(t)
	if out, errOut, code := gogol(t, dir, "validate", wf); code != 0 || errOut != "" {
		t.Fatalf("validate: %d\n%s%s", code, out, errOut)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s%s", code, out, errOut)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	if !strings.Contains(out, "iteration 2/2, rolled back") {
		t.Errorf("status lacks the rollback:\n%s", out)
	}
	wt := worktreeOf(state, id)
	if exists(filepath.Join(wt, "rollback-demo.txt")) {
		t.Error("the debris is still in the worktree")
	}
	logs, _, code := gogol(t, dir, "logs", id, "fix", "--state-dir", state)
	if code != 0 || !strings.Contains(logs, "# rollback: attempt 1 rolled back to the task start (attempt 1, tree ") ||
		!strings.Contains(logs, "removed 1") || !strings.Contains(logs, filepath.Join("rollback", "fix.1", "patch.diff")) {
		t.Errorf("logs: %d\n%s", code, logs)
	}
	if !exists(filepath.Join(state, "runs", id, "rollback", "fix.1", "after", "files", "rollback-demo.txt")) {
		t.Error("no evidence of the debris")
	}
	// Iteration 2 printed the failure note of attempt 1.
	if out := fileText(t, filepath.Join(state, "runs", id, "logs", "fix.2.stdout.log")); !strings.Contains(out, "## attempt 1 (iteration 1): succeeded, class unmet\n") ||
		!strings.Contains(out, "check fixed: failed (exit code 1)\n") {
		t.Errorf("iteration 2 output:\n%s", out)
	}
	v, verr, code := gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || !strings.Contains(v, "rolled back before attempts 2") || strings.Contains(v, "mismatch") {
		t.Errorf("verify: %d\n%s%s", code, v, verr)
	}
	if j, _, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 || !strings.HasPrefix(j, "ok:") {
		t.Errorf("journal: %d\n%s", code, j)
	}

	// A rollback record edited in the state no longer matches its event.
	db := stateDB(t, state)
	exec1(t, db, `UPDATE task_attempts SET rollback = json_set(rollback, '$.restored', 7) WHERE run_id = ? AND rollback IS NOT NULL`, id)
	db.Close()
	if v, _, code := gogol(t, dir, "verify", id, "--state-dir", state); code != 1 || !strings.Contains(v, "restored") {
		t.Errorf("verify of an edited record: %d\n%s", code, v)
	}

	_, errOut, code = gogol(t, dir, "run", wf, "--no-worktree", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "fix" sets rollback: task_start`) || !strings.Contains(errOut, "--worktree") {
		t.Errorf("run --no-worktree: %d %s", code, errOut)
	}
}

// Without a worktree a rollback task is a start error: nothing is created.
// The validate warning is the same rule.
func TestRollbackWithoutWorktreeRefused(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: rb
tasks:
  - {id: fix, executor: shell, command: "true", max_iterations: 2, rollback: task_start, protected_files: [wf.yaml], checks: [{name: t, command: "true"}]}
`)
	git(t, dir, "init", "-q")
	_, errOut, code := gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(errOut, "warning: task \"fix\": rollback: task_start") {
		t.Errorf("validate: %d %s", code, errOut)
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "fix" sets rollback: task_start`) || strings.Contains(out, "started") {
		t.Fatalf("run: %d\n%s%s", code, out, errOut)
	}
	if strings.Count(errOut, "rollback") != 1 {
		t.Errorf("the warning repeats the refusal:\n%s", errOut)
	}
	if exists(filepath.Join(state, "runs")) {
		t.Error("the refused run left state")
	}
}

// A run without a worktree whose stored workflow rolls back (one an edited
// state produced) does not resume, and nothing changes.
func TestRollbackResumeWithoutWorktreeRefused(t *testing.T) {
	t.Parallel()
	dir, wf, state, _ := fixableProject(t)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	db := stateDB(t, state)
	var def string
	if err := db.QueryRow(`SELECT s.definition FROM workflow_snapshots s JOIN workflow_runs r ON r.snapshot_id = s.id WHERE r.id = ?`, id).Scan(&def); err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(def, `"id":"check"`, `"id":"check","rollback":"task_start"`, 1)
	if edited == def {
		t.Fatalf("snapshot not edited: %s", def)
	}
	exec1(t, db, `UPDATE workflow_snapshots SET definition = ? WHERE definition = ?`, edited, def)
	db.Close()
	before, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	_, errOut, code := gogol(t, dir, "resume", id, "--retry", "check", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "check" sets rollback: task_start`) || !strings.Contains(errOut, "no worktree") {
		t.Fatalf("resume: %d %s", code, errOut)
	}
	if after, _, _ := gogol(t, dir, "status", id, "--state-dir", state); after != before {
		t.Errorf("state changed:\n%s\n---\n%s", before, after)
	}
}

// An agent attempt after a rolled-back one gets gogol's record of it after
// its prompt, saved as sent in prompt.md; the failure note is in
// the notes directory; verify and the journal are unaffected by the block.
func TestRollbackAgentGetsEarlierAttempts(t *testing.T) {
	t.Parallel()
	dir, _, state := wtProject(t, "")
	wf := writeWF(t, dir, `
version: v1
name: rb
tasks:
  - id: fix
    executor: agent
    runner: fake
    prompt: prompts/do.md
    max_iterations: 2
    rollback: task_start
    checks: [{name: tests, command: 'echo "FAIL TestParse"; test "$GOGOL_ITERATION" -ge 2'}]
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s%s", code, out, errOut)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	sent := fileText(t, filepath.Join(worktreeOf(state, id), "received.2"))
	saved := fileText(t, filepath.Join(state, "runs", id, "artifacts", "fix", "2", "prompt.md"))
	if sent != saved || !strings.HasPrefix(sent, "original prompt\n\n--- gogol: earlier attempts of this task ---\n") {
		t.Fatalf("sent %q, saved %q", sent, saved)
	}
	for _, want := range []string{"## attempt 1 (iteration 1): succeeded, class unmet\n", "check tests: failed (exit code 1)\n", "FAIL TestParse\n",
		"the changes of attempt 1 were undone: 2 paths (restored 0, removed 2)", "  created received.1\n",
		filepath.Join(state, "runs", id, "artifacts", "fix", "notes") + " holds", "--- end of gogol block ---\n"} {
		if !strings.Contains(sent, want) {
			t.Errorf("block lacks %q:\n%s", want, sent)
		}
	}
	if n := fileText(t, filepath.Join(state, "runs", id, "artifacts", "fix", "notes", "failure", "attempt-1.txt")); !strings.Contains(n, "check tests: failed (exit code 1)\n") {
		t.Errorf("failure note: %q", n)
	}
	v, verr, code := gogol(t, dir, "verify", id, "--workflow", wf, "--state-dir", state)
	if code != 0 || strings.Contains(v, "mismatch") {
		t.Errorf("verify: %d\n%s%s", code, v, verr)
	}
	if j, _, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 || !strings.HasPrefix(j, "ok:") {
		t.Errorf("journal: %d\n%s", code, j)
	}
}
