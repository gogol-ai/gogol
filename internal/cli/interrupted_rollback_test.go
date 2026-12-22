//go:build unix

package cli_test

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The rollback of an interrupted attempt from the command
// line: a gogol built with test hooks, a stand-in agent runner that
// confines itself (own_sandbox) and is a shell script, and crashes made by
// killing gogol while the agent runs or at a named point of the rollback.

// standAgent is driven by files in its control directory, by attempt n:
// edit.n ("path=content" lines, an empty content removes the path) is
// applied, commit.n makes it commit, block.n makes it wait for release.n.
// It records what it found (saw.n: a.go and the index) and its prompt.
const standAgent = `#!/bin/sh
ctl="$STAND_CTL"
n="$GOGOL_ATTEMPT"
cat > "$ctl/prompt.$n"
echo $$ > "$ctl/pid.$n"
{ cat a.go 2>/dev/null; echo "--"; git diff --cached --name-only; } > "$ctl/saw.$n"
if [ -f "$ctl/edit.$n" ]; then
  while IFS='=' read -r p c; do
    [ -z "$p" ] && continue
    if [ -z "$c" ]; then rm -f "$p"; else mkdir -p "$(dirname "$p")"; printf '%s\n' "$c" > "$p"; fi
  done < "$ctl/edit.$n"
fi
if [ -f "$ctl/commit.$n" ]; then git add -A && git commit -q -m "the agent's own"; fi
if [ -f "$ctl/block.$n" ]; then
  touch "$ctl/started.$n"
  while [ ! -f "$ctl/release.$n" ]; do sleep 0.05; done
fi
touch "$ctl/done.$n"
printf '{"result":"done\\n{\\"verdict\\":\\"pass\\",\\"reason\\":\\"ok\\"}","session_id":"s%s"}\n' "$n"
`

// rbProject is a committed repository with a workflow whose task g uses
// the stand-in runner, a state directory and the agent's control
// directory, both outside the repository.
type rbProject struct {
	t                   *testing.T
	dir, wf, state, ctl string
	id                  string
	base                string
}

const rbTask = `  - {id: g, executor: agent, runner: stand, prompt: p.md, permission_mode: workspace-write, retry_safe: true, max_attempts: 3, writes: ["**"]}
`

