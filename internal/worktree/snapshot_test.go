package worktree

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// repoState is everything a snapshot must not change: every ref and
// reflog, the worktree's index and HEAD, and the content, mode and
// modification time of every file of the worktree.
func repoState(t *testing.T, top, root string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(git(t, top, "for-each-ref", "--format=%(refname) %(objectname)"))
	common := git(t, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	gitDir := git(t, root, "rev-parse", "--path-format=absolute", "--git-dir")
	_ = filepath.WalkDir(filepath.Join(common, "logs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(p)
			fmt.Fprintf(&b, "\nreflog %s %q", p, data)
		}
		return nil
	})
	for _, f := range []string{"index", "HEAD"} {
		data, err := os.ReadFile(filepath.Join(gitDir, f))
		fmt.Fprintf(&b, "\n%s %x %v", f, data, err)
	}
	var files []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return nil
		}
		data := []byte{}
		if fi.Mode().IsRegular() {
			data, _ = os.ReadFile(p)
		}
		files = append(files, fmt.Sprintf("%s %v %d %q", p, fi.Mode(), fi.ModTime().UnixNano(), data))
		return nil
	})
	sort.Strings(files)
	b.WriteString("\n" + strings.Join(files, "\n"))
	b.WriteString("\nstatus " + git(t, root, "--no-optional-locks", "status", "--porcelain=v1"))
	return b.String()
}

func snap(t *testing.T, root, tip, subdir, exclude string) (string, string, []string) {
	t.Helper()
	index := filepath.Join(t.TempDir(), "snapshot.index")
	c, tree, paths, err := Snapshot(context.Background(), root, tip, subdir, exclude, SnapshotMessage{Run: "r1"}, at, index)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{index, index + ".lock"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s left", p)
		}
	}
	return c, tree, paths
}

func lsTree(t *testing.T, root, commit string) string {
	t.Helper()
	return git(t, root, "ls-tree", "-r", commit)
}

func TestSnapshotContent(t *testing.T) {
	top, root, branch := commitRepo(t)
	// A tracked file under an ignored directory.
	write(t, root, "bin/keep.txt", "keep\n")
	git(t, root, "add", "-f", "bin/keep.txt")
	git(t, root, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "-m", "keep")
	tip := git(t, root, "rev-parse", "HEAD")

	write(t, root, "a.txt", "changed\n")        // modified
	write(t, root, "src/new.txt", "new\n")      // untracked, not ignored
	os.Remove(filepath.Join(root, "src/b.txt")) // deleted
	write(t, root, "bin/ignored.txt", "x\n")    // ignored
	write(t, root, "bin/keep.txt", "kept\n")    // tracked but ignored
	write(t, root, "st/state.db", "db\n")       // the state directory
	before := repoState(t, top, root)

	c, tree, paths := snap(t, root, tip, "", "st")
	if c == "" {
		t.Fatal("no snapshot")
	}
	if after := repoState(t, top, root); after != before {
		t.Errorf("the repository changed:\n%s\n---\n%s", before, after)
	}
	ls := lsTree(t, root, c)
	for _, want := range []string{"a.txt", "src/new.txt", "bin/keep.txt", ".gitignore"} {
		if !strings.Contains(ls, "\t"+want) {
			t.Errorf("snapshot lacks %s:\n%s", want, ls)
		}
	}
	for _, not := range []string{"src/b.txt", "bin/ignored.txt", "st/state.db"} {
		if strings.Contains(ls, "\t"+not) {
			t.Errorf("snapshot has %s:\n%s", not, ls)
		}
	}
	if got := git(t, root, "show", c+":a.txt"); got != "changed" {
		t.Errorf("a.txt = %q", got)
	}
	if got := git(t, root, "show", c+":bin/keep.txt"); got != "kept" {
		t.Errorf("bin/keep.txt = %q", got)
	}
	if got := git(t, root, "rev-parse", c+"^{tree}"); got != tree {
		t.Errorf("tree %s, want %s", got, tree)
	}
	if got := strings.Join(paths, ","); got != "a.txt,bin/keep.txt,src/b.txt,src/new.txt" {
		t.Errorf("paths = %s", got)
	}
	if got := git(t, root, "log", "-1", "--format=%P|%an <%ae>|%cn|%at", c); got != fmt.Sprintf("%s|gogol <gogol@localhost.invalid>|gogol|%d", tip, at.Unix()) {
		t.Errorf("commit = %s", got)
	}
	tr, err := HeadTrailers(context.Background(), root, c)
	if err != nil || !IsVerifySnapshot(tr, "r1") || IsLandCommit(tr, "r1") || Names(tr, "r1", "", 0) {
		t.Errorf("trailers = %v %v", tr, err)
	}
	// Dangling: no ref names it, and the branch did not move.
	if strings.Contains(git(t, top, "rev-list", "--all"), c) {
		t.Error("the snapshot is reachable from a ref")
	}
	if git(t, top, "rev-parse", "refs/heads/"+branch) != tip {
		t.Error("the branch moved")
	}
	git(t, top, "cat-file", "-e", c)
}

