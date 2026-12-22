package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// linkedWorktree is a repository with a linked worktree on branch
// gogol/run, as a run's worktree is; it returns the worktree's root.
func linkedWorktree(t *testing.T) string {
	t.Helper()
	dir := repo(t)
	root := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", "-b", "gogol/run", root)
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	return root
}

// gitState is what a competing git command must not change: HEAD, the
// branch, the index's tree and the working tree's files.
func gitState(t *testing.T, root string) string {
	t.Helper()
	files := []string{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Name() == ".git" {
			if d != nil && d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && d.Name() != ".git" {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			files = append(files, rel+"="+string(b))
		}
		return nil
	})
	return strings.Join([]string{
		git(t, root, "rev-parse", "HEAD"),
		git(t, root, "symbolic-ref", "-q", "HEAD"),
		git(t, root, "ls-files", "-s"), // reads the index without taking its lock
		strings.Join(files, ","),
	}, "|")
}

// ResetIndex drops staged changes and leaves every file as it is.
func TestResetIndex(t *testing.T) {
	ctx := context.Background()
	root := linkedWorktree(t)
	head := git(t, root, "rev-parse", "HEAD")
	write(t, root, "a.txt", "staged\n")
	write(t, root, "new.txt", "new\n")
	git(t, root, "add", "-A")
	write(t, root, "a.txt", "worktree\n")
	if err := ResetIndex(ctx, root, head, "r1"); err != nil {
		t.Fatal(err)
	}
	if got, want := git(t, root, "write-tree"), git(t, root, "rev-parse", head+"^{tree}"); got != want {
		t.Fatalf("index tree %s, head tree %s", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "worktree\n" {
		t.Fatalf("a.txt = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "new.txt")); string(b) != "new\n" {
		t.Fatalf("new.txt = %q", b)
	}
	if st := git(t, root, "status", "--porcelain"); !strings.Contains(st, "?? new.txt") || !strings.Contains(st, "M a.txt") {
		t.Fatalf("status = %q", st)
	}
	if err := ResetIndex(ctx, root, strings.Repeat("0", 40), "r1"); err == nil {
		t.Fatal("an index for a missing commit was written")
	}
	if err := ResetIndex(ctx, t.TempDir(), head, "r1"); err == nil {
		t.Fatal("an index outside a repository was written")
	}
}

func TestReadBranchAndRefFormat(t *testing.T) {
	ctx := context.Background()
	root := linkedWorktree(t)
	st, err := ReadBranch(ctx, root, "gogol/run")
	if err != nil || st.Head != git(t, root, "rev-parse", "HEAD") || st.HEAD != "gogol/run" {
		t.Fatalf("state = %+v, %v", st, err)
	}
	git(t, root, "checkout", "-q", "--detach")
	if st, err := ReadBranch(ctx, root, "gogol/run"); err != nil || st.HEAD != "detached" {
		t.Fatalf("detached = %+v, %v", st, err)
	}
	if _, err := ReadBranch(ctx, t.TempDir(), "gogol/run"); err == nil {
		t.Fatal("a branch read outside a repository")
	}
	if f, err := RefFormat(ctx, root); err != nil || f != "files" {
		t.Fatalf("ref format = %q, %v", f, err)
	}
}

func owner() LockOwner { return LockOwner{Purpose: "rollback", Run: "r1", Task: "build", Attempt: 2} }

// While gogol holds the three locks no git command that takes one of them
// changes HEAD, the branch, the index or a file.
func TestLockGitHoldsGitOff(t *testing.T) {
	ctx := context.Background()
	root := linkedWorktree(t)
	git(t, root, "branch", "other")
	write(t, root, "a.txt", "dirty\n")
	before := gitState(t, root)
	var points []string
	l, err := LockGit(ctx, root, "gogol/run", owner(), func(p string) { points = append(points, p) })
	if err != nil {
		t.Fatal(err)
	}
	want := "lock:prepared:index lock:linked:index lock:prepared:HEAD lock:linked:HEAD lock:prepared:branch lock:linked:branch"
	if strings.Join(points, " ") != want {
		t.Fatalf("points = %v", points)
	}
	for _, args := range [][]string{
		{"checkout", "-q", "other"},
		{"switch", "-q", "other"},
		{"reset", "-q", "--hard"},
		{"add", "-A"},
		{"commit", "-q", "-am", "x"},
		{"update-ref", "refs/heads/gogol/run", "other"},
		{"stash"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("git %v succeeded while locked: %s", args, out)
		}
		if got := gitState(t, root); got != before {
			t.Fatalf("git %v changed the state:\n%s\n%s", args, before, got)
		}
	}
	// gogol writes the index itself while it holds the lock.
	if err := ResetIndex(ctx, root, git(t, root, "rev-parse", "HEAD"), "r1"); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if held, err := HeldLocks(ctx, root, "gogol/run"); err != nil || len(held) != 0 {
		t.Fatalf("held after release: %v, %v", held, err)
	}
	git(t, root, "checkout", "-q", "other")
}

// A lock gogol did not write is never replaced or removed; the locks taken
// before it are released.
func TestLockGitForeignLock(t *testing.T) {
	ctx := context.Background()
	root := linkedWorktree(t)
	dirs, err := readGitDirs(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(dirs.common, "refs", "heads", "gogol", "run.lock")
	if err := os.WriteFile(foreign, []byte("git's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LockGit(ctx, root, "gogol/run", owner(), nil)
	var fe *ForeignLockError
	if !errors.As(err, &fe) || fe.Path != foreign {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(foreign); string(b) != "git's\n" {
		t.Fatalf("foreign lock = %q", b)
	}
	held, _ := HeldLocks(ctx, root, "gogol/run")
	if len(held) != 1 || held[0] != foreign {
		t.Fatalf("held = %v", held)
	}
	removed, found, err := StaleLocks(ctx, root, "gogol/run", "r1")
	if err != nil || len(removed) != 0 || len(found) != 1 || found[0] != foreign {
		t.Fatalf("stale = %v %v %v", removed, found, err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("foreign lock removed")
	}
}

// A gogol killed while taking or holding the locks leaves complete lock
// files and private files, which StaleLocks of its run removes, and only
// of its run.
func TestStaleLocks(t *testing.T) {
	ctx := context.Background()
	root := linkedWorktree(t)
	stop := errors.New("killed")
	for _, at := range []string{"lock:prepared:index", "lock:linked:HEAD", "lock:linked:branch"} {
		func() {
			defer func() {
				if r := recover(); r != nil && r != stop {
					panic(r)
				}
			}()
			_, _ = LockGit(ctx, root, "gogol/run", owner(), func(p string) {
				if p == at {
					panic(stop) // as a kill: nothing after it runs
				}
			})
		}()
		removed, foreign, err := StaleLocks(ctx, root, "gogol/run", "r1")
		if err != nil || len(foreign) != 0 || len(removed) == 0 {
			t.Fatalf("%s: removed %v foreign %v err %v", at, removed, foreign, err)
		}
		if held, _ := HeldLocks(ctx, root, "gogol/run"); len(held) != 0 {
			t.Fatalf("%s: held %v", at, held)
		}
		dirs, _ := readGitDirs(ctx, root)
		for _, d := range []string{dirs.own, dirs.common} {
			if m, _ := filepath.Glob(filepath.Join(d, "gogol-*.tmp")); len(m) != 0 {
				t.Fatalf("%s: private files left: %v", at, m)
			}
		}
	}
	// Another run's lock is left for that run's resume.
	other := LockOwner{Purpose: "checkpoint", Run: "r2", Task: "t", Attempt: 1}
	l, err := LockGit(ctx, root, "gogol/run", other, nil)
	if err != nil {
		t.Fatal(err)
	}
	if removed, foreign, err := StaleLocks(ctx, root, "gogol/run", "r1"); err != nil || len(removed)+len(foreign) != 0 {
		t.Fatalf("r1 removed %v foreign %v", removed, foreign)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestLockOwnerParse(t *testing.T) {
	o := owner()
	if got, ok := lockOwner([]byte(lockContent(o))); !ok || got != o {
		t.Fatalf("round trip = %+v %v", got, ok)
	}
	for _, s := range []string{"", "gogol rollback r1 build 2", "gogol other r1 build 2\n", "x rollback r1 build 2\n", "gogol rollback r1 build x\n"} {
		if _, ok := lockOwner([]byte(s)); ok {
			t.Errorf("%q parsed as gogol's", s)
		}
	}
}

// Two lanes of one run take their locks at once: their branches' locks
// are prepared in the common git directory they share, each under its own
// private file, so both are published with their own owner and both
// release.
func TestLockGitLanesAtOnce(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	var roots [2]string
	for i, b := range []string{"gogol/run-a", "gogol/run-b"} {
		roots[i] = filepath.Join(t.TempDir(), "wt")
		git(t, dir, "worktree", "add", "-q", "-b", b, roots[i])
	}
	owners := [2]LockOwner{{Purpose: "checkpoint", Run: "r1", Task: "a", Attempt: 1}, {Purpose: "checkpoint", Run: "r1", Task: "b", Attempt: 1}}
	// Both private files of the branches' locks are written before either
	// is published.
	var prepared sync.WaitGroup
	prepared.Add(2)
	var wg sync.WaitGroup
	locks, errs := [2]*GitLocks{}, [2]error{}
	for i := range roots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			locks[i], errs[i] = LockGit(ctx, roots[i], []string{"gogol/run-a", "gogol/run-b"}[i], owners[i], func(p string) {
				if p == "lock:prepared:branch" {
					prepared.Done()
					prepared.Wait()
				}
			})
		}()
	}
	wg.Wait()
	for i := range roots {
		if errs[i] != nil {
			t.Fatalf("lane %d: %v", i, errs[i])
		}
	}
	dirs, _ := readGitDirs(ctx, roots[0])
	for i, b := range []string{"gogol/run-a", "gogol/run-b"} {
		got, err := os.ReadFile(filepath.Join(dirs.common, "refs", "heads", b+".lock"))
		if err != nil || string(got) != lockContent(owners[i]) {
			t.Fatalf("lock of %s holds %q (%v), want %q", b, got, err, lockContent(owners[i]))
		}
	}
	for i := range locks {
		if err := locks[i].Release(); err != nil {
			t.Fatalf("release lane %d: %v", i, err)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(dirs.common, "gogol-*.tmp")); len(m) != 0 {
		t.Fatalf("private files left: %v", m)
	}
}
