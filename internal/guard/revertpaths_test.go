package guard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RevertPaths restores exactly the paths it is given; a path outside the
// set is untouched, and a path that no longer holds an accepted state stops
// the restore there.
func TestRevertPaths(t *testing.T) {
	ctx := context.Background()
	work := repo(t, map[string]string{"a.go": "a\n", "b.go": "b\n", "c.go": "c\n", "gone.txt": "g\n"})
	state := t.TempDir()
	dir := filepath.Join(state, "guard", "t.1")
	if err := TakeAll(ctx, work, state, dir, Rules{}); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	write(t, work, "a.go", "edited\n")
	write(t, work, "b.go", "outside the set\n")
	write(t, work, "new/n.txt", "created\n")
	os.Remove(filepath.Join(work, "gone.txt"))
	accepted := map[string][]State{}
	for _, p := range []string{"a.go", "gone.txt", "new/n.txt"} {
		cur, err := StateOf(work, p)
		if err != nil {
			t.Fatal(err)
		}
		old, had := snap.Files[p]
		accepted[p] = []State{cur, {Entry: old, Exists: had}}
	}
	var progress []int
	restored, stopped, err := RevertPaths(work, snap, []string{"a.go", "gone.txt", "new/n.txt"},
		func(p string) string { return CopyPath(dir, p) }, func(p string) []State { return accepted[p] },
		func(n int) { progress = append(progress, n) }, "tok", nil)
	if err != nil || stopped != "" || len(restored) != 3 || len(progress) != 3 {
		t.Fatalf("restored %v stopped %q err %v progress %v", restored, stopped, err, progress)
	}
	if read(t, work, "a.go") != "a\n" || read(t, work, "gone.txt") != "g\n" || read(t, work, "b.go") != "outside the set\n" {
		t.Fatal("not restored exactly the set")
	}
	if _, err := os.Stat(filepath.Join(work, "new", "n.txt")); err == nil {
		t.Fatal("created file left")
	}
	// Repeating it accepts the copy's content (an interrupted restore).
	if _, _, err := RevertPaths(work, snap, []string{"a.go"}, func(p string) string { return CopyPath(dir, p) },
		func(p string) []State { return accepted[p] }, nil, "tok", nil); err != nil {
		t.Fatal(err)
	}
	// A path written after it was checked stops the restore before it.
	write(t, work, "a.go", "edited\n")
	write(t, work, "c.go", "written by someone else\n")
	accepted["c.go"] = []State{{Entry: Entry{Hash: "not this"}, Exists: true}}
	restored, stopped, err = RevertPaths(work, snap, []string{"a.go", "c.go"}, func(p string) string { return CopyPath(dir, p) },
		func(p string) []State { return accepted[p] }, nil, "tok", nil)
	if err == nil || stopped != "c.go" || len(restored) != 1 || !strings.Contains(err.Error(), "changed after it was checked") {
		t.Fatalf("restored %v stopped %q err %v", restored, stopped, err)
	}
	if read(t, work, "c.go") != "written by someone else\n" {
		t.Fatal("the changed file was replaced")
	}
}

// A restore killed between writing a path's temporary file and renaming
// it leaves that file, under a name only a restore with the same token
// makes; RemoveRestoreTemps removes it and nothing else, and the restore
// can then be repeated. A file of the work's that looks like a temporary
// file is never removed or written over.
func TestRevertPathsKilledBeforeRename(t *testing.T) {
	ctx := context.Background()
	work := repo(t, map[string]string{"a.go": "a\n", "a.go.gogol-restore": "the work's\n"})
	state := t.TempDir()
	dir := filepath.Join(state, "guard", "t.1")
	if err := TakeAll(ctx, work, state, dir, Rules{}); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	write(t, work, "a.go", "edited\n")
	cur, _ := StateOf(work, "a.go")
	accept := func(p string) []State { return []State{cur, {Entry: snap.Files[p], Exists: true}} }
	source := func(p string) string { return CopyPath(dir, p) }
	// A kill runs no deferred cleanup: the hook keeps a link to the
	// temporary file, put back after the panic unwound.
	killed := errors.New("killed")
	tmp := RestoreTemp("a.go", "tok")
	full := filepath.Join(work, tmp)
	func() {
		defer func() {
			if r := recover(); r != killed {
				panic(r)
			}
		}()
		_, _, _ = RevertPaths(work, snap, []string{"a.go"}, source, accept, nil, "tok", func(string) {
			if err := os.Link(full, full+".kept"); err != nil {
				t.Error(err)
			}
			panic(killed)
		})
	}()
	if err := os.Rename(full+".kept", full); err != nil {
		t.Fatal(err)
	}
	if read(t, work, tmp) != "a\n" || read(t, work, "a.go") != "edited\n" {
		t.Fatal("the kill did not leave the temporary file before the rename")
	}
	if got, _ := RemoveRestoreTemps(work, []string{"a.go", "b.go"}, "other"); len(got) != 0 {
		t.Fatalf("another token's restore removed %v", got)
	}
	got, err := RemoveRestoreTemps(work, []string{"a.go", "b.go"}, "tok")
	if err != nil || len(got) != 1 || got[0] != tmp {
		t.Fatalf("removed %v, %v", got, err)
	}
	if _, _, err := RevertPaths(work, snap, []string{"a.go"}, source, accept, nil, "tok", nil); err != nil {
		t.Fatal(err)
	}
	if read(t, work, "a.go") != "a\n" || read(t, work, "a.go.gogol-restore") != "the work's\n" {
		t.Fatal("not restored, or the work's file was touched")
	}
	if m, _ := filepath.Glob(filepath.Join(work, ".gogol-restore-*")); len(m) != 0 {
		t.Fatalf("temporary files left: %v", m)
	}
	// A temporary file in the way fails the restore without removing it.
	write(t, work, "a.go", "edited\n")
	write(t, work, tmp, "in the way\n")
	if _, stopped, err := RevertPaths(work, snap, []string{"a.go"}, source, accept, nil, "tok", nil); err == nil || stopped != "a.go" {
		t.Fatalf("stopped %q err %v", stopped, err)
	}
	if read(t, work, tmp) != "in the way\n" {
		t.Fatal("the file in the way was removed")
	}
}
