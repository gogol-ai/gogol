//go:build unix

package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gogol-ai/gogol/internal/rundir"
)

const givenID = "20261215-101500-ab12cd"

// shellRepo is a committed git repository with a shell workflow that
// changes a tracked file; the state directory is outside it.
func shellRepo(t *testing.T) (dir, state string) {
	t.Helper()
	isolateGit(t)
	dir = t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	state = filepath.Join(t.TempDir(), "state")
	for p, c := range map[string]string{
		"a.txt": "orig\n",
		"wf.yaml": `
version: v1
name: sh
tasks:
  - id: change
    executor: shell
    command: 'echo changed > a.txt'
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir, state
}

func TestRunWithGivenID(t *testing.T) {
	t.Parallel()
	dir, state := shellRepo(t)
	out, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--worktree", "--run-id", givenID, "wf.yaml")
	if code != 0 {
		t.Fatalf("run: code %d\n%s%s", code, out, errOut)
	}
	list, _, _ := gogol(t, dir, "list", "--state-dir", state)
	if !strings.Contains(list, givenID) {
		t.Fatalf("list does not show the given id:\n%s", list)
	}
	if !hasBranch(t, dir, "gogol/"+givenID) {
		t.Fatal("the run's branch is not named after the given id")
	}
}

func TestRunGivenIDRefusals(t *testing.T) {
	t.Parallel()
	t.Run("malformed", func(t *testing.T) {
		dir, state := shellRepo(t)
		_, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--run-id", "my-run", "wf.yaml")
		if code != 2 || !strings.Contains(errOut, "form of a run id") {
			t.Fatalf("code %d: %s", code, errOut)
		}
		if exists(state) {
			t.Fatal("a state directory was created for a malformed id")
		}
	})
	t.Run("taken", func(t *testing.T) {
		dir, state := shellRepo(t)
		if _, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--run-id", givenID, "wf.yaml"); code != 0 {
			t.Fatalf("first run: %d %s", code, errOut)
		}
		before, _, _ := gogol(t, dir, "status", "--state-dir", state, givenID)
		_, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--run-id", givenID, "wf.yaml")
		if code != 2 || !strings.Contains(errOut, "no run was created") {
			t.Fatalf("code %d: %s", code, errOut)
		}
		after, _, _ := gogol(t, dir, "status", "--state-dir", state, givenID)
		if before != after {
			t.Fatalf("the existing run changed:\n%s\n---\n%s", before, after)
		}
	})
	t.Run("leftover branch", func(t *testing.T) {
		dir, state := shellRepo(t)
		git(t, dir, "branch", "gogol/"+givenID)
		_, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--worktree", "--run-id", givenID, "wf.yaml")
		if code != 2 || !strings.Contains(errOut, "gogol/"+givenID) {
			t.Fatalf("code %d: %s", code, errOut)
		}
		list, _, _ := gogol(t, dir, "list", "--state-dir", state)
		if strings.Contains(list, givenID) {
			t.Fatalf("a run was created:\n%s", list)
		}
	})
	t.Run("leftover worktree path", func(t *testing.T) {
		dir, state := shellRepo(t)
		if err := os.MkdirAll(worktreeOf(state, givenID), 0o700); err != nil {
			t.Fatal(err)
		}
		_, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--worktree", "--run-id", givenID, "wf.yaml")
		if code != 2 || !strings.Contains(errOut, "worktree path") {
			t.Fatalf("code %d: %s", code, errOut)
		}
		if hasBranch(t, dir, "gogol/"+givenID) {
			t.Fatal("a branch was created")
		}
	})
}

// Two commands given one id: at most one run, and the other exits 2.
func TestRunGivenIDTwiceAtOnce(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"--worktree", "--no-worktree"} {
		t.Run(mode, func(t *testing.T) {
			dir, state := shellRepo(t)
			// Create the state database first, so that both commands meet
			// at the run's id and not at the migration.
			gogol(t, dir, "list", "--state-dir", state)
			codes, stderr := make([]int, 2), make([]bytes.Buffer, 2)
			var wg sync.WaitGroup
			for i := range codes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					cmd := command(t, binary, "run", "--state-dir", state, mode, "--run-id", givenID, "wf.yaml")
					cmd.Dir, cmd.Stderr = dir, &stderr[i]
					err := cmd.Run()
					if ee, ok := err.(*exec.ExitError); ok {
						codes[i] = ee.ExitCode()
					} else if err != nil {
						codes[i] = -1
					}
				}()
			}
			wg.Wait()
			if !(codes[0] == 0 && codes[1] == 2) && !(codes[0] == 2 && codes[1] == 0) {
				t.Fatalf("exit codes %v, want one 0 and one 2\n%s---\n%s", codes, &stderr[0], &stderr[1])
			}
			list, _, _ := gogol(t, dir, "list", "--state-dir", state)
			if n := strings.Count(list, givenID); n != 1 {
				t.Fatalf("%d runs with the id:\n%s", n, list)
			}
		})
	}
}

// A replay is refused in the same way, and leaves no worktree or branch.
func TestReplayGivenIDBeingCreated(t *testing.T) {
	dir, state, _ := replayProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	release, err := rundir.Lock(state, givenID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state, "--run-id", givenID)
	if code != 2 || !strings.Contains(errOut, "--run-id "+givenID+" cannot be used, no run was created: another command is creating the run") {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if list, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(list, givenID) {
		t.Errorf("a run was created:\n%s", list)
	}
	if _, err := os.Stat(filepath.Join(state, "worktrees", givenID)); !os.IsNotExist(err) {
		t.Errorf("the worktree was left: %v", err)
	}
	cmd := exec.Command("git", "branch", "--list", "gogol/"+givenID)
	cmd.Dir = dir
	if out, err := cmd.Output(); err != nil || len(out) != 0 {
		t.Errorf("the branch was left: %q, %v", out, err)
	}
}

// A command given an id whose run another command is just creating (it holds
// the run's lock, and has not recorded the run yet) exits 2, however long
// the other takes.
func TestRunGivenIDBeingCreated(t *testing.T) {
	t.Parallel()
	dir, state := shellRepo(t)
	gogol(t, dir, "list", "--state-dir", state)
	release, err := rundir.Lock(state, givenID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, errOut, code := gogol(t, dir, "run", "--state-dir", state, "--no-worktree", "--run-id", givenID, "wf.yaml")
	if code != 2 || !strings.Contains(errOut, "--run-id "+givenID+" cannot be used, no run was created") {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if list, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(list, givenID) {
		t.Fatalf("a run was created:\n%s", list)
	}
}
