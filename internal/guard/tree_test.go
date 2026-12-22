package guard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// reviewed takes a full snapshot of work, lets change edit it, and returns
// what the review machinery would: the snapshot before, the tree after with
// copies of the changed files in after/, and the changes.
func reviewed(t *testing.T, work string, change func()) (state, before, afterDir string, b, a *Snapshot, changes []Change) {
	t.Helper()
	ctx := context.Background()
	state = t.TempDir()
	before = filepath.Join(state, "guard", "t.1")
	if err := TakeAll(ctx, work, state, before, Rules{}); err != nil {
		t.Fatal(err)
	}
	change()
	b, err := Load(before)
	if err != nil {
		t.Fatal(err)
	}
	a, err = Scan(ctx, work, state)
	if err != nil {
		t.Fatal(err)
	}
	changes = Changes(b, a)
	afterDir = filepath.Join(state, "review", "t.1", "after")
	var paths []string
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	if err := CopyFiles(work, afterDir, a, paths); err != nil {
		t.Fatal(err)
	}
	return state, before, afterDir, b, a, changes
}

// TakeAll copies every listed file, executable bits kept, which Take
// does only for protected ones.
func TestTakeAllCopiesEveryFile(t *testing.T) {
	work := repo(t, map[string]string{"a.go": "a", "run.sh": "#!/bin/sh\n"})
	os.Chmod(filepath.Join(work, "run.sh"), 0o755)
	write(t, work, "untracked.txt", "u")
	state := t.TempDir()
	dir := filepath.Join(state, "g")
	if err := TakeAll(context.Background(), work, state, dir, Rules{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a.go", "run.sh", "untracked.txt", ".gitignore"} {
		if _, err := os.Stat(CopyPath(dir, p)); err != nil {
			t.Errorf("no copy of %s: %v", p, err)
		}
	}
	if fi, err := os.Stat(CopyPath(dir, "run.sh")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh copy lost its exec bit: %v", fi)
	}
	dir2 := filepath.Join(state, "g2")
	if err := Take(context.Background(), work, state, dir2, Rules{Protected: []string{"*.go"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(CopyPath(dir2, "untracked.txt")); err == nil {
		t.Error("Take copied an unprotected file")
	}
}

// The hash covers content, permission bits and link targets, never times
// or git's state, and round-trips through Save and LoadFile.
func TestTreeHash(t *testing.T) {
	ctx := context.Background()
	work := repo(t, map[string]string{"a.go": "a"})
	state := t.TempDir()
	h := func() string {
		s, err := Scan(ctx, work, state)
		if err != nil {
			t.Fatal(err)
		}
		return s.Hash()
	}
	h0 := h()
	now := filepath.Join(work, "a.go")
	os.Chtimes(now, timeOf(t, 1), timeOf(t, 1))
	cmd := exec.Command("git", "commit", "--allow-empty", "-qm", "x")
	cmd.Dir = work
	cmd.Run()
	if h() != h0 {
		t.Error("times or a commit changed the hash")
	}
	os.Chmod(now, 0o755)
	h1 := h()
	if h1 == h0 {
		t.Error("a mode change kept the hash")
	}
	write(t, work, "a.go", "b")
	if h() == h1 {
		t.Error("a content change kept the hash")
	}
	os.Symlink("a.go", filepath.Join(work, "l"))
	s, _ := Scan(ctx, work, state)
	p := filepath.Join(state, "tree.json")
	if err := SaveFile(s, p); err != nil {
		t.Fatal(err)
	}
	back, err := LoadFile(p)
	if err != nil || back.Hash() != s.Hash() || back.Files["l"].Link != "a.go" {
		t.Fatalf("round trip: %v %v", back, err)
	}
	if _, err := LoadFile(filepath.Join(state, "none.json")); err != ErrNoSnapshot {
		t.Errorf("missing file: %v", err)
	}
}

// The diff shows what the work changed whether it committed, staged or left
// files untracked, with a binary file named and a mode change stated, and
// no textconv driver or external diff the repository configures runs.
func TestWriteDiff(t *testing.T) {
	work := repo(t, map[string]string{"a.go": "package a\n", "gone.txt": "bye\n", "x.sh": "echo\n", "img.bin": "\x00\x01"})
	write(t, work, ".gitattributes", "*.go diff=evil\n")
	marker := filepath.Join(t.TempDir(), "ran")
	for _, args := range [][]string{
		{"config", "diff.evil.textconv", "touch " + marker + " #"},
		{"config", "diff.external", "touch " + marker + " #"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	state, before, afterDir, b, a, changes := reviewed(t, work, func() {
		write(t, work, "a.go", "package a\n\nfunc New() {}\n")
		cmd := exec.Command("git", "commit", "-qam", "worker")
		cmd.Dir = work
		cmd.Run()
		write(t, work, "new.txt", "hello\n")
		os.Remove(filepath.Join(work, "gone.txt"))
		os.Chmod(filepath.Join(work, "x.sh"), 0o755)
		write(t, work, "img.bin", "\x00\x02")
		os.Symlink("a.go", filepath.Join(work, "link"))
	})
	var got []string
	for _, c := range changes {
		got = append(got, c.Change+" "+c.Path)
	}
	want := "modified a.go,deleted gone.txt,modified img.bin,created link,created new.txt,mode x.sh"
	if strings.Join(got, ",") != want {
		t.Fatalf("changes = %v", got)
	}
	var out bytes.Buffer
	diffDir := filepath.Join(state, "review", "t.1")
	if err := WriteDiff(context.Background(), diffDir, before, afterDir, b, a, changes, &out); err != nil {
		t.Fatal(err)
	}
	d := out.String()
	for _, w := range []string{
		"diff --git a/a.go b/a.go\n", "+func New() {}",
		"diff --git a/gone.txt b/gone.txt\n", "-bye",
		"diff --git a/new.txt b/new.txt\n", "+hello",
		"Binary files a/img.bin and b/img.bin differ",
		"diff --git a/link b/link\ncreated symlink: (none) -> a.go\n",
		"diff --git a/x.sh b/x.sh\nold mode 100644\nnew mode 100755\n",
	} {
		if !strings.Contains(d, w) {
			t.Errorf("diff lacks %q:\n%s", w, d)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a diff driver configured in the repository ran")
	}
}

// Revert puts back what a reviewer changed, created or deleted, taking
// content from the copies, and reports each path with rule read_only.
func TestRevert(t *testing.T) {
	work := repo(t, map[string]string{"a.go": "orig\n", "keep.txt": "k\n"})
	state, before, afterDir, _, a, changes := reviewed(t, work, func() {
		write(t, work, "a.go", "worker\n")
	})
	changed := map[string]bool{}
	for _, c := range changes {
		changed[c.Path] = true
	}
	source := func(p string) string {
		if changed[p] {
			return CopyPath(afterDir, p)
		}
		return CopyPath(before, p)
	}
	// The reviewer's edits.
	write(t, work, "a.go", "reviewer\n")
	write(t, work, "extra.txt", "x")
	os.Remove(filepath.Join(work, "keep.txt"))
	vs, err := Revert(context.Background(), work, state, a, source)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 3 {
		t.Fatalf("violations = %+v", vs)
	}
	for _, v := range vs {
		if v.Rule != RuleReadOnly || !v.Restored {
			t.Errorf("violation = %+v", v)
		}
	}
	if read(t, work, "a.go") != "worker\n" || read(t, work, "keep.txt") != "k\n" {
		t.Error("not restored to the reviewed tree")
	}
	if _, err := os.Stat(filepath.Join(work, "extra.txt")); err == nil {
		t.Error("created file left in place")
	}
	if vs, _ := Revert(context.Background(), work, state, a, source); len(vs) != 0 {
		t.Errorf("second revert found %+v", vs)
	}
}

// A file that changes between the scan and its copy is refused.
func TestCopyFilesChecksHash(t *testing.T) {
	work := repo(t, map[string]string{"a.go": "a"})
	s, err := Scan(context.Background(), work, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, work, "a.go", "changed")
	if err := CopyFiles(work, t.TempDir(), s, []string{"a.go"}); err == nil || !strings.Contains(err.Error(), "changed while the tree was read") {
		t.Fatalf("err = %v", err)
	}
}

func timeOf(t *testing.T, n int) time.Time {
	t.Helper()
	return time.Unix(int64(n)*1_000_000, 0)
}

// VerifyCopy accepts a copy with the recorded hash and refuses one that was
// altered or removed.
func TestVerifyCopy(t *testing.T) {
	dir := t.TempDir()
	p := CopyPath(dir, "d/a.go")
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, []byte("hello"), 0o600)
	e := Entry{Hash: "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", Mode: 0o644}
	if err := VerifyCopy(dir, "d/a.go", e); err != nil {
		t.Fatal(err)
	}
	if err := VerifyCopy(dir, "link", Entry{Link: "x"}); err != nil {
		t.Errorf("a symlink has no copy: %v", err)
	}
	os.WriteFile(p, []byte("forged"), 0o600)
	if err := VerifyCopy(dir, "d/a.go", e); !errors.Is(err, ErrCopyMismatch) {
		t.Errorf("altered: %v", err)
	}
	os.Remove(p)
	if err := VerifyCopy(dir, "d/a.go", e); !errors.Is(err, ErrCopyMismatch) {
		t.Errorf("missing: %v", err)
	}
}
