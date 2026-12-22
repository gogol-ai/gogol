package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// noIdentity isolates git from the developer's configuration and leaves
// no identity anywhere: not in configuration, not in the environment.
func noIdentity(t *testing.T) {
	t.Helper()
	isolate(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, v := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL",
		"GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE", "GIT_DIR", "GIT_INDEX_FILE", "GIT_WORK_TREE"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
}

// commitRepo is a repository with one commit (made with an identity given
// on the command line only), and a run worktree on branch gogol/r1.
func commitRepo(t *testing.T) (top, root, branch string) {
	t.Helper()
	noIdentity(t)
	top = t.TempDir()
	if r, err := filepath.EvalSymlinks(top); err == nil {
		top = r
	}
	git(t, top, "init", "-q", "-b", "main")
	write(t, top, ".gitignore", "bin/\n")
	write(t, top, "a.txt", "a\n")
	write(t, top, "src/b.txt", "b\n")
	git(t, top, "add", "-A")
	git(t, top, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "-m", "init")
	branch = Branch("r1")
	root = filepath.Join(t.TempDir(), "wt")
	if err := Create(context.Background(), top, root, branch, git(t, top, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	return top, root, branch
}

func msg(task string, n int) Message {
	return Message{Run: "r1", Task: task, Attempt: n, Iteration: 1, TreeSHA256: strings.Repeat("ab", 32)}
}

var at = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

func mustCommit(t *testing.T, root, branch string, m Message) (string, bool) {
	t.Helper()
	sha, made, err := Commit(context.Background(), root, branch, m, at)
	if err != nil {
		t.Fatal(err)
	}
	return sha, made
}

func TestCommitWithoutIdentity(t *testing.T) {
	_, root, branch := commitRepo(t)
	base := git(t, root, "rev-parse", "HEAD")
	write(t, root, "a.txt", "changed\n")
	write(t, root, "new.txt", "new\n")
	sha, made := mustCommit(t, root, branch, msg("impl", 1))
	if !made || sha == base {
		t.Fatalf("sha %s made %v", sha, made)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != sha {
		t.Errorf("branch at %s, want %s", got, sha)
	}
	if got := git(t, root, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%P", sha); got != "gogol <gogol@localhost.invalid>|gogol <gogol@localhost.invalid>|"+base {
		t.Errorf("identity and parent: %s", got)
	}
	if got := git(t, root, "log", "-1", "--format=%at", sha); got != "1797069600" {
		t.Errorf("date %s", got)
	}
	if got := git(t, root, "show", sha+":a.txt"); got != "changed" {
		t.Errorf("a.txt = %q", got)
	}
	if got := git(t, root, "show", sha+":new.txt"); got != "new" {
		t.Errorf("new.txt = %q", got)
	}
	// The worktree's index matches the commit: nothing shows as staged.
	if got := git(t, root, "status", "--porcelain"); got != "" {
		t.Errorf("status after commit: %q", got)
	}
	body := git(t, root, "log", "-1", "--format=%B", sha)
	want := "gogol: task impl verified (run r1, attempt 1, iteration 1)\n\nGogol-Run: r1\nGogol-Task: impl\nGogol-Attempt: 1\nGogol-Iteration: 1\nGogol-Tree-SHA256: " + strings.Repeat("ab", 32)
	if body != want {
		t.Errorf("message:\n%s\nwant:\n%s", body, want)
	}
}

func TestCommitRunsNoHooksAndDoesNotSign(t *testing.T) {
	top, root, branch := commitRepo(t)
	hooks := filepath.Join(top, ".git", "hooks")
	marker := filepath.Join(t.TempDir(), "ran")
	for _, h := range []string{"pre-commit", "commit-msg", "post-index-change", "post-commit", "reference-transaction", "prepare-commit-msg"} {
		script := "#!/bin/sh\necho " + h + " >> " + marker + "\nexit 1\n"
		if err := os.WriteFile(filepath.Join(hooks, h), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, top, "config", "commit.gpgSign", "true")
	git(t, top, "config", "gpg.program", "false")
	write(t, root, "a.txt", "hooked\n")
	sha, made := mustCommit(t, root, branch, msg("impl", 1))
	if !made {
		t.Fatal("no commit")
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Errorf("hooks ran: %s", b)
	}
	if got := git(t, root, "cat-file", "commit", sha); strings.Contains(got, "gpgsig") {
		t.Errorf("signed commit: %s", got)
	}
}

func TestCommitContent(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "bin/out", "ignored\n")
	if err := os.Remove(filepath.Join(root, "src", "b.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, root, "staged-then-removed.txt", "x\n")
	git(t, root, "add", "staged-then-removed.txt")
	if err := os.Remove(filepath.Join(root, "staged-then-removed.txt")); err != nil {
		t.Fatal(err)
	}
	sha, _ := mustCommit(t, root, branch, msg("impl", 1))
	files := git(t, root, "ls-tree", "-r", "--name-only", sha)
	if files != ".gitignore\na.txt" {
		t.Errorf("committed files:\n%s", files)
	}
}

func TestCommitOnAgentCommit(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "agent part\n")
	git(t, root, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "commit", "-q", "-am", "agent's own")
	agent := git(t, root, "rev-parse", "HEAD")
	write(t, root, "rest.txt", "rest\n")
	sha, made := mustCommit(t, root, branch, msg("impl", 1))
	if !made {
		t.Fatal("no commit")
	}
	if p := git(t, root, "log", "-1", "--format=%P", sha); p != agent {
		t.Errorf("parent %s, want the agent's commit %s", p, agent)
	}
	if got := git(t, root, "show", sha+":rest.txt"); got != "rest" {
		t.Errorf("rest.txt = %q", got)
	}
}

func TestCommitUnchangedTreeReusesHead(t *testing.T) {
	_, root, branch := commitRepo(t)
	head := git(t, root, "rev-parse", "HEAD")
	sha, made := mustCommit(t, root, branch, msg("impl", 1))
	if made || sha != head {
		t.Errorf("sha %s made %v, want head %s", sha, made, head)
	}
	// Idempotent: a second commit of the same tree reuses the first.
	write(t, root, "a.txt", "x\n")
	first, _ := mustCommit(t, root, branch, msg("impl", 2))
	again, made := mustCommit(t, root, branch, msg("impl", 2))
	if made || again != first {
		t.Errorf("second commit %s made %v, want %s", again, made, first)
	}
}

func TestCommitRefusesMovedBranch(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	beforeUpdateRef = func() {
		cmd := exec.Command("git", "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "--allow-empty", "-m", "moved")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(t.TempDir(), "idx"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("move branch: %v %s", err, out)
		}
	}
	defer func() { beforeUpdateRef = nil }()
	moved := ""
	_, _, err := Commit(context.Background(), root, branch, msg("impl", 1), at)
	moved = git(t, root, "rev-parse", "refs/heads/"+branch)
	if err == nil || !strings.Contains(err.Error(), "moved") {
		t.Fatalf("err = %v", err)
	}
	if got := git(t, root, "log", "-1", "--format=%s", moved); got != "moved" {
		t.Errorf("branch head %q, want the other writer's commit", got)
	}
}

func TestCommitRefusesOtherBranchOrDetached(t *testing.T) {
	top, root, branch := commitRepo(t)
	main := git(t, top, "rev-parse", "main")
	git(t, root, "checkout", "-q", "-b", "other")
	write(t, root, "a.txt", "x\n")
	if _, _, err := Commit(context.Background(), root, branch, msg("impl", 1), at); err == nil || !strings.Contains(err.Error(), "other") {
		t.Errorf("other branch: err = %v", err)
	}
	git(t, root, "checkout", "-q", "--detach")
	if _, _, err := Commit(context.Background(), root, branch, msg("impl", 1), at); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Errorf("detached: err = %v", err)
	}
	for _, b := range []string{"other", branch} {
		if got := git(t, top, "rev-parse", b); got != main {
			t.Errorf("branch %s moved to %s", b, got)
		}
	}
}

// A file rewritten with the same size and its old times restored is
// committed with its new content: the index is rebuilt without stat data.
func TestCommitComparesContentNotStat(t *testing.T) {
	_, root, branch := commitRepo(t)
	// Make git trust stat data as far as it can, so that the forgery would
	// fool a stat-based comparison.
	git(t, root, "config", "core.trustctime", "false")
	git(t, root, "config", "core.checkStat", "minimal")
	p := filepath.Join(root, "a.txt")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	git(t, root, "update-index", "--refresh")
	if err := os.WriteFile(p, []byte("Z\n"), 0o644); err != nil { // same size as "a\n"
		t.Fatal(err)
	}
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "diff", "--quiet").CombinedOutput(); err != nil {
		t.Logf("git diff sees the forged change anyway: %s", out)
	} else {
		t.Log("git diff is fooled by the forged stat data")
	}
	sha, made := mustCommit(t, root, branch, msg("impl", 1))
	if !made {
		t.Fatal("forged change not committed")
	}
	if got := git(t, root, "show", sha+":a.txt"); got != "Z" {
		t.Errorf("a.txt = %q, want the new content", got)
	}
}

// Run commits in the linked worktree leave the operator's checkout, its
// index and every other branch as they were.
func TestCommitLeavesOperatorUntouched(t *testing.T) {
	top, root, branch := commitRepo(t)
	write(t, top, "a.txt", "operator's edit\n")
	write(t, top, "staged.txt", "staged\n")
	git(t, top, "add", "staged.txt")
	before := map[string]string{
		"main":   git(t, top, "rev-parse", "main"),
		"HEAD":   git(t, top, "symbolic-ref", "HEAD"),
		"status": git(t, top, "status", "--porcelain"),
		"index":  git(t, top, "ls-files", "-s"),
		"refs":   git(t, top, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/main"),
	}
	write(t, root, "a.txt", "run\n")
	mustCommit(t, root, branch, msg("impl", 1))
	write(t, root, "c.txt", "run\n")
	mustCommit(t, root, branch, msg("impl2", 1))
	after := map[string]string{
		"main":   git(t, top, "rev-parse", "main"),
		"HEAD":   git(t, top, "symbolic-ref", "HEAD"),
		"status": git(t, top, "status", "--porcelain"),
		"index":  git(t, top, "ls-files", "-s"),
		"refs":   git(t, top, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/main"),
	}
	for k := range before {
		if before[k] != after[k] {
			t.Errorf("%s changed:\n%s\n->\n%s", k, before[k], after[k])
		}
	}
	if b, _ := os.ReadFile(filepath.Join(top, "a.txt")); string(b) != "operator's edit\n" {
		t.Errorf("operator's file changed: %q", b)
	}
}

func TestHeadTrailers(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	m := msg("impl", 3)
	m.Decision, m.AcceptedTree = "approve", strings.Repeat("cd", 32)
	sha, _ := mustCommit(t, root, branch, m)
	tr, err := HeadTrailers(context.Background(), root, "refs/heads/"+branch)
	if err != nil {
		t.Fatal(err)
	}
	if !Names(tr, "r1", "impl", 3) || tr[TrailerDecision] != "approve" || tr[TrailerAcceptedTree] != strings.Repeat("cd", 32) ||
		tr[TrailerTree] != strings.Repeat("ab", 32) || tr[TrailerIteration] != "1" {
		t.Errorf("trailers %v", tr)
	}
	if Names(tr, "r1", "impl", 2) || Names(tr, "r2", "impl", 3) || Names(tr, "r1", "other", 3) {
		t.Error("Names matches another attempt")
	}
	_ = sha

	// No trailers.
	git(t, root, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "--allow-empty", "-m", "plain subject")
	if tr, err := HeadTrailers(context.Background(), root, "HEAD"); err != nil || len(tr) != 0 {
		t.Errorf("plain commit: %v %v", tr, err)
	}
	// A trailer-like line in the body, followed by prose, is not a trailer.
	git(t, root, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "--allow-empty",
		"-m", "subject", "-m", "Gogol-Run: r1\nGogol-Task: impl\nGogol-Attempt: 3", "-m", "and then some prose.")
	if tr, err := HeadTrailers(context.Background(), root, "HEAD"); err != nil || len(tr) != 0 {
		t.Errorf("body with trailer-like lines: %v %v", tr, err)
	}
}

func TestIsAncestor(t *testing.T) {
	_, root, branch := commitRepo(t)
	base := git(t, root, "rev-parse", "HEAD")
	write(t, root, "a.txt", "x\n")
	sha, _ := mustCommit(t, root, branch, msg("impl", 1))
	ctx := context.Background()
	for _, c := range []struct {
		sha  string
		want bool
	}{{sha, true}, {base, true}} {
		if got, err := IsAncestor(ctx, root, c.sha, "refs/heads/"+branch); err != nil || got != c.want {
			t.Errorf("IsAncestor(%s) = %v, %v", c.sha, got, err)
		}
	}
	git(t, root, "reset", "-q", "--hard", base)
	if got, err := IsAncestor(ctx, root, sha, "refs/heads/"+branch); err != nil || got {
		t.Errorf("after reset: %v, %v", got, err)
	}
	if got, err := IsAncestor(ctx, root, strings.Repeat("0", 40), "refs/heads/"+branch); err != nil || got {
		t.Errorf("unknown sha: %v, %v", got, err)
	}
	if got, err := IsAncestor(ctx, root, "1234567890abcdef1234567890abcdef12345678", "refs/heads/"+branch); err != nil || got {
		t.Errorf("unknown sha: %v, %v", got, err)
	}
}

func mustPrepare(t *testing.T, root, branch string) Prepared {
	t.Helper()
	p, err := Prepare(context.Background(), root, branch, msg("impl", 1), at)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func publishReason(t *testing.T, root, branch string, p Prepared) error {
	t.Helper()
	err := Publish(context.Background(), root, branch, p, "gogol: test")
	if err == nil {
		return nil
	}
	var pe *PublishError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a *PublishError", err)
	}
	return pe.Reason
}

func TestPrepareDoesNotMoveBranch(t *testing.T) {
	_, root, branch := commitRepo(t)
	head := git(t, root, "rev-parse", "HEAD")
	write(t, root, "a.txt", "x\n")
	p := mustPrepare(t, root, branch)
	if p.Parent != head || p.Commit == head || p.Unchanged {
		t.Fatalf("prepared %+v, parent want %s", p, head)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != head {
		t.Errorf("branch moved to %s", got)
	}
	if got := git(t, root, "rev-parse", p.Commit+"^"); got != head {
		t.Errorf("parent of P %s, want %s", got, head)
	}
	if err := Publish(context.Background(), root, branch, p, "gogol: test"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Commit {
		t.Errorf("branch at %s, want P %s", got, p.Commit)
	}
	// Publishing again is a no-op.
	if err := Publish(context.Background(), root, branch, p, "gogol: test"); err != nil {
		t.Errorf("second publish: %v", err)
	}
}

func TestPrepareUnchanged(t *testing.T) {
	_, root, branch := commitRepo(t)
	head := git(t, root, "rev-parse", "HEAD")
	p := mustPrepare(t, root, branch)
	if !p.Unchanged || p.Commit != head || p.Parent != head {
		t.Fatalf("prepared %+v, want unchanged at %s", p, head)
	}
	if err := publishReason(t, root, branch, p); err != nil {
		t.Errorf("publish unchanged: %v", err)
	}
	// Unchanged with the branch moved on is branch_moved.
	git(t, root, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "--allow-empty", "-m", "outside")
	if err := publishReason(t, root, branch, p); err != ErrBranchMoved {
		t.Errorf("moved unchanged: %v", err)
	}
}

func TestPublishBranchMovedByOutsideCommit(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	p := mustPrepare(t, root, branch)
	git(t, root, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "--allow-empty", "-m", "outside")
	outside := git(t, root, "rev-parse", "HEAD")
	err := Publish(context.Background(), root, branch, p, "gogol: test")
	var pe *PublishError
	if !errors.As(err, &pe) || pe.Reason != ErrBranchMoved || pe.Head != outside || pe.Parent != p.Parent || pe.Commit != p.Commit {
		t.Fatalf("err = %v", err)
	}
	for _, s := range []string{p.Parent, p.Commit, outside} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not name %s", err, s)
		}
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != outside {
		t.Errorf("branch at %s, want the outside commit", got)
	}
}

func TestPublishCommitMissing(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	p := mustPrepare(t, root, branch)
	p.Commit = strings.Repeat("1", len(p.Commit))
	if err := publishReason(t, root, branch, p); err != ErrCommitMissing {
		t.Errorf("err = %v, want commit_missing", err)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Parent {
		t.Errorf("branch moved to %s", got)
	}
}

// HEAD naming another branch is branch_moved whatever that branch's head
// is, also P or O, and no branch moves.
func TestPublishHEADOnAnotherBranch(t *testing.T) {
	for _, at := range []string{"P", "O", "unchanged"} {
		t.Run(at, func(t *testing.T) {
			_, root, branch := commitRepo(t)
			if at != "unchanged" {
				write(t, root, "a.txt", "x\n")
			}
			p := mustPrepare(t, root, branch)
			target := p.Parent
			if at == "P" {
				target = p.Commit
			}
			git(t, root, "checkout", "-q", "-b", "other", target)
			err := Publish(context.Background(), root, branch, p, "gogol: test")
			var pe *PublishError
			if !errors.As(err, &pe) || pe.Reason != ErrBranchMoved || pe.HEAD != "other" {
				t.Fatalf("err = %v", err)
			}
			if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Parent {
				t.Errorf("branch moved to %s", got)
			}
			if got := git(t, root, "rev-parse", "refs/heads/other"); got != target {
				t.Errorf("other moved to %s", got)
			}
			git(t, root, "checkout", "-q", "--detach")
			if err := publishReason(t, root, branch, p); err != ErrBranchMoved {
				t.Errorf("detached: %v", err)
			}
		})
	}
}

func TestPublishBranchDeleted(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	p := mustPrepare(t, root, branch)
	git(t, root, "checkout", "-q", "--detach")
	git(t, root, "branch", "-q", "-D", branch)
	err := Publish(context.Background(), root, branch, p, "gogol: test")
	var pe *PublishError
	if !errors.As(err, &pe) || pe.Reason != ErrBranchMoved || pe.Head != "" {
		t.Fatalf("err = %v", err)
	}
}

// An update-ref that fails while the branch still names the expected
// parent is an error to retry, not branch_moved: the branch is left at O
// and a second Publish succeeds.
func TestPublishLockedRefIsNotBranchMoved(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	p, err := Prepare(context.Background(), root, branch, msg("impl", 1), at)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(git(t, root, "rev-parse", "--path-format=absolute", "--git-common-dir"), "refs", "heads", branch+".lock")
	beforeUpdateRef = func() {
		if err := os.WriteFile(lock, nil, 0o644); err != nil {
			t.Error(err)
		}
	}
	err = Publish(context.Background(), root, branch, p, "test")
	beforeUpdateRef = nil
	var pe *PublishError
	if err == nil || errors.As(err, &pe) {
		t.Fatalf("err = %v, want a plain error", err)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Parent {
		t.Fatalf("branch at %s, want O", got)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := Publish(context.Background(), root, branch, p, "test"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Commit {
		t.Errorf("branch at %s, want P", got)
	}
}

// failingGit puts a git first on PATH that fails, as git does, while the
// returned file exists, for a command line naming sub; otherwise it runs
// the real git.
func failingGit(t *testing.T, sub string) (flag string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	flag = filepath.Join(dir, "fail")
	script := "#!/bin/sh\ncase \" $* \" in *\" " + sub + " \"*) if [ -e '" + flag + "' ]; then echo 'fatal: injected failure' >&2; exit 128; fi;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return flag
}

// A git command that fails to read the state decides nothing: Publish
// returns a plain error, the branch stays at O, and a later Publish moves
// it.
func TestPublishGitFailuresAreNotDecisions(t *testing.T) {
	for _, sub := range []string{"for-each-ref", "symbolic-ref", "cat-file", "update-ref"} {
		t.Run(sub, func(t *testing.T) {
			_, root, branch := commitRepo(t)
			write(t, root, "a.txt", "x\n")
			p, err := Prepare(context.Background(), root, branch, msg("impl", 1), at)
			if err != nil {
				t.Fatal(err)
			}
			flag := failingGit(t, sub)
			if err := os.WriteFile(flag, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			err = Publish(context.Background(), root, branch, p, "test")
			var pe *PublishError
			if err == nil || errors.As(err, &pe) {
				t.Fatalf("err = %v, want a plain error", err)
			}
			if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Parent {
				t.Fatalf("branch at %s, want O", got)
			}
			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			if err := Publish(context.Background(), root, branch, p, "test"); err != nil {
				t.Fatal(err)
			}
			if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Commit {
				t.Errorf("branch at %s, want P", got)
			}
		})
	}
}

// A cancelled context decides nothing either.
func TestPublishCancelledIsNotADecision(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	p, err := Prepare(context.Background(), root, branch, msg("impl", 1), at)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = Publish(ctx, root, branch, p, "test")
	var pe *PublishError
	if !errors.Is(err, context.Canceled) || errors.As(err, &pe) {
		t.Fatalf("err = %v", err)
	}
	if got := git(t, root, "rev-parse", "refs/heads/"+branch); got != p.Parent {
		t.Errorf("branch at %s, want O", got)
	}
}

// What git confirms is decided: a deleted branch, a detached HEAD and a
// missing commit.
func TestPublishConfirmedStates(t *testing.T) {
	prepared := func(t *testing.T) (string, string, string, Prepared) {
		top, root, branch := commitRepo(t)
		write(t, root, "a.txt", "x\n")
		p, err := Prepare(context.Background(), root, branch, msg("impl", 1), at)
		if err != nil {
			t.Fatal(err)
		}
		return top, root, branch, p
	}
	want := func(t *testing.T, err error, reason error, head, HEAD string) {
		t.Helper()
		var pe *PublishError
		if !errors.As(err, &pe) || pe.Reason != reason || pe.Head != head || pe.HEAD != HEAD {
			t.Fatalf("err = %#v (%v)", pe, err)
		}
	}
	t.Run("branch deleted", func(t *testing.T) {
		_, root, branch, p := prepared(t)
		git(t, root, "update-ref", "-d", "refs/heads/"+branch)
		want(t, Publish(context.Background(), root, branch, p, "test"), ErrBranchMoved, "", branch)
	})
	t.Run("detached", func(t *testing.T) {
		_, root, branch, p := prepared(t)
		git(t, root, "checkout", "-q", "--detach")
		want(t, Publish(context.Background(), root, branch, p, "test"), ErrBranchMoved, p.Parent, "detached")
	})
	t.Run("commit missing", func(t *testing.T) {
		_, root, branch, p := prepared(t)
		p.Commit = strings.Repeat("1", len(p.Commit))
		want(t, Publish(context.Background(), root, branch, p, "test"), ErrCommitMissing, p.Parent, branch)
	})
	t.Run("not a commit", func(t *testing.T) {
		_, root, branch, p := prepared(t)
		p.Commit = git(t, root, "rev-parse", p.Parent+"^{tree}")
		want(t, Publish(context.Background(), root, branch, p, "test"), ErrCommitMissing, p.Parent, branch)
	})
}

// HEAD switched away while update-ref fails, the branch still at O: the
// state git confirms is branch_moved.
func TestPublishHEADSwitchedDuringFailedCAS(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "x\n")
	p, err := Prepare(context.Background(), root, branch, msg("impl", 1), at)
	if err != nil {
		t.Fatal(err)
	}
	flag := failingGit(t, "update-ref")
	beforeUpdateRef = func() {
		_ = os.WriteFile(flag, nil, 0o644)
		git(t, root, "checkout", "-q", "--detach")
	}
	err = Publish(context.Background(), root, branch, p, "test")
	beforeUpdateRef = nil
	var pe *PublishError
	if !errors.As(err, &pe) || pe.Reason != ErrBranchMoved || pe.HEAD != "detached" || pe.Head != p.Parent {
		t.Fatalf("err = %v", err)
	}
}
