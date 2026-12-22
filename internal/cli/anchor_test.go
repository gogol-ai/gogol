//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Evidence anchors and run commits through the CLI, on real git
// with no identity configured anywhere.

func noIdentityGit(t *testing.T) {
	t.Helper()
	isolateGit(t)
	// TestMain has removed the identity variables.
	setenv(t, "HOME", t.TempDir())
}

// gitAs runs git with an identity on the command line only.
func gitAs(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return git(t, dir, append([]string{"-c", "user.name=op", "-c", "user.email=op@example.com"}, args...)...)
}

// anchorProject is reviewProject in a committed repository without any
// identity, whose ignore file keeps the project's machinery and the fake
// agent's notes out of the tree. The workflow has a shell task, a guarded
// agent task and a reviewed agent task.
func anchorProject(t *testing.T) (dir, wf, state string) {
	t.Helper()
	noIdentityGit(t)
	dir, _, _, _ = reviewProject(t, false)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	for p, c := range map[string]string{
		".gitignore": "state/\nxdg/\nrunners/\nprompts/\nfake-agent\nfake-reviewer\nwf.yaml\nreceived.*\nargs.*\nreply.*\nagent.*\n",
		"a.go":       "package a\n",
		"a_test.go":  "package a\n",
		"src/a.go":   "package src\n",
	} {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", "-A")
	gitAs(t, dir, "commit", "-q", "-m", "init")
	setenv(t, "FAKE_EDIT", "a.go")
	wf = writeWF(t, dir, `
version: v1
name: anchors
tasks:
  - id: notes
    executor: shell
    command: 'echo notes > notes.txt'
  - id: impl
    executor: agent
    runner: fake
    prompt: prompts/do.md
    depends_on: [notes]
    protected_files: ["*_test.go"]
    checks: [{name: build, command: "true"}]
  - id: judge
    executor: agent
    runner: fake
    prompt: prompts/do.md
    depends_on: [impl]
    review:
      runner: rev
      prompt: prompts/review.md
      model: m2
      permission_mode: look
`)
	return dir, wf, filepath.Join(dir, "state")
}

// End to end: a shell task, a guarded task that is committed, a reviewed
// task waiting for a person; a file changed by hand refuses the approval,
// accepting the changes commits them with the decision; status and logs
// show the anchors; the operator's main and checkout are unchanged.
func TestRunCommitsEndToEnd(t *testing.T) {
	t.Parallel()
	dir, wf, state := anchorProject(t)
	setenv(t, "REVIEW_REPLY", `{\"verdict\":\"human\",\"reason\":\"unsure\"}`)
	base := git(t, dir, "rev-parse", "HEAD")
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "needs_human") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	wt, branch := worktreeOf(state, id), "gogol/"+id
	head := git(t, dir, "rev-parse", "refs/heads/"+branch)
	if head == base || git(t, dir, "rev-parse", head+"^") != base {
		t.Fatalf("branch %s at %s, base %s: want one run commit", branch, head, base)
	}
	if got := git(t, dir, "log", "-1", "--format=%an <%ae>|%cn <%ce>", head); got != "gogol <gogol@localhost.invalid>|gogol <gogol@localhost.invalid>" {
		t.Errorf("identity %q", got)
	}
	msg := git(t, dir, "log", "-1", "--format=%B", head)
	if !strings.HasPrefix(msg, "gogol: task impl verified (run "+id+", attempt 1, iteration 1)") || strings.Contains(msg, "done") ||
		!strings.Contains(msg, "Gogol-Tree-SHA256: ") {
		t.Errorf("message:\n%s", msg)
	}
	// The run commit holds the guarded task's tree: the shell task's file
	// and the agent's edit.
	if got := git(t, dir, "show", head+":a.go"); got != "cheated" {
		t.Errorf("a.go in the commit = %q", got)
	}
	if got := git(t, dir, "show", head+":notes.txt"); got != "notes" {
		t.Errorf("notes.txt in the commit = %q", got)
	}
	if l := statusLine(t, dir, state, id, "impl"); !strings.Contains(l, "verified at "+head[:12]) {
		t.Errorf("impl status: %s", l)
	}
	if l := statusLine(t, dir, state, id, "notes"); !strings.Contains(l, "verified at tree ") {
		t.Errorf("notes status: %s", l)
	}
	if l := statusLine(t, dir, state, id, "judge"); !strings.Contains(l, "judged at tree ") || strings.Contains(l, "tree changed") {
		t.Errorf("judge status: %s", l)
	}

	// A file changed by hand: status says so, and the approval is refused.
	if err := os.WriteFile(filepath.Join(wt, "src", "a.go"), []byte("package src // by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if l := statusLine(t, dir, state, id, "judge"); !strings.Contains(l, "tree changed") {
		t.Errorf("judge status after the edit: %s", l)
	}
	out, errOut, code = gogol(t, dir, "resume", id, "--approve", "judge", "--state-dir", state)
	if code != 2 {
		t.Fatalf("refused approval: %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"--approve judge refused", "src/a.go", "anchor: tree ", "now:    tree ",
		"--approve judge --accept-changes judge --reason <text>", "--retry judge"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("refusal lacks %q:\n%s", want, errOut)
		}
	}
	if got := git(t, dir, "rev-parse", "refs/heads/"+branch); got != head {
		t.Errorf("refused approval moved the branch")
	}
	if l := statusLine(t, dir, state, id, "judge"); !strings.Contains(l, "needs_human") {
		t.Errorf("judge after refusal: %s", l)
	}

	out, errOut, code = gogol(t, dir, "resume", id, "--approve", "judge", "--accept-changes", "judge", "--reason", "formatter ran", "--state-dir", state)
	if code != 0 {
		t.Fatalf("accepted approval: %d\n%s\n%s", code, out, errOut)
	}
	approved := git(t, dir, "rev-parse", "refs/heads/"+branch)
	if git(t, dir, "rev-parse", approved+"^") != head {
		t.Fatalf("approval commit %s does not build on %s", approved, head)
	}
	amsg := git(t, dir, "log", "-1", "--format=%B", approved)
	for _, want := range []string{"gogol: task judge verified", "Gogol-Decision: approve", "Gogol-Accepted-Tree-SHA256: "} {
		if !strings.Contains(amsg, want) {
			t.Errorf("approval message lacks %q:\n%s", want, amsg)
		}
	}
	if got := git(t, dir, "show", approved+":src/a.go"); got != "package src // by hand" {
		t.Errorf("accepted change not committed: %q", got)
	}
	if l := statusLine(t, dir, state, id, "judge"); !strings.Contains(l, "verified at "+approved[:12]) || !strings.Contains(l, "accepted tree ") {
		t.Errorf("judge status after approval: %s", l)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "judge", "--state-dir", state)
	for _, want := range []string{"# tree: sha256 ", "# accepted tree: sha256 ", "# commit: " + approved + " (made by gogol)"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
	// The operator's main and checkout are unchanged.
	if got := git(t, dir, "rev-parse", "main"); got != base {
		t.Errorf("main moved to %s", got)
	}
	if got := git(t, dir, "status", "--porcelain"); got != "" {
		t.Errorf("operator's checkout changed: %q", got)
	}

	// A branch reset by hand: status says the commits are not on it.
	gitAs(t, wt, "reset", "-q", "--hard", base)
	if l := statusLine(t, dir, state, id, "impl"); !strings.Contains(l, "verified at "+head[:12]+" (not on branch "+branch+")") {
		t.Errorf("impl status after reset: %s", l)
	}
}

// --accept-changes is a usage error without --reason, without --approve
// for the task, and with --reject; nothing changes.
func TestAcceptChangesFlagRules(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--approve", "t", "--accept-changes", "t"}, "--accept-changes t needs --reason"},
		{[]string{"--accept-changes", "t", "--reason", "ok"}, "--accept-changes t needs --approve t"},
		{[]string{"--reject", "t", "--accept-changes", "t", "--reason", "ok"}, "--accept-changes t needs --approve t"},
	} {
		_, errOut, code := gogol(t, dir, append([]string{"resume", "20260101-000000-abcdef", "--state-dir", state}, c.args...)...)
		if code != 2 || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: %d %q", c.args, code, errOut)
		}
	}
	if exists(state) {
		t.Error("a usage error opened the state")
	}
}