func newRB(t *testing.T, tasks string) *rbProject {
	t.Helper()
	isolateGit(t)
	real := func() string {
		d := t.TempDir()
		if r, err := filepath.EvalSymlinks(d); err == nil {
			d = r
		}
		return d
	}
	p := &rbProject{t: t, dir: real(), state: real(), ctl: real(), id: time.Now().Format("20060102-150405") + fmt.Sprintf("-%06x", time.Now().UnixNano()&0xffffff)}
	agent := filepath.Join(p.ctl, "stand-agent")
	if err := os.WriteFile(agent, []byte(standAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"a.go": "package a\n", "b.go": "package b\n", "sub/c.go": "package sub\n", "p.md": "do it\n",
		"runners/stand.yaml": `name: stand
prompt_via: stdin
custom_program: true
own_sandbox: true
command: [` + agent + `, "{@permission_mode}"]
permission_modes: [workspace-write]
options:
  permission_mode: [--mode, "{permission_mode}"]
output: {format: json, text: result, session: session_id, error: is_error}
`,
		"wf.yaml": "version: v1\nname: rb\nexecution: {worktree: true}\ntasks:\n" + tasks,
	}
	for rel, c := range files {
		p.write(filepath.Join(p.dir, rel), c)
	}
	p.wf = filepath.Join(p.dir, "wf.yaml")
	git(t, p.dir, "init", "-q", "-b", "main")
	git(t, p.dir, "config", "user.email", "t@example.com")
	git(t, p.dir, "config", "user.name", "t")
	git(t, p.dir, "add", "-A")
	git(t, p.dir, "commit", "-q", "-m", "init")
	// A branch elsewhere, for checkouts that must fail.
	git(t, p.dir, "checkout", "-q", "-b", "other")
	git(t, p.dir, "commit", "-q", "--allow-empty", "-m", "other")
	git(t, p.dir, "checkout", "-q", "main")
	p.base = git(t, p.dir, "rev-parse", "HEAD")
	return p
}

func (p *rbProject) write(path, content string) {
	p.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *rbProject) wt() string { return filepath.Join(p.state, "worktrees", p.id) }

// ctlFile writes a control file of the agent.
func (p *rbProject) ctlFile(name, content string) { p.write(filepath.Join(p.ctl, name), content) }

func (p *rbProject) read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

// gogol runs the hooked gogol in the project with hooks ("" for none).
func (p *rbProject) gogol(hooks string, args ...string) (string, string, int) {
	p.t.Helper()
	return p.gogolEnv(hooks, nil, args...)
}

// gogolEnv is gogol with more environment variables, which win.
func (p *rbProject) gogolEnv(hooks string, env []string, args ...string) (string, string, int) {
	p.t.Helper()
	cmd := command(p.t, hookedBinary(p.t), args...)
	cmd.Dir = p.dir
	cmd.Env = append(append(childEnv(p.t), "STAND_CTL="+p.ctl), env...)
	if hooks != "" {
		cmd.Env = append(cmd.Env, "GOGOL_TEST_HOOK="+hooks)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = -1
		}
	} else if err != nil {
		p.t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// resume resumes the run, with hooks and arguments.
func (p *rbProject) resume(hooks string, args ...string) (string, string, int) {
	p.t.Helper()
	return p.gogol(hooks, append([]string{"resume", p.id, "--state-dir", p.state}, args...)...)
}

// crash starts the run with attempt 1 of g blocked after its edits, kills
// gogol there (released, unjudged), then lets the agent finish. It returns
// the run's output.
func (p *rbProject) crash(hooks string) string {
	p.t.Helper()
	return p.crashAt(1, hooks)
}

func (p *rbProject) crashAt(n int, hooks string) string {
	p.t.Helper()
	nn := strconv.Itoa(n)
	p.ctlFile("block."+nn, "")
	outPath := filepath.Join(p.ctl, "run.out")
	f, err := os.Create(outPath)
	if err != nil {
		p.t.Fatal(err)
	}
	cmd := command(p.t, hookedBinary(p.t), "run", p.wf, "--state-dir", p.state, "--run-id", p.id)
	cmd.Dir = p.dir
	cmd.Env = append(childEnv(p.t), "STAND_CTL="+p.ctl)
	if hooks != "" {
		cmd.Env = append(cmd.Env, "GOGOL_TEST_HOOK="+hooks)
	}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	started := filepath.Join(p.ctl, "started."+nn)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case <-exited:
			p.t.Fatalf("gogol ended before attempt %d started:\n%s", n, p.read(outPath))
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-exited
			p.t.Fatalf("attempt %d never started:\n%s", n, p.read(outPath))
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	<-exited
	f.Close()
	p.ctlFile("release."+nn, "")
	waitFile(p.t, filepath.Join(p.ctl, "done."+nn))
	if pid, err := strconv.Atoi(strings.TrimSpace(p.read(filepath.Join(p.ctl, "pid."+nn)))); err == nil {
		for i := 0; i < 500 && syscall.Kill(pid, 0) == nil; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return p.read(outPath)
}

// status is gogol status of the run.
func (p *rbProject) status() string {
	p.t.Helper()
	out, errOut, code := p.gogol("", "status", p.id, "--state-dir", p.state)
	if code != 0 {
		p.t.Fatalf("status: %d\n%s%s", code, out, errOut)
	}
	return out
}

// verify runs gogol verify and wants code.
func (p *rbProject) verify(code int, contains ...string) {
	p.t.Helper()
	out, errOut, got := p.gogol("", "verify", p.id, "--state-dir", p.state)
	if got != code {
		p.t.Fatalf("verify: exit %d, want %d\n%s%s", got, code, out, errOut)
	}
	for _, c := range contains {
		if !strings.Contains(out, c) {
			p.t.Errorf("verify lacks %q:\n%s", c, out)
		}
	}
}

// file is a file of the run's worktree, "" when absent.
func (p *rbProject) file(rel string) string {
	b, err := os.ReadFile(filepath.Join(p.wt(), rel))
	if err != nil {
		return ""
	}
	return string(b)
}

// locks lists git lock files and gogol's private files in the repository.
func (p *rbProject) locks() []string {
	var out []string
	_ = filepath.WalkDir(filepath.Join(p.dir, ".git"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(path, ".lock") || strings.HasPrefix(d.Name(), "gogol-")) {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func (p *rbProject) head() string { return git(p.t, p.wt(), "rev-parse", "refs/heads/gogol/"+p.id) }

// edits4 are attempt 1's edits most scenarios undo.
const edits4 = "a.go=edited\nb.go=edited b\nnew.go=n\nsub/c.go=\n"

func (p *rbProject) wantRestoredAt(n int) {
	p.t.Helper()
	saw := p.read(filepath.Join(p.ctl, "saw."+strconv.Itoa(n)))
	if !strings.HasPrefix(saw, "package a\n--\n") {
		p.t.Fatalf("attempt %d found a.go and the index as %q", n, saw)
	}
}

// --- Rollback of an interrupted attempt, end to end ---

// Unjudged eligible task: rolled back on resume, retried in a new session
// with the earlier-attempts block; run and status say the task is
// eligible and that the runner's own sandbox is trusted, and so do the
// attempt's notes.
func TestCLIInterruptedRolledBack(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4)
	out := p.crash("")
	for _, want := range []string{"Rollback: g: an interrupted attempt is rolled back on resume",
		"Sandbox:  runner stand of g confines itself (trusted, not checked by gogol)"} {
		if !strings.Contains(out, want) {
			t.Errorf("run output lacks %q:\n%s", want, out)
		}
	}
	st := p.status()
	for _, want := range []string{"Rollback: g: an interrupted attempt is rolled back on resume", "confines itself (trusted, not checked by gogol)"} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	out, errOut, code := p.resume("")
	if code != 0 {
		t.Fatalf("resume: %d\n%s%s", code, out, errOut)
	}
	notes := false
	_ = filepath.WalkDir(filepath.Join(p.state, "runs", p.id), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "notes.txt" && strings.Contains(p.read(path), "rollback-eligible on that trust") {
			notes = true
		}
		return nil
	})
	if !notes {
		t.Error("attempt 2's notes.txt does not say the runner's sandbox is trusted")
	}
	p.wantRestoredAt(2)
	if pr := p.read(filepath.Join(p.ctl, "prompt.2")); !strings.Contains(pr, "interrupted; rolled back to its start, 3 paths restored, 1 removed") {
		t.Errorf("attempt 2's prompt:\n%s", pr)
	}
	if logs, _, _ := p.gogol("", "logs", p.id, "g", "--attempt", "1", "--state-dir", p.state); !strings.Contains(logs, "# interrupted rollback: attempt 1 rolled back to its start") {
		t.Errorf("logs:\n%s", logs)
	}
	p.verify(0)
}

// No attempt left: rolled back, and the task is Failed.
func TestCLIInterruptedNoAttemptLeft(t *testing.T) {
	t.Parallel()
	p := newRB(t, strings.Replace(rbTask, "max_attempts: 3", "max_attempts: 1", 1))
	p.ctlFile("edit.1", edits4)
	p.crash("")
	p.resume("")
	if p.file("a.go") != "package a\n" || p.file("new.go") != "" {
		t.Fatal("not rolled back")
	}
	if _, err := os.Stat(filepath.Join(p.ctl, "started.2")); err == nil || p.read(filepath.Join(p.ctl, "saw.2"))[0] != '<' {
		t.Fatal("a second attempt ran")
	}
	if st := p.status(); !strings.Contains(st, "failed") {
		t.Errorf("status:\n%s", st)
	}
	p.verify(0)
}

// The agent's own commit: branch_moved, pending, --retry refused naming
// --fail and the branch; --fail abandons, a later --retry runs on the tree
// as it is. In a second run the branch is put back and a plain resume
// completes the rollback.
func TestCLIInterruptedOwnCommit(t *testing.T) {
	t.Parallel()
	for _, putBack := range []bool{false, true} {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", edits4)
		p.ctlFile("commit.1", "")
		p.crash("")
		agentCommit := p.head()
		out, errOut, _ := p.resume("")
		if !strings.Contains(out, "Interrupted attempt(s) not rolled back yet:\n  g attempt 1: ") || strings.Contains(out, "Operator decision required") {
			t.Fatalf("resume output:\n%s", out)
		}
		st := p.status()
		if !strings.Contains(st, "Rollback: g attempt 1 is not rolled back yet: branch gogol/"+p.id+" is at "+agentCommit) {
			t.Fatalf("status:\n%s\nresume:\n%s%s", st, out, errOut)
		}
		_, errOut, code := p.resume("", "--retry", "g")
		if code != 2 || !strings.Contains(errOut, "--fail g") || !strings.Contains(errOut, p.base) {
			t.Fatalf("--retry: %d %s", code, errOut)
		}
		p.verify(2, "rollback pending")
		if putBack {
			git(t, p.wt(), "reset", "-q", "--soft", p.base)
			if _, _, code := p.resume(""); code != 0 {
				t.Fatal("resume after the branch was put back")
			}
			p.wantRestoredAt(2)
			p.verify(0)
			continue
		}
		if _, _, code := p.resume("", "--fail", "g"); code != 1 {
			t.Fatalf("--fail: %d", code)
		}
		if logs, _, _ := p.gogol("", "logs", p.id, "g", "--attempt", "1", "--state-dir", p.state); !strings.Contains(logs, "abandoned by --fail") {
			t.Errorf("logs:\n%s", logs)
		}
		p.verify(0)
		if p.file("a.go") != "edited\n" {
			t.Fatal("--fail changed the tree")
		}
		if _, _, code := p.resume("", "--retry", "g"); code != 0 {
			t.Fatal("--retry of the failed task")
		}
		if saw := p.read(filepath.Join(p.ctl, "saw.2")); !strings.HasPrefix(saw, "edited\n") {
			t.Fatalf("attempt 2 found %q", saw)
		}
		if pr := p.read(filepath.Join(p.ctl, "prompt.2")); !strings.Contains(pr, "interrupted; not rolled back: the tree is as it left it") {
			t.Errorf("attempt 2's prompt:\n%s", pr)
		}
		p.verify(0)
	}
}

// Staged changes before the attempt: dropped from the index by the
// checkpoint, kept in the tree and the copy, and the rollback restores the
// tree with them.
func TestCLIInterruptedStagedBefore(t *testing.T) {
	t.Parallel()
	p := newRB(t, "  - {id: s, executor: shell, command: \"true\"}\n"+strings.Replace(rbTask, "writes:", "depends_on: [s], writes:", 1))
	p.ctlFile("edit.1", "a.go=edited\n")
	p.crash("attempt:finished:s=sh:echo staged > " + p.wt() + "/staged.go && git -C " + p.wt() + " add staged.go")
	if saw := p.read(filepath.Join(p.ctl, "saw.1")); !strings.HasSuffix(saw, "--\n") {
		t.Fatalf("attempt 1 found staged changes: %q", saw)
	}
	if _, _, code := p.resume(""); code != 0 {
		t.Fatal("resume")
	}
	if saw := p.read(filepath.Join(p.ctl, "saw.2")); !strings.HasPrefix(saw, "package a\n--\n") || p.file("staged.go") == "" {
		t.Fatalf("attempt 2 found %q", saw)
	}
	p.verify(0)
}

// The branch moved from outside before the intent, and after it.
func TestCLIInterruptedBranchMovedOutside(t *testing.T) {
	t.Parallel()
	t.Run("before the intent", func(t *testing.T) {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", edits4)
		p.crash("")
		git(t, p.wt(), "commit", "-q", "--allow-empty", "-m", "from outside")
		p.resume("")
		if st := p.status(); !strings.Contains(st, "is not rolled back yet") {
			t.Fatalf("status:\n%s", st)
		}
		if _, _, code := p.resume("", "--fail", "g"); code != 1 {
			t.Fatal("--fail")
		}
		p.verify(0)
	})
	t.Run("after the intent", func(t *testing.T) {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", edits4)
		p.crash("")
		p.resume("rollback:evidence:g=sh:git -C " + p.wt() + " commit -q --allow-empty -m outside")
		if p.file("a.go") != "edited\n" || len(p.locks()) != 0 {
			t.Fatalf("changed something or left a lock: %v", p.locks())
		}
		p.verify(2, "rollback pending")
		git(t, p.wt(), "reset", "-q", "--soft", p.base)
		if _, _, code := p.resume(""); code != 0 {
			t.Fatal("resume")
		}
		p.wantRestoredAt(2)
		p.verify(0)
	})
}

// --retry and --fail as the first resume after the crash are refused,
// nothing changed; a plain resume rolls back.
func TestCLIInterruptedDecisionFirst(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4)
	p.crash("")
	before := p.status()
	for _, d := range []string{"--retry", "--fail"} {
		_, errOut, code := p.resume("", d, "g")
		if code != 2 || !strings.Contains(errOut, "not decided yet") {
			t.Fatalf("%s: %d %s", d, code, errOut)
		}
	}
	if after := p.status(); after != before || p.file("a.go") != "edited\n" {
		t.Fatalf("a refused decision changed something:\n%s\n%s", before, after)
	}
	if _, _, code := p.resume(""); code != 0 {
		t.Fatal("resume")
	}
	p.wantRestoredAt(2)
	p.verify(0)
}

// An attempt that started with a loop rollback and was interrupted: both
// rollbacks kept and verified.
func TestCLIInterruptedAfterLoopRollback(t *testing.T) {
	t.Parallel()
	p := newRB(t, `  - {id: g, executor: agent, runner: stand, prompt: p.md, permission_mode: workspace-write, retry_safe: true, max_attempts: 3, max_iterations: 2, rollback: task_start, writes: ["**"], checks: [{name: ok, command: "test -f ok.go"}]}
`)
	p.ctlFile("edit.1", "a.go=iteration 1\n")
	p.ctlFile("edit.2", "a.go=iteration 2\n")
	p.ctlFile("edit.3", "ok.go=ok\n")
	p.crashAt(2, "")
	if _, _, code := p.resume(""); code != 0 {
		t.Fatal("resume")
	}
	p.wantRestoredAt(3)
	p.verify(0, "rolled back before attempts 2")
}

// The copy's manifest deleted after the release: checkpoint_missing,
// pending until --fail.
func TestCLIInterruptedManifestDeleted(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4)
	p.crash("")
	if err := os.Remove(filepath.Join(p.state, "runs", p.id, "guard", "g.1", "snapshot.json")); err != nil {
		t.Fatal(err)
	}
	p.resume("")
	if st := p.status(); !strings.Contains(st, "checkpoint is missing; resume with --fail g") {
		t.Fatalf("status:\n%s", st)
	}
	p.verify(2, "rollback pending")
	if _, _, code := p.resume("", "--fail", "g"); code != 1 {
		t.Fatal("--fail")
	}
	p.verify(0)
}

// A corrupted copy fails the rollback at validation, nothing changed; a
// file changed between two resumes, with its copy corrupted too, likewise.
func TestCLIInterruptedValidationFails(t *testing.T) {
	t.Parallel()
	t.Run("corrupted copy", func(t *testing.T) {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", edits4)
		p.crash("")
		p.write(filepath.Join(p.state, "runs", p.id, "guard", "g.1", "files", "b.go"), "corrupt\n")
		p.resume("")
		if p.file("a.go") != "edited\n" {
			t.Fatal("a failed validation changed the tree")
		}
		if logs, _, _ := p.gogol("", "logs", p.id, "g", "--state-dir", p.state); !strings.Contains(logs, "# interrupted rollback failed at validation") {
			t.Errorf("logs:\n%s", logs)
		}
		p.verify(0)
	})
	t.Run("changed between resumes", func(t *testing.T) {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", "a.go=edited\n")
		p.crash("")
		p.resume("rollback:evidence:g=kill")
		p.write(filepath.Join(p.wt(), "b.go"), "someone's\n")
		p.write(filepath.Join(p.state, "runs", p.id, "guard", "g.1", "files", "b.go"), "corrupt\n")
		p.resume("")
		if p.file("a.go") != "edited\n" || p.file("b.go") != "someone's\n" {
			t.Fatal("validation restored something")
		}
		p.verify(0)
	})
}

// --fail after a crash halfway through the restore, with the branch at its
// checkpoint: abandoned with the restore begun, the stale locks of the
// killed resume removed by that --fail resume, the history saying the tree
// may be partially restored.
func TestCLIInterruptedFailAfterHalfRestore(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4)
	p.crash("")
	p.resume("rollback:restoring:g=kill")
	if len(p.locks()) == 0 {
		t.Fatal("the killed resume left no locks")
	}
	if _, _, code := p.resume("", "--fail", "g"); code != 1 {
		t.Fatal("--fail")
	}
	if l := p.locks(); len(l) != 0 {
		t.Fatalf("locks left: %v", l)
	}
	if _, _, code := p.resume("", "--retry", "g"); code != 0 {
		t.Fatal("--retry")
	}
	if pr := p.read(filepath.Join(p.ctl, "prompt.2")); !strings.Contains(pr, "rollback abandoned; the working tree may be partially restored") {
		t.Errorf("attempt 2's prompt:\n%s", pr)
	}
	p.verify(0)
}

// git checkout and git commit tried while the checkpoint is taken and
// while the restore runs fail; HEAD, the branch and the index are the
// checkpoint's when the outcome is recorded.
func TestCLIInterruptedGitHeldOff(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4)
	wt := p.wt()
	try := func(name, cmd string) string {
		return "sh:git -C " + wt + " " + cmd + " >/dev/null 2>&1 || touch " + filepath.Join(p.ctl, name)
	}
	p.crash("attempt:clean-index:g=" + try("cp-checkout-failed", "checkout -q other") + " && (git -C " + wt + " commit -q --allow-empty -m x >/dev/null 2>&1 || touch " + filepath.Join(p.ctl, "cp-commit-failed") + ")")
	for _, f := range []string{"cp-checkout-failed", "cp-commit-failed"} {
		if _, err := os.Stat(filepath.Join(p.ctl, f)); err != nil {
			t.Errorf("%s: the git command succeeded while the checkpoint was taken", f)
		}
	}
	if h := p.head(); h != p.base {
		t.Fatalf("the branch moved during the checkpoint: %s", h)
	}
	state := filepath.Join(p.ctl, "at-outcome")
	hooks := "rollback:restoring:g=" + try("checkout-failed", "checkout -q other") + " && git -C " + wt + " commit -q -am x >/dev/null 2>&1 || touch " + filepath.Join(p.ctl, "commit-failed") +
		";rollback:done:g=sh:(git -C " + wt + " symbolic-ref HEAD && git -C " + wt + " rev-parse HEAD && git -C " + wt + " diff --cached --name-only) > " + state
	if _, _, code := p.resume(hooks); code != 0 {
		t.Fatal("resume")
	}
	for _, f := range []string{"checkout-failed", "commit-failed"} {
		if _, err := os.Stat(filepath.Join(p.ctl, f)); err != nil {
			t.Errorf("%s: the git command succeeded during the restore", f)
		}
	}
	if got, want := p.read(state), "refs/heads/gogol/"+p.id+"\n"+p.base+"\n"; got != want {
		t.Fatalf("at the outcome: %q, want %q", got, want)
	}
	p.wantRestoredAt(2)
	p.verify(0)
}

