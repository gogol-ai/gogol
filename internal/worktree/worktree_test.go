package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// isolate keeps the developer's git configuration out of a test.
func isolate(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, p, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// emptyRepo is a repository without commits.
func emptyRepo(t *testing.T) string {
	t.Helper()
	isolate(t)
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	return dir
}

// repo is a repository with one commit holding a.txt and services/api/b.txt.
func repo(t *testing.T) string {
	t.Helper()
	dir := emptyRepo(t)
	write(t, dir, ".gitignore", "bin/\n")
	write(t, dir, "a.txt", "a\n")
	write(t, dir, "services/api/b.txt", "b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func TestInspectClean(t *testing.T) {
	dir := repo(t)
	write(t, dir, "bin/out", "ignored")
	info, err := Inspect(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Top != dir || info.Prefix != "" || info.Head != git(t, dir, "rev-parse", "HEAD") {
		t.Errorf("info = %+v", info)
	}
	if len(info.Tracked) != 0 || len(info.Untracked) != 0 || info.Submodules {
		t.Errorf("clean repository reported %+v", info)
	}
}

func TestInspectSubdirectory(t *testing.T) {
	dir := repo(t)
	info, err := Inspect(context.Background(), filepath.Join(dir, "services", "api"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Top != dir || info.Prefix != "services/api" {
		t.Errorf("top %q prefix %q", info.Top, info.Prefix)
	}
}

func TestInspectDirectoryNotInHead(t *testing.T) {
	dir := repo(t)
	write(t, dir, "fresh/x.txt", "x\n")
	if _, err := Inspect(context.Background(), filepath.Join(dir, "fresh")); err == nil || !strings.Contains(err.Error(), "not in HEAD") {
		t.Errorf("err = %v", err)
	}
}

func TestInspectChanges(t *testing.T) {
	dir := repo(t)
	write(t, dir, "a.txt", "changed\n")                                  // unstaged
	write(t, dir, "staged.txt", "new\n")                                 // staged, new
	git(t, dir, "add", "staged.txt")                                     //
	git(t, dir, "mv", "services/api/b.txt", "services/api/renamed name") // staged rename
	write(t, dir, "notes.md", "untracked\n")
	write(t, dir, "bin/out", "ignored")
	info, err := Inspect(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"a.txt": true, "staged.txt": true, "services/api/renamed name": true}
	if len(info.Tracked) != len(want) {
		t.Fatalf("tracked = %q", info.Tracked)
	}
	for _, p := range info.Tracked {
		if !want[p] {
			t.Errorf("unexpected tracked change %q in %q", p, info.Tracked)
		}
	}
	if len(info.Untracked) != 1 || info.Untracked[0] != "notes.md" {
		t.Errorf("untracked = %q", info.Untracked)
	}
}

func TestInspectSubmodulesFile(t *testing.T) {
	dir := repo(t)
	write(t, dir, ".gitmodules", "")
	info, err := Inspect(context.Background(), dir)
	if err != nil || !info.Submodules {
		t.Fatalf("info %+v, err %v", info, err)
	}
}

func TestInspectRefusals(t *testing.T) {
	dir := emptyRepo(t)
	if _, err := Inspect(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "HEAD") {
		t.Errorf("empty repository: err = %v", err)
	}
	plain := t.TempDir()
	if _, err := Inspect(context.Background(), plain); err == nil || !strings.Contains(err.Error(), "not inside a git work tree") {
		t.Errorf("plain directory: err = %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := Inspect(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "git is not on PATH") {
		t.Errorf("no git: err = %v", err)
	}
}

// newWorktree creates a worktree of repo in a directory of its own.
func newWorktree(t *testing.T, dir string) (root, branch string) {
	t.Helper()
	info, err := Inspect(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(t.TempDir(), "worktrees", "r1")
	branch = Branch("r1")
	if err := Create(context.Background(), info.Top, root, branch, info.Head); err != nil {
		t.Fatal(err)
	}
	return root, branch
}

func TestCreateAndVerify(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	root, branch := newWorktree(t, dir)
	if got := git(t, root, "rev-parse", "HEAD"); got != git(t, dir, "rev-parse", "HEAD") {
		t.Errorf("worktree HEAD %s", got)
	}
	if got := git(t, root, "symbolic-ref", "--short", "HEAD"); got != "gogol/r1" {
		t.Errorf("branch %s", got)
	}
	if b, err := os.ReadFile(filepath.Join(root, "services", "api", "b.txt")); err != nil || string(b) != "b\n" {
		t.Errorf("checkout: %q, %v", b, err)
	}
	if err := Verify(ctx, root, branch); err != nil {
		t.Errorf("Verify: %v", err)
	}
	// The operator's checkout is untouched and has the branch only as a ref.
	if st := git(t, dir, "status", "--porcelain"); st != "" {
		t.Errorf("operator's status: %q", st)
	}

	// An existing branch is refused, and nothing is made.
	err := Create(ctx, dir, filepath.Join(t.TempDir(), "x"), branch, "HEAD")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("existing branch: err = %v", err)
	}
}

func TestVerifyProblems(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	root, branch := newWorktree(t, dir)

	// The main checkout is not a linked worktree.
	if err := Verify(ctx, dir, branch); err == nil {
		t.Error("main checkout accepted")
	}
	// A subdirectory is not the top level.
	if err := Verify(ctx, filepath.Join(root, "services"), branch); err == nil || !strings.Contains(err.Error(), "top level") {
		t.Errorf("subdirectory: err = %v", err)
	}
	// Another branch checked out.
	git(t, root, "checkout", "-q", "-b", "other")
	if err := Verify(ctx, root, branch); err == nil || !strings.Contains(err.Error(), "other") {
		t.Errorf("switched branch: err = %v", err)
	}
	git(t, root, "checkout", "-q", "--detach")
	if err := Verify(ctx, root, branch); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Errorf("detached: err = %v", err)
	}
	// Removed directory.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := Verify(ctx, root, branch); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("removed: err = %v", err)
	}
	// A directory that is not in any repository.
	if err := Verify(ctx, t.TempDir(), branch); err == nil {
		t.Error("plain directory accepted")
	}
}

func branchExists(t *testing.T, dir, branch string) bool {
	t.Helper()
	return exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil
}

func TestRemoveMergedBranch(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	root, branch := newWorktree(t, dir)
	res, err := Remove(ctx, root, branch, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.BranchDeleted || res.BranchKept != "" {
		t.Errorf("result %+v", res)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("worktree still there: %v", err)
	}
	if branchExists(t, dir, branch) {
		t.Error("branch still exists")
	}
	if wl := git(t, dir, "worktree", "list", "--porcelain"); strings.Contains(wl, "worktrees") {
		t.Errorf("worktree still registered:\n%s", wl)
	}
}

func TestRemoveDirty(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		dirty func(root string)
	}{
		{"unstaged", func(root string) { write(t, root, "a.txt", "changed\n") }},
		{"staged", func(root string) { write(t, root, "n.txt", "n\n"); git(t, root, "add", "n.txt") }},
		{"untracked", func(root string) { write(t, root, "new.txt", "n\n") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo(t)
			root, branch := newWorktree(t, dir)
			tc.dirty(root)
			_, err := Remove(ctx, root, branch, false)
			var d *ErrDirty
			if !errors.As(err, &d) || len(d.Paths) != 1 {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(root); err != nil || !branchExists(t, dir, branch) {
				t.Fatal("something was removed")
			}
			// --force removes it with its changes; the branch has no commits of its own.
			res, err := Remove(ctx, root, branch, true)
			if err != nil || !res.BranchDeleted {
				t.Fatalf("forced: %+v, %v", res, err)
			}
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Errorf("worktree still there: %v", err)
			}
		})
	}
}

func TestRemoveKeepsUnmergedBranch(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	root, branch := newWorktree(t, dir)
	write(t, root, "work.txt", "work\n")
	git(t, root, "add", "work.txt")
	git(t, root, "commit", "-q", "-m", "work")
	res, err := Remove(ctx, root, branch, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.BranchDeleted || !strings.Contains(res.BranchKept, "not merged into") {
		t.Errorf("result %+v", res)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("worktree still there: %v", err)
	}
	if !branchExists(t, dir, branch) {
		t.Error("unmerged branch was deleted")
	}
}

func TestRemoveMissingWorktree(t *testing.T) {
	dir := repo(t)
	root, branch := newWorktree(t, dir)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := Remove(context.Background(), root, branch, true); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("err = %v", err)
	}
	if !branchExists(t, dir, branch) {
		t.Error("branch deleted")
	}
}

func TestList(t *testing.T) {
	if got := List([]string{"a", "b", "c"}, 2); got != "a, b, and 1 more" {
		t.Errorf("List = %q", got)
	}
}
