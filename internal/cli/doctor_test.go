//go:build unix

package cli_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/sandbox"
)

// doctorAgent writes, in a new directory, a workflow with one agent task
// whose runner (runners/mine.yaml) starts program; extra is added to the
// task. It returns the directory and the workflow file.
func doctorAgent(t *testing.T, program, extra string) (dir, wf string) {
	t.Helper()
	dir = t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	if err := os.MkdirAll(filepath.Join(dir, "runners"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := "name: mine\ncustom_program: true\ncommand: [" + program + ", \"{prompt}\"]\noutput: {format: text}\n"
	if err := os.WriteFile(filepath.Join(dir, "runners", "mine.yaml"), []byte(runner), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p.md"), []byte("do it\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wf = writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - id: a\n    executor: agent\n    runner: mine\n    prompt: p.md\n"+extra)
	return dir, wf
}

// fakeProgram puts an executable named name in a new directory and
// returns that directory.
func fakeProgram(t *testing.T, name string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// doctorRepo makes dir a git repository on branch main with one commit
// of what add names. Its identity is in the repository's own config:
// isolateGit hides the user's, and git does not guess one everywhere.
func doctorRepo(t *testing.T, dir, add string) {
	t.Helper()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", add)
	git(t, dir, "commit", "-q", "-m", "init")
}

// reported fails the test unless out has a line of level and area whose
// message contains msg.
func reported(t *testing.T, out, level, area, msg string) {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[0] == level && f[1] == area && strings.Contains(l, msg) {
			return
		}
	}
	t.Errorf("no %s %s line with %q in:\n%s", level, area, msg, out)
}

func TestDoctorReadyCreatesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	state := filepath.Join(t.TempDir(), "state")
	out, errOut, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "ok", "workflow", `"d" is valid (1 tasks`)
	reported(t, out, "ok", "runner", "no agent CLI is needed")
	reported(t, out, "ok", "git", "not needed")
	reported(t, out, "ok", "state", "the run will create it")
	reported(t, out, "ok", "sandbox", "not requested")
	if !strings.Contains(out, "Ready: gogol run "+wf+" --state-dir "+state+"\n") {
		t.Errorf("no ready line:\n%s", out)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("doctor created the state directory: %v", err)
	}
}

func TestDoctorInvalidWorkflow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: ls, depends_on: [a]}\n")
	out, errOut, code := gogol(t, dir, "doctor", wf)
	if code != 2 || !strings.Contains(errOut, "depends on itself") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "FAIL", "workflow", "nothing else was checked")
	if strings.Contains(out, "runner") {
		t.Errorf("checked further after an invalid workflow:\n%s", out)
	}
}

func TestDoctorUsage(t *testing.T) {
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	for _, args := range [][]string{
		{"doctor"},
		{"doctor", wf, wf},
		{"doctor", wf, "--worktree", "--no-worktree"},
		{"doctor", wf, "--sandbox", "--no-sandbox"},
	} {
		if _, errOut, code := inproc(t, args...); code != 2 || !strings.Contains(errOut, "usage: gogol doctor") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	if out, _, _ := inproc(t, "--help"); !strings.Contains(out, "gogol doctor <workflow.yaml>") {
		t.Errorf("doctor is not in the usage text")
	}
}

func TestDoctorRunnerProgram(t *testing.T) {
	t.Parallel()
	t.Run("found", func(t *testing.T) {
		bin := fakeProgram(t, "mine-agent")
		setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
		dir, wf := doctorAgent(t, "mine-agent", "  - id: b\n    executor: agent\n    runner: mine\n    prompt: p.md\n")
		out, errOut, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		// One line for the program, naming both its users.
		reported(t, out, "ok", "runner", "mine: "+filepath.Join(bin, "mine-agent")+" (task a, task b)")
	})
	t.Run("missing", func(t *testing.T) {
		dir, wf := doctorAgent(t, "no-such-agent-cli", "")
		out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "runner", `program "no-such-agent-cli" not found on PATH (task a)`)
		if !strings.Contains(out, "Not ready: 1 problem(s)") {
			t.Errorf("no summary:\n%s", out)
		}
	})
	t.Run("absolute", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "gone")
		dir, wf := doctorAgent(t, missing, "")
		out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "runner", missing)
	})
	t.Run("task env without PATH", func(t *testing.T) {
		// The program is on gogol's PATH, but a task with an env allowlist
		// that does not pass PATH gets the system directories only.
		bin := fakeProgram(t, "mine-agent")
		setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
		dir, wf := doctorAgent(t, "mine-agent", "    env: [HOME]\n")
		out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "runner", "on the PATH of the task's env")
	})
}