// Killed while taking each lock, and at every recovery point: the next
// resume ends as an uninterrupted one would, with no lock left.
func TestCLIInterruptedKilledEverywhere(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"lock:prepared:index", "lock:linked:index", "lock:prepared:HEAD", "lock:linked:HEAD",
		"lock:prepared:branch", "lock:linked:branch", "rollback:intent:g", "rollback:before:g", "rollback:evidence:g",
		"rollback:locked:g", "rollback:validated:g", "rollback:index:g", "rollback:staged:g", "rollback:restoring:g", "rollback:restored:g", "rollback:checked:g", "rollback:done:g"} {
		t.Run(point, func(t *testing.T) {
			p := newRB(t, rbTask)
			p.ctlFile("edit.1", edits4)
			p.crash("")
			if _, _, code := p.resume(point + "=kill"); code != -1 {
				t.Fatalf("the resume was not killed at %s", point)
			}
			out, errOut, code := p.resume("")
			if code != 0 {
				t.Fatalf("resume: %d\n%s%s", code, out, errOut)
			}
			if l := p.locks(); len(l) != 0 {
				t.Fatalf("locks left: %v", l)
			}
			p.wantRestoredAt(2)
			p.verify(0)
		})
	}
}

// A task that does not run alone is not eligible: as before, its
// interrupted attempt is retried on the tree it left; run and status say
// why.
func TestCLIInterruptedNotExclusive(t *testing.T) {
	t.Parallel()
	p := newRB(t, strings.Replace(rbTask, `, writes: ["**"]`, "", 1))
	p.ctlFile("edit.1", "a.go=edited\n")
	out := p.crash("")
	if !strings.Contains(out, "Rollback: g: an interrupted attempt is not rolled back: it does not run alone") {
		t.Errorf("run output:\n%s", out)
	}
	if st := p.status(); !strings.Contains(st, "it does not run alone") {
		t.Errorf("status:\n%s", st)
	}
	if _, _, code := p.resume(""); code != 0 {
		t.Fatal("resume")
	}
	if saw := p.read(filepath.Join(p.ctl, "saw.2")); !strings.HasPrefix(saw, "edited\n") {
		t.Fatalf("attempt 2 found %q", saw)
	}
	p.verify(0)
}

