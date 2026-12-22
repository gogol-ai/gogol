package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/guard"
)

// detachedRepo has two commits: c1 with a.txt and .gitignore, c2 adding
// b.txt and a hook that would write a marker on checkout.
func detachedRepo(t *testing.T) (top, c1, c2 string) {
	t.Helper()
	top = emptyRepo(t)
	write(t, top, "a.txt", "a\n")
	write(t, top, ".gitignore", "build/\n")
	git(t, top, "add", "-A")
	git(t, top, "commit", "-q", "-m", "one")
	c1 = git(t, top, "rev-parse", "HEAD")
	write(t, top, "b.txt", "b\n")
	git(t, top, "add", "-A")
	git(t, top, "commit", "-q", "-m", "two")
	c2 = git(t, top, "rev-parse", "HEAD")
	hook := filepath.Join(top, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+filepath.Join(top, "hook-ran")+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return top, c1, c2
}

func TestDetachedWorktree(t *testing.T) {
	top, c1, c2 := detachedRepo(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v", "tree")
	if err := AddDetached(ctx, top, path, c2); err != nil {
		t.Fatal(err)
	}
	if err := CheckoutClean(ctx, path, c2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "hook-ran")); err == nil {
		t.Error("post-checkout hook ran")
	}
	// Leftovers of a previous step: untracked and ignored files.
	write(t, path, "junk.txt", "x")
	write(t, path, "build/out", "x")
	if err := CheckoutClean(ctx, path, c1); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"junk.txt", "build/out", "b.txt"} {
		if _, err := os.Stat(filepath.Join(path, p)); err == nil {
			t.Errorf("%s left after CheckoutClean", p)
		}
	}
	s, err := guard.Scan(ctx, path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Files) != 2 || s.Files["a.txt"].Hash == "" || s.Files[".gitignore"].Hash == "" {
		t.Errorf("scan: %+v", s.Files)
	}
	if head := git(t, path, "rev-parse", "HEAD"); head != c1 {
		t.Errorf("HEAD %s, want %s", head, c1)
	}
	if b := git(t, path, "rev-parse", "--abbrev-ref", "HEAD"); b != "HEAD" {
		t.Errorf("not detached: %s", b)
	}
	// The hook is real: a plain checkout runs it.
	git(t, path, "checkout", "-q", "--detach", c2)
	if _, err := os.Stat(filepath.Join(top, "hook-ran")); err != nil {
		t.Error("the control checkout did not run the hook")
	}
}

func TestRemoveDetached(t *testing.T) {
	top, _, c2 := detachedRepo(t)
	ctx := context.Background()
	for _, byHand := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "tree")
		if err := AddDetached(ctx, top, path, c2); err != nil {
			t.Fatal(err)
		}
		if err := CheckoutClean(ctx, path, c2); err != nil {
			t.Fatal(err)
		}
		if byHand {
			os.RemoveAll(path)
		}
		if err := RemoveDetached(ctx, top, path); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("byHand=%v: directory left", byHand)
		}
		if l := git(t, top, "worktree", "list"); strings.Contains(l, path) {
			t.Errorf("byHand=%v: still listed:\n%s", byHand, l)
		}
	}
}

func TestPruneLeftovers(t *testing.T) {
	top, _, c2 := detachedRepo(t)
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "verify", "run")
	for _, stamp := range []string{"1", "2"} {
		if err := AddDetached(ctx, top, filepath.Join(root, stamp, "tree"), c2); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(root, stamp), "logs/x.log", "kept")
	}
	if err := PruneLeftovers(ctx, top, root); err != nil {
		t.Fatal(err)
	}
	for _, stamp := range []string{"1", "2"} {
		if _, err := os.Stat(filepath.Join(root, stamp, "tree")); err == nil {
			t.Errorf("tree %s left", stamp)
		}
		if _, err := os.Stat(filepath.Join(root, stamp, "logs", "x.log")); err != nil {
			t.Errorf("log %s removed", stamp)
		}
	}
	if l := git(t, top, "worktree", "list"); strings.Contains(l, root) {
		t.Errorf("still listed:\n%s", l)
	}
}

func TestDiffRawAndContains(t *testing.T) {
	top := emptyRepo(t)
	ctx := context.Background()
	write(t, top, "a.txt", "a\n")
	write(t, top, "run.sh", "echo\n")
	write(t, top, "old.txt", "same\n")
	if err := os.Symlink("a.txt", filepath.Join(top, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, top, "add", "-A")
	git(t, top, "commit", "-q", "-m", "one")
	a := git(t, top, "rev-parse", "HEAD")
	write(t, top, "a.txt", "changed\n")
	if err := os.Chmod(filepath.Join(top, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(top, "link"))
	if err := os.Symlink("run.sh", filepath.Join(top, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, top, "mv", "old.txt", "new.txt")
	git(t, top, "add", "-A")
	git(t, top, "commit", "-q", "-m", "two")
	b := git(t, top, "rev-parse", "HEAD")
	got, err := DiffRaw(ctx, top, a, b)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]RawChange{}
	for _, c := range got {
		m[c.Path] = c
	}
	if c := m["a.txt"]; c.Status != 'M' || c.OldID == c.NewID {
		t.Errorf("content: %+v", c)
	}
	if c := m["run.sh"]; c.Status != 'M' || c.OldID != c.NewID || c.NewMode != "100755" {
		t.Errorf("mode: %+v", c)
	}
	if c := m["link"]; c.Status != 'M' || c.NewMode != "120000" || c.OldID == c.NewID {
		t.Errorf("symlink: %+v", c)
	}
	if m["old.txt"].Status != 'D' || m["new.txt"].Status != 'A' || len(got) != 5 {
		t.Errorf("rename: %+v", got)
	}
	if !Contains(ctx, top, a) || Contains(ctx, top, strings.Repeat("1", 40)) || Contains(ctx, top, "") {
		t.Error("Contains")
	}
	if fp, err := FirstParents(ctx, top, b, a); err != nil || len(fp) != 1 || fp[0] != b {
		t.Errorf("first parents: %v %v", fp, err)
	}
	if blob, err := Blob(ctx, top, a, "old.txt"); err != nil || string(blob) != "same\n" {
		t.Errorf("blob: %q %v", blob, err)
	}
}