// Without a worktree a task is verified at its tree; outside git it has
// no anchor.
func TestStatusAnchorPlainAndNoGit(t *testing.T) {
	t.Parallel()
	noIdentityGit(t)
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	if l := statusLine(t, dir, state, runID(t, out), "implement"); strings.Contains(l, "verified at") {
		t.Errorf("anchor outside git: %s", l)
	}

	gitInit(t, dir, map[string]string{".gitignore": "state/\nxdg/\n", "a.go": "package a\n"})
	out, errOut, code = gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	l := statusLine(t, dir, state, runID(t, out), "implement")
	i := strings.Index(l, "verified at tree ")
	if i < 0 || len(l) < i+len("verified at tree ")+12 {
		t.Fatalf("plain checkout status: %s", l)
	}
	if h := l[i+len("verified at tree "):][:12]; strings.Trim(h, "0123456789abcdef") != "" {
		t.Errorf("hash %q", h)
	}
}

// A worktree run with the sandbox: the agent is confined, gogol still
// commits the verified tree.
func TestRunCommitWithSandbox(t *testing.T) {
	t.Parallel()
	requireSandbox(t)
	dir, wf, state := anchorProject(t)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--sandbox", "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	if !strings.Contains(out, "Sandbox:") {
		t.Errorf("no sandbox line:\n%s", out)
	}
	// impl is committed; judge (reviewed, passes) leaves the same tree, so
	// it records that commit instead of making another.
	n := git(t, dir, "rev-list", "--count", "main..refs/heads/gogol/"+id)
	if n != "1" {
		t.Errorf("%s run commits, want 1", n)
	}
	head := git(t, dir, "rev-parse", "refs/heads/gogol/"+id)
	if got := git(t, dir, "log", "-1", "--format=%an", "refs/heads/gogol/"+id); got != "gogol" {
		t.Errorf("author %q", got)
	}
	for _, task := range []string{"impl", "judge"} {
		if l := statusLine(t, dir, state, id, task); !strings.Contains(l, "verified at "+head[:12]) {
			t.Errorf("%s status: %s", task, l)
		}
	}
	if logs, _, _ := gogol(t, dir, "logs", id, "judge", "--state-dir", state); !strings.Contains(logs, "# commit: "+head+" (the branch head, which already held this tree)") {
		t.Errorf("judge logs:\n%s", logs)
	}
}