func TestDoctorWorktree(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	shell := "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n"

	t.Run("not a repository", func(t *testing.T) {
		dir := t.TempDir()
		wf := writeWF(t, dir, shell)
		out, _, code := gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "git", "needs a git repository with a commit")
	})

	t.Run("uncommitted and untracked", func(t *testing.T) {
		dir := t.TempDir()
		wf := writeWF(t, dir, shell)
		doctorRepo(t, dir, "wf.yaml")
		if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, errOut, code := gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", t.TempDir())
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		reported(t, out, "ok", "git", "a worktree can be made from HEAD")
		reported(t, out, "warn", "git", "untracked files are not in the worktree: new.txt")
		if !strings.Contains(out, "Ready: gogol run "+wf+" --worktree") {
			t.Errorf("the ready line does not repeat --worktree:\n%s", out)
		}
		if b := git(t, dir, "branch", "--list"); b != "* main" {
			t.Errorf("doctor made a branch: %q", b)
		}
		if l := git(t, dir, "worktree", "list"); strings.Count(l, "\n") != 0 {
			t.Errorf("doctor made a worktree: %q", l)
		}

		if err := os.WriteFile(wf, []byte(shell+"# changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, _, code = gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "git", "tracked files have uncommitted changes (wf.yaml)")
	})

	t.Run("rollback without worktree", func(t *testing.T) {
		dir := t.TempDir()
		wf := writeWF(t, dir, "version: v1\nname: d\nexecution: {worktree: true}\ntasks:\n  - id: a\n    executor: shell\n    command: \"true\"\n    max_iterations: 2\n    rollback: task_start\n    checks: [{name: c, command: \"true\"}]\n")
		out, _, code := gogol(t, dir, "doctor", wf, "--no-worktree", "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "git", "runs only in a run's own worktree")
	})

	t.Run("guarded task outside a work tree", func(t *testing.T) {
		dir := t.TempDir()
		wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\", protected_files: [\"x/**\"]}\n")
		out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "git", `task "a" sets protected_files or writes`)
	})
}

func TestDoctorStateDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", filepath.Join(file, "state"))
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", file+" is not a directory")

	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory")
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", filepath.Join(ro, "a", "b"))
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", ro+" cannot be written")
}

func TestDoctorSandbox(t *testing.T) {
	t.Parallel()
	bin := fakeProgram(t, "mine-agent")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	state := t.TempDir()

	dir, wf := doctorAgent(t, "mine-agent", "")
	out, errOut, code := gogol(t, dir, "doctor", wf, "--sandbox", "--state-dir", state)
	if err := sandbox.Check(); err != nil {
		if code != 1 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		reported(t, out, "FAIL", "sandbox", "the run asks for a sandbox for task(s) a")
	} else {
		if code != 0 {
			t.Fatalf("%d\n%s\n%s", code, out, errOut)
		}
		reported(t, out, "ok", "sandbox", sandbox.Mechanism()+" confines a")
	}

	// A writable path inside the state directory refuses the run, sandbox
	// or not on this machine.
	body, err := os.ReadFile(wf)
	if err != nil {
		t.Fatal(err)
	}
	if sandbox.Check() == nil {
		body = []byte(strings.Replace(string(body), "tasks:", "execution:\n  sandbox: true\n  sandbox_write: ["+filepath.Join(state, "x")+"]\ntasks:", 1))
		if err := os.WriteFile(wf, body, 0o644); err != nil {
			t.Fatal(err)
		}
		out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", state)
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "FAIL", "sandbox", "is inside the state directory")
		// --no-sandbox overrides the workflow, as for run.
		out, _, code = gogol(t, dir, "doctor", wf, "--no-sandbox", "--state-dir", state)
		if code != 0 {
			t.Fatalf("%d\n%s", code, out)
		}
		reported(t, out, "ok", "sandbox", "not requested")
	}
}

