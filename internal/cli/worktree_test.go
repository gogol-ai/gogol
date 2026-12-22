//go:build unix

package cli_test

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// git runs git in dir, failing the test if it does.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// isolateGit keeps the developer's git configuration out of a test and
// skips it without git.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// TestMain has isolated git from the developer's configuration.
}

// wtProject is an agent project in a committed git repository. Its
// workflow "wf.yaml" has an agent task, then a shell task that rewrites
// the tracked file a.txt and records its directory. The state directory
// and the project's own files are ignored by git, so that the operator's
// checkout is clean before and, when the run stays in its worktree, after.
func wtProject(t *testing.T, execution string) (dir, wf, state string) {
	t.Helper()
	isolateGit(t)
	dir, _ = agentProject(t)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	wf = writeWF(t, dir, `
version: v1
name: wt
`+execution+`tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    max_attempts: 2
    retry_safe: true
  - id: record
    executor: shell
    depends_on: [implement]
    command: 'pwd > pwd.txt; echo changed > a.txt'
`)
	for p, c := range map[string]string{
		".gitignore":          "state/\nxdg/\nrunners/\nprompts/\nfake-agent\nwf.yaml\nagent.*\n",
		"a.txt":               "orig\n",
		"services/api/a.txt":  "orig\n",
		"services/api/b.txt":  "b\n",
		"services/other/c.go": "package other\n",
	} {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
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

func fileText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func worktreeOf(state, id string) string { return filepath.Join(state, "worktrees", id) }

func hasBranch(t *testing.T, dir, branch string) bool {
	t.Helper()
	return exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil
}

// Started in a subdirectory, a run in a worktree changes files only in the
// worktree's same subdirectory; the operator's checkout stays clean; the
// output and status name the worktree, branch and base commit.
func TestWorktreeRunFromSubdirectory(t *testing.T) {
	t.Parallel()
	dir, wf, state := wtProject(t, "")
	base := git(t, dir, "rev-parse", "HEAD")
	sub := filepath.Join(dir, "services", "api")
	out, errOut, code := gogol(t, sub, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	wt := worktreeOf(state, id)
	line := "Worktree: " + wt + " (branch gogol/" + id + " from " + base[:7] + ")"
	if strings.Count(out, line) < 2 { // at the start, and in the final status
		t.Errorf("output lacks %q twice:\n%s", line, out)
	}
	if !strings.Contains(out, "review with: git -C "+wt+" diff "+base) {
		t.Errorf("no review hint:\n%s", out)
	}
	// Tasks ran in the same subdirectory of the worktree.
	if got := strings.TrimSpace(fileText(t, filepath.Join(wt, "services", "api", "pwd.txt"))); filepath.Base(got) != "api" || !strings.HasSuffix(got, filepath.Join(id, "services", "api")) {
		t.Errorf("tasks ran in %q", got)
	}
	if got := fileText(t, filepath.Join(wt, "services", "api", "a.txt")); got != "changed\n" {
		t.Errorf("worktree a.txt = %q", got)
	}
	if !exists(filepath.Join(wt, "services", "api", "received.1")) {
		t.Error("the agent did not run in the worktree subdirectory")
	}
	// The operator's checkout is untouched.
	if got := fileText(t, filepath.Join(sub, "a.txt")); got != "orig\n" {
		t.Errorf("operator's a.txt = %q", got)
	}
	if exists(filepath.Join(sub, "received.1")) || exists(filepath.Join(sub, "pwd.txt")) {
		t.Error("task files appeared in the operator's checkout")
	}
	if st := git(t, dir, "status", "--porcelain"); st != "" {
		t.Errorf("operator's status:\n%s", st)
	}
	// Results stay uncommitted on the branch, which is at the base commit.
	if got := git(t, dir, "rev-parse", "gogol/"+id); got != base {
		t.Errorf("branch at %s, want base %s", got, base)
	}
	if st := git(t, wt, "status", "--porcelain"); !strings.Contains(st, "services/api/a.txt") {
		t.Errorf("worktree status:\n%s", st)
	}
	// status names it, too.
	st, _, _ := gogol(t, sub, "status", id, "--state-dir", state)
	if !strings.Contains(st, line) || strings.Contains(st, "(removed)") {
		t.Errorf("status:\n%s", st)
	}
}

func TestWorktreeSettingAndFlags(t *testing.T) {
	t.Parallel()
	dir, wf, state := wtProject(t, "execution: {worktree: true}\n")

	// The workflow's setting alone.
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if !exists(filepath.Join(worktreeOf(state, id), "received.1")) || exists(filepath.Join(dir, "received.1")) {
		t.Error("run did not use the worktree the workflow asked for")
	}

	// --no-worktree overrides it: nothing is made, the current directory is used.
	out, errOut, code = gogol(t, dir, "run", wf, "--no-worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id = runID(t, out)
	if strings.Contains(out, "Worktree:") || exists(worktreeOf(state, id)) || hasBranch(t, dir, "gogol/"+id) {
		t.Errorf("a worktree was made:\n%s", out)
	}
	if !exists(filepath.Join(dir, "received.1")) || fileText(t, filepath.Join(dir, "a.txt")) != "changed\n" {
		t.Error("run did not use the current directory")
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "Worktree:") {
		t.Errorf("status shows a worktree:\n%s", st)
	}

	// Both flags: usage error, nothing runs.
	before, _, _ := gogol(t, dir, "list", "--state-dir", state)
	_, errOut, code = gogol(t, dir, "run", wf, "--worktree", "--no-worktree", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--worktree") {
		t.Errorf("both flags: %d\n%s", code, errOut)
	}
	if after, _, _ := gogol(t, dir, "list", "--state-dir", state); after != before {
		t.Errorf("a run was created:\n%s", after)
	}
}

func TestWorktreeStartRefusals(t *testing.T) {
	t.Parallel()
	t.Run("tracked change", func(t *testing.T) {
		dir, wf, state := wtProject(t, "")
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("edited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "a.txt") || !strings.Contains(errOut, "HEAD") {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if exists(filepath.Join(state, "worktrees")) || hasBranch(t, dir, "gogol/x") || git(t, dir, "branch", "--list", "gogol/*") != "" {
			t.Error("something was created")
		}
		if l, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(l, "wt ") {
			t.Errorf("a run was created:\n%s", l)
		}
	})
	t.Run("staged change", func(t *testing.T) {
		dir, wf, state := wtProject(t, "")
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("edited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, dir, "add", "a.txt")
		if _, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state); code != 2 || !strings.Contains(errOut, "a.txt") {
			t.Fatalf("%d\n%s", code, errOut)
		}
	})
	t.Run("untracked file warns", func(t *testing.T) {
		dir, wf, state := wtProject(t, "")
		if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
		if code != 0 || !strings.Contains(errOut, "warning") || !strings.Contains(errOut, "notes.md") || !strings.Contains(errOut, "not in the worktree") {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if exists(filepath.Join(worktreeOf(state, runID(t, out)), "notes.md")) {
			t.Error("untracked file is in the worktree")
		}
	})
	t.Run("empty repository", func(t *testing.T) {
		isolateGit(t)
		dir, wf := agentProject(t)
		git(t, dir, "init", "-q")
		_, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", filepath.Join(dir, "state"))
		if code != 2 || !strings.Contains(errOut, "HEAD") {
			t.Fatalf("%d\n%s", code, errOut)
		}
	})
	t.Run("not a repository", func(t *testing.T) {
		isolateGit(t)
		dir, wf := agentProject(t)
		_, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", filepath.Join(dir, "state"))
		if code != 2 || !strings.Contains(errOut, "git work tree") {
			t.Fatalf("%d\n%s", code, errOut)
		}
	})
}

// A run that cannot be created leaves no worktree and no branch behind.
func TestWorktreeRemovedWhenRunCannotStart(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("permissions do not bind root")
	}
	dir, wf, state := wtProject(t, "")
	if err := os.MkdirAll(filepath.Join(state, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(state, "runs"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(state, "runs"), 0o700) })
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if entries, _ := os.ReadDir(filepath.Join(state, "worktrees")); len(entries) != 0 {
		t.Errorf("worktree left behind: %v", entries)
	}
	if b := git(t, dir, "branch", "--list", "gogol/*"); b != "" {
		t.Errorf("branch left behind: %s", b)
	}
	if wl := git(t, dir, "worktree", "list"); strings.Count(wl, "\n") != 0 {
		t.Errorf("worktree still registered:\n%s", wl)
	}
}

// hangingWorktreeRun starts a run in a worktree whose agent hangs in its
// first attempt, and returns the run id once the agent is running. The
// caller kills the orchestrator (kill) or leaves the run active.
func hangingWorktreeRun(t *testing.T, dir, wf, state string) (cmd *exec.Cmd, id string) {
	t.Helper()
	cmd = command(t, binary, "run", wf, "--worktree", "--state-dir", state)
	cmd.Dir = dir
	cmd.Env = append(childEnv(t), "FAKE_HANG=1")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	id = runID(t, line)
	wt := worktreeOf(state, id)
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(wt, "agent.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitFile(t, filepath.Join(wt, "agent.started"))
	return cmd, id
}

// The orchestrator is killed while the agent runs; the resume continues in
// the same worktree, and the operator's checkout stays clean.
func TestWorktreeKilledThenResumed(t *testing.T) {
	t.Parallel()
	dir, wf, state := wtProject(t, "")
	cmd, id := hangingWorktreeRun(t, dir, wf, state)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	wt := worktreeOf(state, id)

	out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if !exists(filepath.Join(wt, "received.2")) || exists(filepath.Join(dir, "received.2")) {
		t.Error("the resumed attempt did not run in the same worktree")
	}
	if got := fileText(t, filepath.Join(wt, "a.txt")); got != "changed\n" {
		t.Errorf("worktree a.txt = %q", got)
	}
	if st := git(t, dir, "status", "--porcelain"); st != "" {
		t.Errorf("operator's status:\n%s", st)
	}
	if !strings.Contains(out, "Worktree: "+wt) {
		t.Errorf("resume output lacks the worktree:\n%s", out)
	}
}

// A resume refuses, changing nothing, when the worktree is gone or is on
// another branch.
func TestResumeChecksWorktree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		break_ func(t *testing.T, dir, wt string)
		want   string
	}{
		{"removed", func(t *testing.T, dir, wt string) { git(t, dir, "worktree", "remove", "--force", wt) }, "does not exist"},
		{"deleted directory", func(t *testing.T, dir, wt string) { os.RemoveAll(wt) }, "does not exist"},
		{"other branch", func(t *testing.T, dir, wt string) { git(t, wt, "checkout", "-q", "-b", "elsewhere") }, "elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, wf, state := wtProject(t, "")
			cmd, id := hangingWorktreeRun(t, dir, wf, state)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			wt := worktreeOf(state, id)
			tc.break_(t, dir, wt)
			before, _, _ := gogol(t, dir, "status", id, "--state-dir", state)

			out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
			if code != 2 {
				t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
			}
			for _, want := range []string{wt, "gogol/" + id, tc.want} {
				if !strings.Contains(errOut, want) {
					t.Errorf("message lacks %q:\n%s", want, errOut)
				}
			}
			if after, _, _ := gogol(t, dir, "status", id, "--state-dir", state); after != before {
				t.Errorf("state changed:\n%s\n---\n%s", before, after)
			}
		})
	}
}

func TestWorktreeRemove(t *testing.T) {
	t.Parallel()
	finished := func(t *testing.T) (dir, state, id, wt string) {
		dir, wf, state := wtProject(t, "")
		out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		id = runID(t, out)
		return dir, state, id, worktreeOf(state, id)
	}

	t.Run("dirty refused then forced", func(t *testing.T) {
		dir, state, id, wt := finished(t)
		out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "uncommitted") || !strings.Contains(errOut, "--force") {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if !exists(wt) || !hasBranch(t, dir, "gogol/"+id) {
			t.Fatal("something was removed")
		}
		out, errOut, code = gogol(t, dir, "worktree", "remove", id, "--force", "--state-dir", state)
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if exists(wt) {
			t.Error("worktree still there")
		}
		// The branch has no commits of its own: it is fully merged, and goes.
		if hasBranch(t, dir, "gogol/"+id) || !strings.Contains(out, "Deleted branch gogol/"+id) {
			t.Errorf("branch: %v\n%s", hasBranch(t, dir, "gogol/"+id), out)
		}
		// The records stay; status says the worktree is removed.
		st, _, code := gogol(t, dir, "status", id, "--state-dir", state)
		if code != 0 || !strings.Contains(st, "(removed)") || !strings.Contains(st, "implement") {
			t.Errorf("status:\n%s", st)
		}
		if git(t, dir, "status", "--porcelain") != "" {
			t.Error("operator's checkout changed")
		}
	})

	t.Run("unmerged branch kept", func(t *testing.T) {
		dir, state, id, wt := finished(t)
		git(t, wt, "add", "-A")
		git(t, wt, "commit", "-q", "-m", "work")
		out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if exists(wt) || !hasBranch(t, dir, "gogol/"+id) || !strings.Contains(out, "Kept branch gogol/"+id) || !strings.Contains(out, "not merged into") || !strings.Contains(out, "git branch -D gogol/"+id) {
			t.Errorf("worktree there: %v, branch: %v\n%s", exists(wt), hasBranch(t, dir, "gogol/"+id), out)
		}
	})

	t.Run("merged branch deleted", func(t *testing.T) {
		dir, state, id, wt := finished(t)
		git(t, wt, "add", "-A")
		git(t, wt, "commit", "-q", "-m", "work")
		git(t, dir, "merge", "-q", "--ff-only", "gogol/"+id) // the operator's merge, not gogol's
		out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state)
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if exists(wt) || hasBranch(t, dir, "gogol/"+id) || !strings.Contains(out, "Deleted branch") {
			t.Errorf("worktree there: %v, branch: %v\n%s", exists(wt), hasBranch(t, dir, "gogol/"+id), out)
		}
	})

	t.Run("active run refused", func(t *testing.T) {
		dir, wf, state := wtProject(t, "")
		_, id := hangingWorktreeRun(t, dir, wf, state)
		out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--force", "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "another gogol process") {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		if !exists(worktreeOf(state, id)) || !hasBranch(t, dir, "gogol/"+id) {
			t.Error("something was removed")
		}
	})

	t.Run("run without a worktree", func(t *testing.T) {
		dir, wf, state := wtProject(t, "")
		out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
		_, errOut, code := gogol(t, dir, "worktree", "remove", runID(t, out), "--state-dir", state)
		if code != 2 || !strings.Contains(errOut, "no worktree") {
			t.Fatalf("%d\n%s", code, errOut)
		}
	})

	t.Run("worktree already gone", func(t *testing.T) {
		dir, state, id, wt := finished(t)
		os.RemoveAll(wt)
		_, errOut, code := gogol(t, dir, "worktree", "remove", id, "--force", "--state-dir", state)
		if code != 1 || !strings.Contains(errOut, "does not exist") || !strings.Contains(errOut, "git worktree prune") {
			t.Fatalf("%d\n%s", code, errOut)
		}
	})

	t.Run("usage", func(t *testing.T) {
		dir, _, state := wtProject(t, "")
		for _, args := range [][]string{{"worktree"}, {"worktree", "add", "x"}, {"worktree", "remove"}} {
			if _, _, code := gogol(t, dir, append(args, "--state-dir", state)...); code != 2 {
				t.Errorf("%v: exit %d, want 2", args, code)
			}
		}
		if out, _, _ := gogol(t, dir, "--help"); !strings.Contains(out, "worktree remove") || !strings.Contains(out, "--worktree") {
			t.Errorf("help lacks the worktree commands:\n%s", out)
		}
	})
}

var _ = regexp.MustCompile
