package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var opID = []string{"-c", "user.name=op", "-c", "user.email=op@example.com"}

// opCommit commits everything in dir as the operator.
func opCommit(t *testing.T, dir, m string) string {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, append(append([]string{}, opID...), "commit", "-q", "-m", m)...)
	return git(t, dir, "rev-parse", "HEAD")
}

// runCommit commits the worktree's tree on its branch as gogol.
func runCommit(t *testing.T, root, branch, task string) string {
	t.Helper()
	sha, made, err := Commit(context.Background(), root, branch, msg(task, 1), at)
	if err != nil || !made {
		t.Fatalf("commit: %v %v", made, err)
	}
	return sha
}

func TestLandMessage(t *testing.T) {
	m := LandMessage{Run: "r1", TreeSHA256: strings.Repeat("ab", 32), AcceptedTree: strings.Repeat("cd", 32)}
	want := "gogol: land run r1 (changes not in a run commit)\n\nGogol-Run: r1\nGogol-Kind: land\nGogol-Tree-SHA256: " +
		strings.Repeat("ab", 32) + "\nGogol-Accepted-Tree-SHA256: " + strings.Repeat("cd", 32) + "\n"
	if got := m.String(); got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	if got := (LandMessage{Run: "r1"}).String(); strings.Contains(got, TrailerTree) {
		t.Errorf("without an anchor: %q", got)
	}
	_, root, branch := commitRepo(t)
	write(t, root, "c.txt", "c\n")
	sha, made, err := Commit(context.Background(), root, branch, m, at)
	if err != nil || !made {
		t.Fatal(made, err)
	}
	tr, err := HeadTrailers(context.Background(), root, sha)
	if err != nil {
		t.Fatal(err)
	}
	if !IsLandCommit(tr, "r1") || IsLandCommit(tr, "r2") || Names(tr, "r1", "", 0) {
		t.Errorf("trailers %v: IsLandCommit/Names wrong", tr)
	}
	if got := git(t, root, "log", "-1", "--format=%an <%ae>|%cn", sha); got != "gogol <gogol@localhost.invalid>|gogol" {
		t.Errorf("identity = %q", got)
	}
	if got := git(t, root, "reflog", "-1", "--format=%gs", branch); got != "gogol: land" {
		t.Errorf("reflog = %q", got)
	}
	write(t, root, "d.txt", "d\n")
	run := runCommit(t, root, branch, "build")
	tr, _ = HeadTrailers(context.Background(), root, run)
	if IsLandCommit(tr, "r1") {
		t.Errorf("a run commit is not a land commit: %v", tr)
	}
}