func TestSnapshotSubdirectory(t *testing.T) {
	_, root, _ := commitRepo(t)
	tip := git(t, root, "rev-parse", "HEAD")
	write(t, root, "a.txt", "outside\n")
	write(t, root, "src/b.txt", "inside\n")
	write(t, root, "src/st/x", "state\n")
	// An embedded repository becomes a gitlink.
	nested := filepath.Join(root, "src", "nested")
	write(t, nested, "f", "f\n")
	git(t, nested, "init", "-q", "-b", "main")
	git(t, nested, "add", "-A")
	git(t, nested, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "-m", "n")

	c, _, paths := snap(t, root, tip, "src", "st")
	if c == "" {
		t.Fatal("no snapshot")
	}
	if got := git(t, root, "show", c+":a.txt"); got != "a" {
		t.Errorf("a.txt outside the subdirectory = %q, want tip's", got)
	}
	if got := git(t, root, "show", c+":src/b.txt"); got != "inside" {
		t.Errorf("src/b.txt = %q", got)
	}
	ls := lsTree(t, root, c)
	if strings.Contains(ls, "src/st/") {
		t.Errorf("state directory in the snapshot:\n%s", ls)
	}
	if !strings.Contains(ls, "160000 commit") || !strings.Contains(ls, "\tsrc/nested") {
		t.Errorf("no gitlink for the embedded repository:\n%s", ls)
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, "src/") {
			t.Errorf("path outside the subdirectory: %s", p)
		}
	}
}

func TestSnapshotCleanAndDeterministic(t *testing.T) {
	top, root, branch := commitRepo(t)
	tip := git(t, root, "rev-parse", "HEAD")
	write(t, root, "bin/ignored.txt", "x\n")
	if c, _, paths := snap(t, root, tip, "", ""); c != "" || len(paths) != 0 {
		t.Errorf("clean worktree: %s %v", c, paths)
	}
	write(t, root, "a.txt", "changed\n")
	write(t, root, "n.txt", "n\n")
	c1, tree1, _ := snap(t, root, tip, "", "")
	c2, tree2, _ := snap(t, root, tip, "", "")
	if c1 == "" || c1 != c2 || tree1 != tree2 {
		t.Errorf("not deterministic: %s %s", c1, c2)
	}
	// An inherited index, directory or work tree is ignored.
	for k, v := range map[string]string{"GIT_INDEX_FILE": filepath.Join(t.TempDir(), "other"), "GIT_DIR": t.TempDir(), "GIT_WORK_TREE": t.TempDir()} {
		os.Setenv(k, v)
		defer os.Unsetenv(k)
	}
	index := filepath.Join(t.TempDir(), "i")
	c3, _, _, err := Snapshot(context.Background(), root, tip, "", "", SnapshotMessage{Run: "r1"}, at, index)
	for _, k := range []string{"GIT_INDEX_FILE", "GIT_DIR", "GIT_WORK_TREE"} {
		os.Unsetenv(k)
	}
	if err != nil || c3 != c1 {
		t.Errorf("with an inherited environment: %s %v, want %s", c3, err, c1)
	}
	// The land commit of the same worktree has the same git tree.
	sha, made, err := Commit(context.Background(), root, branch, LandMessage{Run: "r1"}, at.Add(time.Hour))
	if err != nil || !made {
		t.Fatal(made, err)
	}
	if got := git(t, top, "rev-parse", sha+"^{tree}"); got != tree1 {
		t.Errorf("land commit tree %s, snapshot tree %s", got, tree1)
	}
	if _, _, _, err := Snapshot(context.Background(), root, tip, "", "", SnapshotMessage{Run: "r1"}, at, "relative.index"); err == nil {
		t.Error("a relative index path was accepted")
	}
}

func TestSnapshotMessage(t *testing.T) {
	m := SnapshotMessage{Run: "r1"}
	want := "gogol: verify snapshot of run r1 (uncommitted, not a run commit)\n\nGogol-Run: r1\nGogol-Kind: verify-snapshot\n"
	if m.String() != want || (SnapshotMessage{Run: "r1"}).String() != m.String() {
		t.Errorf("message = %q", m.String())
	}
	tr := parseTrailers("tree x\n\n" + m.String())
	if !IsVerifySnapshot(tr, "r1") || IsVerifySnapshot(tr, "r2") || IsLandCommit(tr, "r1") || Names(tr, "r1", "", 0) {
		t.Errorf("trailers = %v", tr)
	}
	if IsVerifySnapshot(parseTrailers("tree x\n\n"+LandMessage{Run: "r1"}.String()), "r1") {
		t.Error("a land commit taken for a snapshot")
	}
}

func TestDirtyNoLockKeepsIndex(t *testing.T) {
	_, root, _ := commitRepo(t)
	gitDir := git(t, root, "rev-parse", "--path-format=absolute", "--git-dir")
	// Stale stat data: the file's time changes, its content does not.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "a.txt"), future, future); err != nil {
		t.Fatal(err)
	}
	write(t, root, "n.txt", "n\n")
	before, _ := os.ReadFile(filepath.Join(gitDir, "index"))
	paths, err := DirtyNoLock(context.Background(), root)
	if err != nil || strings.Join(paths, ",") != "n.txt" {
		t.Errorf("paths %v %v", paths, err)
	}
	if after, _ := os.ReadFile(filepath.Join(gitDir, "index")); string(after) != string(before) {
		t.Error("the index was rewritten")
	}
}