// A state directory whose database the run cannot open is not ready.
func TestDoctorStateDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")

	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "state.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "state.db is not a regular file")

	state = t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "state.db"), []byte("not a database at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "state.db is not an SQLite database")

	// The state of a real run is ready, and doctor leaves it as it was.
	state = t.TempDir()
	if out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	before := snapshotDir(t, state)
	out, errOut, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "ok", "state", "holds the state of earlier runs")
	if after := snapshotDir(t, state); after != before {
		t.Errorf("doctor changed the state directory:\n%s\n---\n%s", before, after)
	}

	if os.Geteuid() == 0 {
		t.Skip("root reads an unreadable file")
	}
	if err := os.Chmod(filepath.Join(state, "state.db"), 0o200); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "state.db cannot be read: permission denied")
}

// snapshotDir lists the files under dir with their size, mode and
// modification time.
func snapshotDir(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %d %v %d\n", p, fi.Size(), fi.Mode(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// With a worktree, doctor checks the directory the worktree is made in,
// and leaves the repository's index as it was.
func TestDoctorWorktreeReadOnly(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	doctorRepo(t, dir, "wf.yaml")

	// A tracked file whose stat changed but whose content did not: a
	// plain git status refreshes the index and rewrites .git/index.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(wf, later, later); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	out, errOut, code := gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if after, _ := os.ReadFile(index); !bytes.Equal(before, after) {
		t.Errorf("doctor rewrote .git/index")
	}
	git(t, dir, "status", "--porcelain")
	if after, _ := os.ReadFile(index); bytes.Equal(before, after) {
		t.Logf("git status did not rewrite the index either: the check above proves less here")
	}

	if err := os.WriteFile(filepath.Join(state, "worktrees"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "the worktree cannot be made: "+filepath.Join(state, "worktrees")+" is not a directory")
	// Without a worktree the directory is not used.
	if out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", state); code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
}

// The ready line is a command a shell runs with the arguments doctor got.
func TestDoctorReadyCommandQuoted(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "my dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "it's $(touch pwned) `x`.yaml"
	wf := filepath.Join(dir, name)
	if err := os.WriteFile(wf, []byte("version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "my state; rm -rf x")
	out, errOut, code := gogol(t, dir, "doctor", name, "--no-sandbox", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	i := strings.Index(out, "Ready: ")
	if i < 0 {
		t.Fatalf("no ready line:\n%s", out)
	}
	line := strings.TrimSuffix(out[i+len("Ready: "):], "\n")
	cmd := command(t, "sh", "-c", "gogol() { printf '%s\\n' \"$@\"; }; "+line)
	cmd.Dir = dir
	got, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	want := strings.Join([]string{"run", name, "--no-sandbox", "--state-dir", state}, "\n") + "\n"
	if string(got) != want {
		t.Errorf("the shell runs %q, want %q (line %s)", got, want, line)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Errorf("the ready line ran a command substitution")
	}
}

// A state directory inside the working directory is a warning only when
// the agents work there: with a worktree they work in the worktree.
func TestDoctorStateInsideWorkDir(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	bin := fakeProgram(t, "mine-agent")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	dir, wf := doctorAgent(t, "mine-agent", "")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("state/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	doctorRepo(t, dir, "-A")
	state := filepath.Join(dir, "state")

	out, _, code := gogol(t, dir, "doctor", wf, "--no-worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "warn", "state", "is inside the working directory")

	out, _, code = gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	if strings.Contains(out, "inside the working directory") {
		t.Errorf("warned of the checkout, where agents of a worktree run do not work:\n%s", out)
	}
}

// SQLite's files next to the database are checked whether or not the
// database is there.
func TestDoctorStateSidecars(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")

	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "state.db-wal"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "state.db-wal is not a regular file")

	state = t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "state.db-journal"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "warn", "state", "state.db-journal is there without state.db")

	// With the database there too.
	state = t.TempDir()
	if out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	os.Remove(filepath.Join(state, "state.db-shm"))
	if err := os.Mkdir(filepath.Join(state, "state.db-shm"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "state.db-shm is not a regular file")
}

// A symbolic link to nothing is not a directory the run can make.
func TestDoctorDanglingLink(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	doctorRepo(t, dir, "wf.yaml")
	nowhere := filepath.Join(t.TempDir(), "nowhere")

	state := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(nowhere, state); err != nil {
		t.Fatal(err)
	}
	out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", state+" is a symbolic link to a path that does not exist")

	state = t.TempDir()
	if err := os.Symlink(nowhere, filepath.Join(state, "worktrees")); err != nil {
		t.Fatal(err)
	}
	out, _, code = gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "state", "the worktree cannot be made: "+filepath.Join(state, "worktrees")+" is a symbolic link")
}

// Permissions the run sets itself before it opens the database are a
// warning, and the run then works.
func TestDoctorStatePermissionsRunFixes(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes anything")
	}
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	state := filepath.Join(t.TempDir(), "state")
	if out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	for _, p := range []string{"state.db-wal", "state.db-shm"} {
		os.Remove(filepath.Join(state, p))
	}
	if err := os.Chmod(filepath.Join(state, "state.db"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(state, 0o700) })
	out, errOut, code := gogol(t, dir, "doctor", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "warn", "state", "the run makes it 0700 first")
	reported(t, out, "warn", "state", "the run makes it 0600 first")
	if out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 {
		t.Fatalf("run after doctor said ready: %d\n%s\n%s", code, out, errOut)
	}

	// With a worktree: worktrees/ is made in the state directory after
	// run made it 0700.
	isolateGit(t)
	doctorRepo(t, dir, "wf.yaml")
	if exists := func() bool { _, err := os.Stat(filepath.Join(state, "worktrees")); return err == nil }(); exists {
		t.Fatal("worktrees/ is already there")
	}
	if err := os.Chmod(state, 0o500); err != nil {
		t.Fatal(err)
	}
	out, errOut, code = gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("--worktree: %d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "warn", "state", "the run makes it 0700 first")
	if out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state); code != 0 {
		t.Fatalf("run --worktree after doctor said ready: %d\n%s\n%s", code, out, errOut)
	}
}

// A repository whose git directory cannot be written cannot record the
// run's branch and worktree.
func TestDoctorGitNotWritable(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory")
	}
	isolateGit(t)
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	doctorRepo(t, dir, "wf.yaml")
	heads := filepath.Join(dir, ".git", "refs", "heads")
	if err := os.Chmod(heads, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(heads, 0o755) })
	state := t.TempDir()
	out, _, code := gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "git", "the run's branch and worktree cannot be recorded: ")
	reported(t, out, "FAIL", "git", filepath.Join(".git", "refs", "heads")+" cannot be written")
	// What doctor reports is what run meets.
	if out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state); code == 0 {
		t.Errorf("run succeeded where doctor saw a failure:\n%s\n%s", out, errOut)
	}
}

// A branch gogol, even packed, leaves no room for the run's branch
// gogol/<run-id>.
func TestDoctorPackedBranchPrefix(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := t.TempDir()
	wf := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	doctorRepo(t, dir, "wf.yaml")
	git(t, dir, "branch", "gogol")
	git(t, dir, "pack-refs", "--all", "--prune")
	if _, err := os.Stat(filepath.Join(dir, ".git", "refs", "heads", "gogol")); err == nil {
		t.Fatal("the branch is still a loose ref")
	}
	state := t.TempDir()
	out, _, code := gogol(t, dir, "doctor", wf, "--worktree", "--state-dir", state)
	if code != 1 {
		t.Fatalf("%d\n%s", code, out)
	}
	reported(t, out, "FAIL", "git", "a branch gogol exists")
	if out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state); code == 0 {
		t.Errorf("run succeeded where doctor saw a failure:\n%s\n%s", out, errOut)
	}
	// Without a worktree no branch is made.
	if out, _, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir()); code != 0 {
		t.Errorf("%d\n%s", code, out)
	}
}