func TestCheckout(t *testing.T) {
	top, root, _ := commitRepo(t)
	ctx := context.Background()
	c, err := Checkout(ctx, filepath.Join(top, "src"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Top != top || c.Branch != "main" || c.Head != git(t, top, "rev-parse", "HEAD") || len(c.Tracked) != 0 || c.InProgress != "" || c.VerifySignatures {
		t.Errorf("checkout = %+v", c)
	}
	if same, err := SameRepository(ctx, top, root); err != nil || !same {
		t.Errorf("main and linked worktree: same=%v err=%v", same, err)
	}
	other := t.TempDir()
	git(t, other, "init", "-q")
	write(t, other, "x", "x")
	opCommit(t, other, "x")
	if same, _ := SameRepository(ctx, top, other); same {
		t.Error("another repository is the same")
	}

	write(t, top, "a.txt", "changed\n")
	write(t, top, "src/b.txt", "staged\n")
	git(t, top, "add", "src/b.txt")
	write(t, top, "new/u.txt", "u")
	git(t, top, "config", "merge.verifySignatures", "true")
	c, _ = Checkout(ctx, top)
	if strings.Join(c.Tracked, ",") != "a.txt,src/b.txt" || strings.Join(c.Untracked, ",") != "new/u.txt" || !c.VerifySignatures {
		t.Errorf("dirty checkout = %+v", c)
	}
	git(t, top, "config", "--unset", "merge.verifySignatures")
	git(t, top, "checkout", "-q", "--", ".")
	git(t, top, "reset", "-q")

	git(t, top, "checkout", "-q", "--detach")
	if c, _ = Checkout(ctx, top); c.Branch != "" {
		t.Errorf("detached: branch %q", c.Branch)
	}
	git(t, top, "checkout", "-q", "main")
}

func TestCheckoutInProgress(t *testing.T) {
	for _, op := range []string{"merge", "rebase", "cherry-pick"} {
		t.Run(op, func(t *testing.T) {
			top, _, _ := commitRepo(t)
			git(t, top, "switch", "-q", "-c", "side")
			write(t, top, "a.txt", "side\n")
			side := opCommit(t, top, "side")
			git(t, top, "switch", "-q", "main")
			write(t, top, "a.txt", "main\n")
			opCommit(t, top, "main")
			args := map[string][]string{"merge": {"merge", side}, "rebase": {"rebase", "side"}, "cherry-pick": {"cherry-pick", side}}[op]
			cmd := append(append([]string{}, opID...), args...)
			if _, err := run(context.Background(), top, cmd...); err == nil {
				t.Fatalf("%s did not stop on a conflict", op)
			}
			c, err := Checkout(context.Background(), top)
			if err != nil {
				t.Fatal(err)
			}
			if c.InProgress != op {
				t.Errorf("in progress = %q, want %q", c.InProgress, op)
			}
		})
	}
}

// ffRepo is commitRepo with two run commits on the run branch.
func ffRepo(t *testing.T) (top, root, branch, base, tip string) {
	top, root, branch = commitRepo(t)
	base = git(t, top, "rev-parse", "HEAD")
	write(t, root, "a.txt", "run 1\n")
	runCommit(t, root, branch, "one")
	write(t, root, "src/new.txt", "new\n")
	tip = runCommit(t, root, branch, "two")
	return
}

func TestFastForward(t *testing.T) {
	top, _, _, base, tip := ffRepo(t)
	ctx := context.Background()
	write(t, top, "notes.txt", "untracked")
	hooks := filepath.Join(top, ".git", "hooks")
	for _, h := range []string{"post-merge", "reference-transaction", "post-checkout"} {
		write(t, hooks, h, "#!/bin/sh\necho ran > \""+filepath.Join(top, "hook-"+h)+"\"\n")
		os.Chmod(filepath.Join(hooks, h), 0o755)
	}
	git(t, top, "config", "merge.autoStash", "true")
	git(t, top, "config", "merge.ff", "false")
	if err := FastForward(ctx, top, "main", base, tip, ""); err != nil {
		t.Fatal(err)
	}
	if got := git(t, top, "rev-parse", "main"); got != tip {
		t.Errorf("main = %s, want %s", got, tip)
	}
	if got := git(t, top, "status", "--porcelain", "--untracked-files=no"); got != "" {
		t.Errorf("checkout not at the tip: %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(top, "src", "new.txt")); string(b) != "new\n" {
		t.Errorf("file not updated: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(top, "notes.txt")); string(b) != "untracked" {
		t.Error("untracked file lost")
	}
	for _, h := range []string{"post-merge", "reference-transaction", "post-checkout"} {
		if _, err := os.Stat(filepath.Join(top, "hook-"+h)); err == nil {
			t.Errorf("hook %s ran", h)
		}
	}
	if got := git(t, top, "rev-list", "--count", "--merges", "HEAD"); got != "0" {
		t.Errorf("merge commits: %s", got)
	}
}

func TestFastForwardRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("not a fast-forward", func(t *testing.T) {
		top, _, _, _, tip := ffRepo(t)
		write(t, top, "op.txt", "op\n")
		head := opCommit(t, top, "op")
		if err := FastForward(ctx, top, "main", head, tip, ""); err == nil {
			t.Fatal("non-fast-forward accepted")
		}
		if git(t, top, "rev-parse", "main") != head || git(t, top, "status", "--porcelain") != "" {
			t.Error("something changed")
		}
	})
	t.Run("untracked file in the way", func(t *testing.T) {
		top, _, _, base, tip := ffRepo(t)
		write(t, top, "src/new.txt", "mine\n")
		if err := FastForward(ctx, top, "main", base, tip, ""); err == nil {
			t.Fatal("overwrite accepted")
		}
		if b, _ := os.ReadFile(filepath.Join(top, "src", "new.txt")); string(b) != "mine\n" || git(t, top, "rev-parse", "main") != base {
			t.Error("something changed")
		}
	})
	t.Run("branch moved before the merge", func(t *testing.T) {
		top, _, _, base, tip := ffRepo(t)
		// Another process commits on main between gogol's check and the merge.
		beforeMerge = func() {
			write(t, top, "late.txt", "late\n")
			opCommit(t, top, "late")
		}
		defer func() { beforeMerge = nil }()
		err := FastForward(ctx, top, "main", base, tip, "")
		if err == nil {
			t.Fatal("fast-forward over a moved branch")
		}
		if got := git(t, top, "log", "-1", "--format=%s", "main"); got != "late" {
			t.Errorf("main moved by gogol: %s", got)
		}
	})
	t.Run("branch moved before the check", func(t *testing.T) {
		top, _, _, base, tip := ffRepo(t)
		write(t, top, "late.txt", "late\n")
		opCommit(t, top, "late")
		if err := FastForward(ctx, top, "main", base, tip, ""); !errors.Is(err, ErrMoved) {
			t.Fatalf("err = %v, want ErrMoved", err)
		}
	})
}

// TestMergeCompareAndSwap proves, against real git, what landing relies on:
// a branch moved by another process while git merge --ff-only is
// updating the checkout (here from a smudge filter, which runs inside the
// merge, after it read HEAD) is not overwritten: git updates the branch
// with the old value it read as a check and fails.
func TestMergeCompareAndSwap(t *testing.T) {
	top, _, _, base, tip := ffRepo(t)
	write(t, top, "late.txt", "late\n")
	moved := opCommit(t, top, "late")
	git(t, top, "reset", "-q", "--hard", base)
	script := filepath.Join(t.TempDir(), "mover.sh")
	os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\ngit update-ref refs/heads/main %s >&2\ncat\n", moved)), 0o755)
	write(t, top, ".git/info/attributes", "a.txt filter=mover\n")
	git(t, top, "config", "filter.mover.smudge", script)
	git(t, top, "config", "filter.mover.clean", "cat")
	err := FastForward(context.Background(), top, "main", base, tip, "")
	if err == nil {
		t.Fatal("merge overwrote a branch moved during the merge")
	}
	if got := git(t, top, "rev-parse", "main"); got != moved {
		t.Errorf("main = %s, want the concurrent move %s kept", got, moved)
	}
	if !strings.Contains(err.Error(), "expected") {
		t.Logf("git's refusal: %v", err)
	}
}

// squashRepo makes a branch with many kinds of change and squash-merges it
// into main by hand.
func squashRepo(t *testing.T) (top, root, branch, base, tip string) {
	top, root, branch = commitRepo(t)
	write(t, top, "old.txt", "rename me\n")
	write(t, top, "gone.txt", "delete me\n")
	write(t, top, "run.sh", "echo\n")
	os.Symlink("a.txt", filepath.Join(top, "link"))
	opCommit(t, top, "more")
	sub := git(t, top, "rev-parse", "HEAD")
	git(t, top, "update-index", "--add", "--cacheinfo", "160000,"+sub+",mod")
	git(t, top, append(append([]string{}, opID...), "commit", "-q", "-m", "gitlink")...)
	base = git(t, top, "rev-parse", "HEAD")
	git(t, root, "reset", "-q", "--hard", base)
	git(t, root, "update-ref", "refs/heads/"+branch, base)
	git(t, root, "reset", "-q", "--hard", base)

	write(t, root, "added.txt", "added\n")
	os.Remove(filepath.Join(root, "gone.txt"))
	os.Rename(filepath.Join(root, "old.txt"), filepath.Join(root, "new.txt"))
	os.Chmod(filepath.Join(root, "run.sh"), 0o755)
	os.Remove(filepath.Join(root, "link"))
	os.Symlink("src/b.txt", filepath.Join(root, "link"))
	runCommit(t, root, branch, "one")
	git(t, root, "update-index", "--cacheinfo", "160000,"+git(t, root, "rev-parse", "HEAD~1")+",mod")
	tip = git(t, root, append(append([]string{}, opID...), "commit-tree", git(t, root, "write-tree"), "-p", "HEAD", "-m", "gitlink")...)
	git(t, root, "update-ref", "refs/heads/"+branch, tip)
	git(t, root, "reset", "-q", "--hard", tip)

	git(t, top, "merge", "--squash", "-q", branch)
	git(t, top, append(append([]string{}, opID...), "commit", "-q", "-m", "squash")...)
	return
}

func TestIntegratedSquash(t *testing.T) {
	top, _, _, base, tip := squashRepo(t)
	ctx := context.Background()
	gd := filepath.Join(top, ".git")
	in, err := Integrated(ctx, gd, base, tip, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !in.Proven || in.Compared != 7 || len(in.Differing) != 0 {
		t.Fatalf("squash: %+v", in)
	}
	changes := map[string]func(){
		"added.txt": func() { write(t, top, "added.txt", "changed again\n") },
		"run.sh":    func() { os.Chmod(filepath.Join(top, "run.sh"), 0o644) },
		"link":      func() { os.Remove(filepath.Join(top, "link")); os.Symlink("a.txt", filepath.Join(top, "link")) },
		"mod": func() {
			git(t, top, "update-index", "--cacheinfo", "160000,"+git(t, top, "rev-parse", base+"~2")+",mod")
		},
		"new.txt": func() { git(t, top, "mv", "new.txt", "New.txt.tmp"); git(t, top, "mv", "New.txt.tmp", "NEW.txt") },
	}
	for path, change := range changes {
		t.Run(path, func(t *testing.T) {
			head := git(t, top, "rev-parse", "HEAD")
			defer git(t, top, "reset", "-q", "--hard", head)
			change()
			if path != "mod" {
				git(t, top, "add", "-A")
			}
			git(t, top, append(append([]string{}, opID...), "commit", "-q", "-m", "again")...)
			in, err := Integrated(ctx, gd, base, tip, "main")
			if err != nil {
				t.Fatal(err)
			}
			if in.Proven || !strings.Contains(strings.Join(in.Differing, ","), path) {
				t.Errorf("after changing %s: %+v", path, in)
			}
		})
	}
	if in, _ := Integrated(ctx, gd, base, base, "main"); in.Proven || in.Compared != 0 {
		t.Errorf("empty change set: %+v", in)
	}
}

func TestIntegratedManyPaths(t *testing.T) {
	top, root, branch := commitRepo(t)
	base := git(t, top, "rev-parse", "HEAD")
	for i := 0; i < 5000; i++ {
		write(t, root, fmt.Sprintf("many/%d/f%d.txt", i%50, i), fmt.Sprint(i))
	}
	tip := runCommit(t, root, branch, "many")
	git(t, top, "merge", "--squash", "-q", branch)
	git(t, top, append(append([]string{}, opID...), "commit", "-q", "-m", "squash")...)
	in, err := Integrated(context.Background(), filepath.Join(top, ".git"), base, tip, "main")
	if err != nil || !in.Proven || in.Compared != 5000 {
		t.Fatalf("%v %+v", err, in)
	}
}

func TestDeleteBranch(t *testing.T) {
	top, root, branch, _, tip := ffRepo(t)
	gd := filepath.Join(top, ".git")
	git(t, top, "worktree", "remove", root)
	if err := DeleteBranch(context.Background(), gd, branch, git(t, top, "rev-parse", tip+"~1")); !errors.Is(err, ErrMoved) {
		t.Fatalf("stale tip: %v", err)
	}
	if err := DeleteBranch(context.Background(), gd, branch, tip); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), top, "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
		t.Error("branch still exists")
	}
}

func TestRemoveWithProofs(t *testing.T) {
	ctx := context.Background()
	t.Run("merged", func(t *testing.T) {
		top, root, branch, base, tip := ffRepo(t)
		git(t, top, "merge", "-q", "--ff-only", tip)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top})
		if err != nil || !res.BranchDeleted || res.Proof != ProofMerged {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("landed", func(t *testing.T) {
		top, root, branch, base, tip := ffRepo(t)
		git(t, top, "merge", "-q", "--ff-only", tip)
		git(t, top, "switch", "-q", "-c", "other", base) // branch -d judges main checkout's HEAD
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top, Landed: &Landing{Commit: tip, Branch: "main"}})
		if err != nil || !res.BranchDeleted || res.Proof != ProofLanded {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("landed record not the tip", func(t *testing.T) {
		top, root, branch, base, tip := ffRepo(t)
		git(t, top, "merge", "-q", "--ff-only", tip)
		write(t, root, "after.txt", "after\n")
		runCommit(t, root, branch, "after")
		git(t, top, "switch", "-q", "-c", "other", base)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top, Landed: &Landing{Commit: tip, Branch: "main"}})
		if err != nil || res.BranchDeleted || res.Proof != "" || !strings.Contains(res.BranchKept, "land record") {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("landed branch reset", func(t *testing.T) {
		top, root, branch, base, tip := ffRepo(t)
		git(t, top, "switch", "-q", "-c", "other", base)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top, Landed: &Landing{Commit: tip, Branch: "main"}})
		if err != nil || res.BranchDeleted {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("squash merged", func(t *testing.T) {
		top, root, branch, base, _ := squashRepo(t)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top})
		if err != nil || !res.BranchDeleted || res.Proof != ProofContent || res.Compared != 7 || res.Target != "main" {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("changed after the squash", func(t *testing.T) {
		top, root, branch, base, _ := squashRepo(t)
		write(t, top, "added.txt", "again\n")
		opCommit(t, top, "again")
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top})
		if err != nil || res.BranchDeleted || res.DifferingCount != 1 || res.Differing[0] != "added.txt" ||
			!strings.Contains(res.BranchKept, "added.txt") {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("unmerged", func(t *testing.T) {
		top, root, branch, base, _ := ffRepo(t)
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top})
		if err != nil || res.BranchDeleted || res.DifferingCount != 2 || !strings.Contains(res.BranchKept, "not landed") {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("tip moved between proof and deletion", func(t *testing.T) {
		top, root, branch, base, _ := squashRepo(t)
		beforeDelete = func() {
			git(t, top, "update-ref", "refs/heads/"+branch, base)
		}
		defer func() { beforeDelete = nil }()
		res, err := RemoveWith(ctx, root, branch, RemoveOptions{BaseCommit: base, From: top})
		if err != nil || res.BranchDeleted || !res.Moved {
			t.Fatalf("%v %+v", err, res)
		}
		if got := git(t, top, "rev-parse", "refs/heads/"+branch); got != base {
			t.Errorf("branch = %s", got)
		}
	})
}
