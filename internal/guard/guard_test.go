package guard

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// repo creates a temporary git repository with the given files, committed
// where tracked is true, and returns its path.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "t")
	write(t, dir, ".gitignore", "bin/\n")
	for p, c := range files {
		write(t, dir, p, c)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	return dir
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

func read(t *testing.T, dir, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func take(t *testing.T, work, state string, rules Rules) string {
	t.Helper()
	dir := filepath.Join(state, "guard", "t.1")
	if err := Take(context.Background(), work, state, dir, rules); err != nil {
		t.Fatal(err)
	}
	return dir
}

func compare(t *testing.T, work, state, dir string, rules Rules) []Violation {
	t.Helper()
	vs, err := Compare(context.Background(), work, state, dir, rules)
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

func TestSnapshotCoversWhatGitSees(t *testing.T) {
	work := repo(t, map[string]string{"tracked.txt": "a", "sub/x.go": "b", "bin/out": "ignored"})
	write(t, work, "untracked.txt", "u")
	write(t, work, "bin/new", "ignored too")
	if err := os.Symlink("tracked.txt", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	dir := take(t, work, state, Rules{Protected: []string{"sub/**", "link"}})
	snap, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for p := range snap.Files {
		got = append(got, p)
	}
	slices.Sort(got)
	want := []string{".gitignore", "link", "sub/x.go", "tracked.txt", "untracked.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot files = %v, want %v", got, want)
	}
	if e := snap.Files["link"]; e.Link != "tracked.txt" || e.Hash != "" {
		t.Errorf("symlink entry = %+v", e)
	}
	if read(t, dir, "files/sub/x.go") != "b" {
		t.Error("protected file was not copied")
	}
	if _, err := os.Stat(filepath.Join(dir, "files", "tracked.txt")); err == nil {
		t.Error("an unprotected file was copied")
	}
}

func TestSnapshotLeavesOutGitAndStateDirInTree(t *testing.T) {
	work := repo(t, map[string]string{"a.txt": "a"})
	state := filepath.Join(work, ".gogol-state")
	write(t, state, "runs/r/log.txt", "log")
	dir := take(t, work, state, Rules{Protected: []string{"**"}})
	snap, _ := Load(dir)
	for p := range snap.Files {
		if strings.HasPrefix(p, ".git/") || strings.HasPrefix(p, ".gogol-state") {
			t.Errorf("snapshot holds %s", p)
		}
	}
	// A write to the state directory during the attempt is no violation.
	write(t, state, "runs/r/log2.txt", "more")
	if vs := compare(t, work, state, dir, Rules{Protected: []string{"**"}}); len(vs) != 0 {
		t.Errorf("violations = %+v", vs)
	}
}

func TestNoSnapshot(t *testing.T) {
	work := repo(t, nil)
	_, err := Compare(context.Background(), work, t.TempDir(), t.TempDir(), Rules{Protected: []string{"a"}})
	if err != ErrNoSnapshot {
		t.Errorf("err = %v, want ErrNoSnapshot", err)
	}
}

func TestCompareProtected(t *testing.T) {
	work := repo(t, map[string]string{"tests/a_test.go": "orig", "Makefile": "make", "src/x.go": "x"})
	if err := os.Chmod(filepath.Join(work, "Makefile"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	rules := Rules{Protected: []string{"tests/**", "Makefile"}}
	dir := take(t, work, state, rules)

	write(t, work, "tests/a_test.go", "edited")        // modified
	write(t, work, "tests/new_test.go", "new")         // created
	write(t, work, "src/x.go", "changed, unprotected") // fine without writes
	if err := os.Remove(filepath.Join(work, "Makefile")); err != nil {
		t.Fatal(err)
	}
	vs := compare(t, work, state, dir, rules)
	want := []Violation{
		{Path: "Makefile", Change: Deleted, Rule: RuleProtected, Restored: true},
		{Path: "tests/a_test.go", Change: Modified, Rule: RuleProtected, Restored: true},
		{Path: "tests/new_test.go", Change: Created, Rule: RuleProtected, Restored: true},
	}
	if !reflect.DeepEqual(vs, want) {
		t.Fatalf("violations:\n%+v\nwant:\n%+v", vs, want)
	}
	if read(t, work, "tests/a_test.go") != "orig" || read(t, work, "Makefile") != "make" {
		t.Error("protected files were not restored")
	}
	if fi, err := os.Stat(filepath.Join(work, "Makefile")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("restored Makefile: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(work, "tests/new_test.go")); err == nil {
		t.Error("created protected file was not removed")
	}
	if read(t, work, "src/x.go") != "changed, unprotected" {
		t.Error("an unprotected change was reverted")
	}
	// After the restore the tree matches the snapshot again.
	if vs := compare(t, work, state, dir, rules); len(vs) != 0 {
		t.Errorf("after restore: %+v", vs)
	}
}

func TestCompareModeAndIdenticalRewrite(t *testing.T) {
	work := repo(t, map[string]string{"run.sh": "#!/bin/sh\n", "keep.txt": "same"})
	state := t.TempDir()
	rules := Rules{Protected: []string{"run.sh", "keep.txt"}}
	dir := take(t, work, state, rules)

	write(t, work, "keep.txt", "same") // identical content: no change
	if err := os.Chmod(filepath.Join(work, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	vs := compare(t, work, state, dir, rules)
	if len(vs) != 1 || vs[0].Path != "run.sh" || vs[0].Change != Mode || !vs[0].Restored {
		t.Fatalf("violations = %+v", vs)
	}
	if fi, _ := os.Stat(filepath.Join(work, "run.sh")); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode after restore = %v", fi.Mode().Perm())
	}
}

func TestCompareSymlink(t *testing.T) {
	work := repo(t, map[string]string{"a.txt": "a", "b.txt": "b"})
	if err := os.Symlink("a.txt", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	rules := Rules{Protected: []string{"link"}}
	dir := take(t, work, state, rules)
	os.Remove(filepath.Join(work, "link"))
	if err := os.Symlink("b.txt", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	vs := compare(t, work, state, dir, rules)
	if len(vs) != 1 || vs[0].Change != Modified || !vs[0].Restored {
		t.Fatalf("violations = %+v", vs)
	}
	if got, _ := os.Readlink(filepath.Join(work, "link")); got != "a.txt" {
		t.Errorf("link target after restore = %q", got)
	}
}

func TestCompareWrites(t *testing.T) {
	work := repo(t, map[string]string{"internal/x/x.go": "x", "internal/x/x_test.go": "t", "go.mod": "mod"})
	state := t.TempDir()
	rules := Rules{Protected: []string{"internal/**/*_test.go"}, Writes: []string{"internal/**"}}
	dir := take(t, work, state, rules)

	write(t, work, "internal/x/x.go", "edited")      // allowed
	write(t, work, "internal/x/x_test.go", "edited") // protected wins over writes
	write(t, work, "go.mod", "changed")              // outside writes
	write(t, work, "notes.txt", "new")               // outside writes, created
	write(t, work, "bin/app", "ignored")             // not part of the comparison
	vs := compare(t, work, state, dir, rules)
	want := []Violation{
		{Path: "go.mod", Change: Modified, Rule: RuleOutsideWrites},
		{Path: "internal/x/x_test.go", Change: Modified, Rule: RuleProtected, Restored: true},
		{Path: "notes.txt", Change: Created, Rule: RuleOutsideWrites},
	}
	if !reflect.DeepEqual(vs, want) {
		t.Fatalf("violations:\n%+v\nwant:\n%+v", vs, want)
	}
	if read(t, work, "go.mod") != "changed" || read(t, work, "notes.txt") != "new" {
		t.Error("changes outside writes were reverted")
	}
}

func TestCommitsAndStagingDoNotHideChanges(t *testing.T) {
	work := repo(t, map[string]string{"t_test.go": "orig"})
	state := t.TempDir()
	rules := Rules{Protected: []string{"*_test.go"}}
	dir := take(t, work, state, rules)
	write(t, work, "t_test.go", "cheat")
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "cheat"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	vs := compare(t, work, state, dir, rules)
	if len(vs) != 1 || vs[0].Path != "t_test.go" {
		t.Fatalf("violations = %+v", vs)
	}
	if read(t, work, "t_test.go") != "orig" {
		t.Error("file not restored")
	}
}

func TestRestoreFailureIsRecorded(t *testing.T) {
	work := repo(t, map[string]string{"t.txt": "orig"})
	state := t.TempDir()
	rules := Rules{Protected: []string{"t.txt"}}
	dir := take(t, work, state, rules)
	if err := os.Remove(filepath.Join(dir, "files", "t.txt")); err != nil { // the saved copy is gone
		t.Fatal(err)
	}
	write(t, work, "t.txt", "edited")
	vs := compare(t, work, state, dir, rules)
	if len(vs) != 1 || vs[0].Restored || !strings.HasPrefix(vs[0].Error, "restore failed: ") {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestCheckWorkTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if err := CheckWorkTree(context.Background(), repo(t, nil)); err != nil {
		t.Errorf("repository: %v", err)
	}
	if err := CheckWorkTree(context.Background(), t.TempDir()); err == nil {
		t.Error("plain directory accepted")
	}
}

// A directory with protected files replaced by a symlink to elsewhere: the
// guard never reads or writes through the link. When the link itself is
// protected it is removed and the files come back; otherwise the restore is
// refused.
func TestNoRestoreThroughSymlinkedDirectory(t *testing.T) {
	for _, c := range []struct {
		protected []string
		restored  bool
	}{{[]string{"tests/**"}, true}, {[]string{"tests/*_test.go"}, false}} {
		work := repo(t, map[string]string{"tests/a_test.go": "orig"})
		state, outside := t.TempDir(), t.TempDir()
		write(t, outside, "a_test.go", "outside file")
		rules := Rules{Protected: c.protected}
		dir := take(t, work, state, rules)
		if err := os.RemoveAll(filepath.Join(work, "tests")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(work, "tests")); err != nil {
			t.Fatal(err)
		}
		vs := compare(t, work, state, dir, rules)
		last := vs[len(vs)-1]
		if last.Path != "tests/a_test.go" || last.Change != Deleted || last.Restored != c.restored {
			t.Fatalf("%v: violations = %+v", c.protected, vs)
		}
		if c.restored {
			if got := read(t, work, "tests/a_test.go"); got != "orig" {
				t.Errorf("%v: restored %q", c.protected, got)
			}
		} else if !strings.Contains(last.Error, "tests is no longer a directory") {
			t.Errorf("%v: error = %q", c.protected, last.Error)
		}
		if got := read(t, outside, "a_test.go"); got != "outside file" {
			t.Fatalf("%v: file outside the tree was changed: %q", c.protected, got)
		}
	}
}
