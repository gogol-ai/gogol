//go:build unix

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitInit makes dir a git repository holding files.
func gitInit(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	for p, c := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "t@example.com"}, {"config", "user.name", "t"}, {"add", "-A"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// guardedLoop is a loop project whose task protects tests/**, in a git
// repository, with an agent that edits tests/parse_test.go in iteration 1.
func guardedLoop(t *testing.T) (dir, wf, state string) {
	t.Helper()
	dir, wf, state = loopProject(t, "max_iterations: 5\n    protected_files: [\"tests/**\"]")
	gitInit(t, dir, map[string]string{"tests/parse_test.go": "orig"})
	setenv(t, "FAKE_EDIT", "tests/parse_test.go")
	return dir, wf, state
}

// A loop whose agent edits the protected test in iteration 1: the file is
// put back, the checks do not run, the task fails with class violation and
// no second iteration starts; status and logs name the path.
func TestAgentEditsProtectedTest(t *testing.T) {
	t.Parallel()
	dir, wf, state := guardedLoop(t)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if got, _ := os.ReadFile(filepath.Join(dir, "tests", "parse_test.go")); string(got) != "orig" {
		t.Errorf("tests/parse_test.go = %q, want it restored", got)
	}
	if l := statusLine(t, dir, state, id, "implement"); !strings.Contains(l, "failed") || !strings.Contains(l, "violation (1 path)") {
		t.Errorf("status: %s", l)
	}
	if l := statusLine(t, dir, state, id, "ship"); !strings.Contains(l, "blocked") {
		t.Errorf("status: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	for _, want := range []string{"attempt 1: failed (exit code 0): violation (1 path)", "# write violation: tests/parse_test.go: modified, protected, restored"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "check third") {
		t.Errorf("a check ran after the violation:\n%s", logs)
	}
	if _, err := os.Stat(filepath.Join(dir, "received.2")); err == nil {
		t.Error("a second iteration started")
	}
	if notes, _ := filepath.Glob(filepath.Join(state, "runs", id, "artifacts", "implement", "notes", "checks", "*")); len(notes) != 0 {
		t.Errorf("check notes written: %v", notes)
	}

	// The operator decides: --retry runs one new guarded attempt (the agent
	// leaves the test alone this time; its check still fails in iteration 1).
	setenv(t, "FAKE_EDIT", "")
	out, errOut, code = gogol(t, dir, "resume", id, "--retry", "implement", "--state-dir", state)
	if code != 1 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "received.2")); err != nil {
		t.Errorf("the retried attempt did not run: %v", err)
	}
	if l := statusLine(t, dir, state, id, "implement"); strings.Contains(l, "violation") {
		t.Errorf("status after a clean retry: %s", l)
	}
}

func TestGuardedWorkflowNeedsGitWorkTree(t *testing.T) {
	t.Parallel()
	dir, wf, state := loopProject(t, "max_iterations: 3\n    protected_files: [\"tests/**\"]")
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "implement"`) || !strings.Contains(errOut, "git work tree") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if strings.Contains(out, "started") {
		t.Errorf("a run started:\n%s", out)
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("state created for a refused run")
	}

	// Without git on PATH the run is refused too, in a repository.
	gitInit(t, dir, nil)
	setenv(t, "PATH", t.TempDir())
	_, errOut, code = gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "git is not on PATH") || !strings.Contains(errOut, `task "implement"`) {
		t.Fatalf("%d %q", code, errOut)
	}
}

// resume refuses as well when the run's working directory has stopped being
// a git work tree.
func TestResumeGuardedNeedsGitWorkTree(t *testing.T) {
	t.Parallel()
	dir, wf, state := guardedLoop(t)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := runID(t, out)
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	_, errOut, code := gogol(t, dir, "resume", id, "--retry", "implement", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, `task "implement"`) || !strings.Contains(errOut, "git work tree") {
		t.Fatalf("%d %q", code, errOut)
	}
}

func TestUnprotectedLoopWarning(t *testing.T) {
	t.Parallel()
	dir, wf, _ := loopProject(t, "max_iterations: 3")
	_, errOut, code := gogol(t, dir, "validate", wf)
	if code != 0 || !strings.Contains(errOut, `task "implement": max_iterations 3 without protected_files: the work can change what its checks run`) {
		t.Fatalf("%d %q", code, errOut)
	}
}