// A git lock file someone else holds: the rollback waits, status names the
// lock file, and the resume after it is removed rolls back.
func TestCLIInterruptedForeignLock(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4)
	p.crash("")
	gitDir := git(t, p.wt(), "rev-parse", "--absolute-git-dir")
	lock := filepath.Join(gitDir, "index.lock")
	p.write(lock, "")
	p.resume("")
	if st := p.status(); !strings.Contains(st, "git's lock file "+lock+" is held") {
		t.Fatalf("status:\n%s", st)
	}
	if p.file("a.go") != "edited\n" {
		t.Fatal("the tree changed under a foreign lock")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, _, code := p.resume(""); code != 0 {
		t.Fatal("resume")
	}
	p.wantRestoredAt(2)
	p.verify(0)
}

// Killed between writing a file's restored content to its temporary file
// and renaming it over the file: the temporary file is left in the tree,
// and the next resume removes it before it reads the tree, then completes
// the rollback. A file the agent made under the name an older restore used
// is one of the attempt's changes, rolled back with the rest.
func TestCLIInterruptedKilledBeforeRename(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4+"a.go.gogol-restore=the agent's\n")
	p.crash("")
	if _, _, code := p.resume("rollback:staged:g=kill"); code != -1 {
		t.Fatal("the resume was not killed before the rename")
	}
	left := func() []string {
		var m []string
		_ = filepath.WalkDir(p.wt(), func(path string, d fs.DirEntry, err error) error {
			if err == nil && strings.HasPrefix(d.Name(), ".gogol-restore-") {
				m = append(m, path)
			}
			return nil
		})
		return m
	}
	if len(left()) != 1 {
		t.Fatalf("temporary files after the kill: %v", left())
	}
	if out, errOut, code := p.resume(""); code != 0 {
		t.Fatalf("resume: %d\n%s%s", code, out, errOut)
	}
	if l := left(); len(l) != 0 {
		t.Fatalf("temporary files left: %v", l)
	}
	p.wantRestoredAt(2)
	if p.file("a.go.gogol-restore") != "" {
		t.Fatal("the agent's own file was not rolled back with the rest")
	}
	p.verify(0)
}

