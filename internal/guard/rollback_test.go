package guard

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A rollback: Revert from a full snapshot, then RemoveEmptiedDirs.

// rollBack reverts work to the full snapshot taken in state and removes the
// directories the created paths leave empty, as the engine does.
func rollBack(t *testing.T, work, state string, snap *Snapshot) []string {
	t.Helper()
	dir := filepath.Join(state, "g")
	before, err := ScanAgainst(context.Background(), work, state, snap)
	if err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, c := range Changes(snap, before) {
		if c.Change == Created {
			created = append(created, c.Path)
		}
	}
	vs, err := Revert(context.Background(), work, state, snap, func(p string) string { return CopyPath(dir, p) })
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if !v.Restored {
			t.Errorf("not restored: %+v", v)
		}
	}
	dirs, errs := RemoveEmptiedDirs(work, snap, created)
	if len(errs) > 0 {
		t.Fatalf("errors: %v", errs)
	}
	after, err := Scan(context.Background(), work, state)
	if err != nil {
		t.Fatal(err)
	}
	if after.Hash() != snap.Hash() {
		t.Errorf("tree after %s, want %s: %v", after.Hash(), snap.Hash(), Changes(snap, after))
	}
	return dirs
}

func fullSnapshot(t *testing.T, work string) (string, *Snapshot) {
	t.Helper()
	state := t.TempDir()
	dir := filepath.Join(state, "g")
	if err := TakeAll(context.Background(), work, state, dir, Rules{}); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return state, snap
}

// A new directory with files is removed, deepest first; a directory that
// held a file at the start stays, even when the work emptied it of new
// files only.
func TestRemoveEmptiedDirs(t *testing.T) {
	work := repo(t, map[string]string{"src/a.go": "a", "keep/x.go": "x"})
	state, snap := fullSnapshot(t, work)
	write(t, work, "gen/sub/deep/x.go", "g")
	write(t, work, "gen/y.go", "y")
	write(t, work, "keep/new.go", "n")
	os.Remove(filepath.Join(work, "keep", "x.go"))
	dirs := rollBack(t, work, state, snap)
	if want := []string{"gen/sub/deep", "gen/sub", "gen"}; !slices.Equal(dirs, want) {
		t.Errorf("dirs removed = %v, want %v", dirs, want)
	}
	for _, p := range []string{"gen"} {
		if _, err := os.Lstat(filepath.Join(work, p)); !os.IsNotExist(err) {
			t.Errorf("%s still exists: %v", p, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(work, "keep", "x.go")); err != nil || string(b) != "x" {
		t.Errorf("keep/x.go = %q, %v", b, err)
	}
}

// A directory with a file that is not listed (ignored) is not empty and
// stays; so does an empty directory nothing was removed from.
func TestRemoveEmptiedDirsKeepsIgnoredAndUntouched(t *testing.T) {
	work := repo(t, map[string]string{".gitignore": "*.log\n", "a.go": "a"})
	state, snap := fullSnapshot(t, work)
	write(t, work, "out/new.go", "n")
	write(t, work, "out/run.log", "l")
	os.MkdirAll(filepath.Join(work, "empty"), 0o755)
	if dirs := rollBack(t, work, state, snap); len(dirs) != 0 {
		t.Errorf("dirs removed = %v", dirs)
	}
	if _, err := os.Stat(filepath.Join(work, "out", "run.log")); err != nil {
		t.Errorf("ignored file gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, "empty")); err != nil {
		t.Errorf("untouched empty directory gone: %v", err)
	}
}

// A directory the work replaced by a symlink to a directory outside: the
// link is removed and the directory recreated with its files; nothing is
// written or removed outside the working directory.
func TestRollbackDirectoryReplacedByLink(t *testing.T) {
	work := repo(t, map[string]string{"src/a.go": "a", "src/b.go": "b"})
	state, snap := fullSnapshot(t, work)
	outside := t.TempDir()
	write(t, outside, "a.go", "outside")
	write(t, outside, "new.go", "outside new")
	if err := os.RemoveAll(filepath.Join(work, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "src")); err != nil {
		t.Fatal(err)
	}
	rollBack(t, work, state, snap)
	if fi, err := os.Lstat(filepath.Join(work, "src")); err != nil || !fi.IsDir() {
		t.Fatalf("src is not a directory again: %v", err)
	}
	for p, want := range map[string]string{"src/a.go": "a", "src/b.go": "b"} {
		if b, err := os.ReadFile(filepath.Join(work, p)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v", p, b, err)
		}
	}
	for p, want := range map[string]string{"a.go": "outside", "new.go": "outside new"} {
		if b, err := os.ReadFile(filepath.Join(outside, p)); err != nil || string(b) != want {
			t.Errorf("outside %s = %q, %v", p, b, err)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 2 {
		t.Errorf("outside holds %d entries", len(entries))
	}
}

// RemoveEmptiedDirs never removes through a symlink.
func TestRemoveEmptiedDirsNotThroughLink(t *testing.T) {
	work := repo(t, map[string]string{"a.go": "a"})
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(outside, "sub"), 0o755)
	if err := os.Symlink(outside, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	snap := &Snapshot{Files: map[string]Entry{"a.go": {}}}
	dirs, errs := RemoveEmptiedDirs(work, snap, []string{"link/sub/x.go"})
	if len(dirs) != 0 || len(errs) != 0 {
		t.Errorf("dirs = %v, errs = %v", dirs, errs)
	}
	if _, err := os.Stat(filepath.Join(outside, "sub")); err != nil {
		t.Errorf("outside directory removed: %v", err)
	}
}