// A pending rollback in the run's tree holds the run: an independent task
// does not start while it is pending, so the rollback, completed once the
// branch is put back, finds only the interrupted attempt's changes, and
// the other task's work, done after it, is kept.
func TestCLIInterruptedPendingHoldsRun(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask+"  - {id: s, executor: shell, command: \"echo s > s-out.txt\"}\n")
	p.ctlFile("edit.1", edits4)
	p.ctlFile("commit.1", "")
	p.crash("")
	out, errOut, _ := p.resume("")
	if !strings.Contains(out, "No other task starts until then") {
		t.Errorf("resume output:\n%s%s", out, errOut)
	}
	if p.file("s-out.txt") != "" {
		t.Fatal("task s ran while the rollback of g was pending")
	}
	git(t, p.wt(), "reset", "-q", "--soft", p.base)
	if out, errOut, code := p.resume(""); code != 0 {
		t.Fatalf("resume: %d\n%s%s", code, out, errOut)
	}
	p.wantRestoredAt(2)
	if p.file("s-out.txt") != "s\n" {
		t.Fatal("task s's work is not in the run's tree")
	}
	p.verify(0)
}

// killingGit is a git that, armed by the file kill-read-tree in the
// control directory, does what a gogol killed while git read-tree wrote its
// temporary index leaves behind: git's lock file of that index, and no
// gogol. Every other call goes to the real git.
func (p *rbProject) killingGit() []string {
	p.t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		p.t.Fatal(err)
	}
	bin := filepath.Join(p.ctl, "bin")
	p.write(filepath.Join(bin, "git"), `#!/bin/sh
for a in "$@"; do
  if [ "$a" = read-tree ] && [ -f "$STAND_CTL/kill-read-tree" ]; then
    rm -f "$STAND_CTL/kill-read-tree"
    : > "$GIT_INDEX_FILE.lock"
    kill -9 $PPID
    exit 1
  fi
done
exec `+real+` "$@"
`)
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		p.t.Fatal(err)
	}
	return []string{"PATH=" + bin + string(os.PathListSeparator) + getenv(p.t, "PATH")}
}

// indexLeftovers are the temporary indexes of the run, and git's lock
// files of them, in any git directory of the repository.
func (p *rbProject) indexLeftovers() []string {
	var out []string
	_ = filepath.WalkDir(filepath.Join(p.dir, ".git"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), "gogol-"+p.id+"-index-") {
			out = append(out, path)
		}
		return nil
	})
	return out
}

// Killed while git read-tree writes the temporary index, in the rollback
// and in the checkpoint: git's lock file of that index is left, and the
// next resume neither trips over it nor leaves it.
func TestCLIInterruptedKilledInReadTree(t *testing.T) {
	t.Parallel()
	t.Run("rollback", func(t *testing.T) {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", edits4)
		p.crash("")
		env := p.killingGit()
		p.ctlFile("kill-read-tree", "")
		if _, _, code := p.gogolEnv("", env, "resume", p.id, "--state-dir", p.state); code != -1 {
			t.Fatal("the resume was not killed in git read-tree")
		}
		if l := p.indexLeftovers(); len(l) != 1 || !strings.HasSuffix(l[0], ".tmp.lock") {
			t.Fatalf("after the kill: %v", l)
		}
		if out, errOut, code := p.resume(""); code != 0 {
			t.Fatalf("resume: %d\n%s%s", code, out, errOut)
		}
		if l := p.indexLeftovers(); len(l) != 0 {
			t.Fatalf("left: %v", l)
		}
		p.wantRestoredAt(2)
		p.verify(0)
	})
	t.Run("checkpoint", func(t *testing.T) {
		p := newRB(t, rbTask)
		p.ctlFile("edit.1", "a.go=edited\n")
		env := p.killingGit()
		p.ctlFile("kill-read-tree", "")
		if _, _, code := p.gogolEnv("", env, "run", p.wf, "--state-dir", p.state, "--run-id", p.id); code != -1 {
			t.Fatal("the run was not killed in git read-tree")
		}
		if l := p.indexLeftovers(); len(l) != 1 {
			t.Fatalf("after the kill: %v", l)
		}
		if out, errOut, code := p.resume(""); code != 0 {
			t.Fatalf("resume: %d\n%s%s", code, out, errOut)
		}
		if l := p.indexLeftovers(); len(l) != 0 {
			t.Fatalf("left: %v", l)
		}
		p.verify(0)
	})
}

// Killed after the restore removed the files the attempt created and before
// it removed the directories they emptied: the next resume finds nothing
// left to restore and still removes those directories, as an uninterrupted
// rollback does.
func TestCLIInterruptedKilledBeforeEmptiedDirs(t *testing.T) {
	t.Parallel()
	p := newRB(t, rbTask)
	p.ctlFile("edit.1", edits4+"newdir/deep/f.go=n\n")
	p.crash("")
	if _, _, code := p.resume("rollback:restored:g=kill"); code != -1 {
		t.Fatal("the resume was not killed after the restore")
	}
	if _, err := os.Stat(filepath.Join(p.wt(), "newdir", "deep")); err != nil {
		t.Fatalf("the kill did not leave the emptied directory: %v", err)
	}
	if out, errOut, code := p.resume(""); code != 0 {
		t.Fatalf("resume: %d\n%s%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(p.wt(), "newdir")); !os.IsNotExist(err) {
		t.Fatalf("newdir left: %v", err)
	}
	p.wantRestoredAt(2)
	p.verify(0)
}
