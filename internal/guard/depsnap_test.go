package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// snapRoot is where a test's snapshot is made; it is opened for removal
// when the test ends, since a snapshot's directories have no write bits.
func snapRoot(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "deps", "api")
	t.Cleanup(func() { _ = OpenForRemoval(base) })
	return root
}

func scanOf(t *testing.T, dir string) *Snapshot {
	t.Helper()
	s, err := Scan(context.Background(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustSnapshot(t *testing.T, src string) (root string, snap *Snapshot) {
	t.Helper()
	snap = scanOf(t, src)
	root = snapRoot(t)
	if err := WriteDepSnapshot(src, snap, root, "api", "r1"); err != nil {
		t.Fatalf("WriteDepSnapshot: %v", err)
	}
	if err := VerifyDepSnapshot(root, snap.Hash()); err != nil {
		t.Fatalf("a snapshot just made does not verify: %v", err)
	}
	return root, snap
}

func reasonOf(t *testing.T, err error) *SnapshotError {
	t.Helper()
	var se *SnapshotError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v (%T), want a *SnapshotError", err, err)
	}
	return se
}

func TestDepSnapshotHoldsWhatTheAnchorHashes(t *testing.T) {
	src := repo(t, map[string]string{"api.go": "package api\n", "sub/data.txt": "data\n", "run.sh": "#!/bin/sh\n"})
	if err := os.Chmod(filepath.Join(src, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, src, "untracked.txt", "u\n")
	write(t, src, "bin/out", "ignored\n")
	if err := os.Symlink("sub/data.txt", filepath.Join(src, "data")); err != nil {
		t.Fatal(err)
	}
	root, _ := mustSnapshot(t, src)
	tree := DepTree(root)
	for p, mode := range map[string]os.FileMode{"api.go": 0o444, "sub/data.txt": 0o444, "run.sh": 0o555, "untracked.txt": 0o444, ".gitignore": 0o444} {
		fi, err := os.Lstat(filepath.Join(tree, p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("%s: mode %o, want %o", p, fi.Mode().Perm(), mode)
		}
	}
	if target, err := os.Readlink(filepath.Join(tree, "data")); err != nil || target != "sub/data.txt" {
		t.Errorf("link data = %q, %v", target, err)
	}
	for _, p := range []string{"bin", ".git"} {
		if _, err := os.Lstat(filepath.Join(tree, p)); !os.IsNotExist(err) {
			t.Errorf("%s is in the snapshot (%v)", p, err)
		}
	}
	for _, d := range []string{"", "sub"} {
		fi, err := os.Stat(filepath.Join(tree, d))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o222 != 0 {
			t.Errorf("directory %q is writable (%o)", d, fi.Mode().Perm())
		}
	}
	if err := os.WriteFile(filepath.Join(tree, "new.txt"), []byte("x"), 0o644); err == nil {
		t.Error("a file could be created in the snapshot")
	}
}

func TestDepSnapshotVerifiesWithoutGit(t *testing.T) {
	src := repo(t, map[string]string{"a.txt": "a\n"})
	root, snap := mustSnapshot(t, src)
	t.Setenv("PATH", "")
	if err := VerifyDepSnapshot(root, snap.Hash()); err != nil {
		t.Fatal(err)
	}
}

func TestDepSnapshotOfAnEmptyTree(t *testing.T) {
	root := snapRoot(t)
	empty := &Snapshot{Files: map[string]Entry{}}
	if err := WriteDepSnapshot(t.TempDir(), empty, root, "api", "r1"); err != nil {
		t.Fatal(err)
	}
	if err := VerifyDepSnapshot(root, empty.Hash()); err != nil {
		t.Fatalf("an empty snapshot does not verify: %v", err)
	}
}

func TestDepSnapshotRefusesAnExistingRoot(t *testing.T) {
	src := repo(t, map[string]string{"a.txt": "a\n"})
	root := snapRoot(t)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteDepSnapshot(src, scanOf(t, src), root, "api", "r1"); err == nil {
		t.Fatal("a snapshot was written over an existing directory")
	}
}

func TestDepSnapshotFileChangedBeforeTheCopy(t *testing.T) {
	src := repo(t, map[string]string{"a.txt": "a\n"})
	snap := scanOf(t, src)
	write(t, src, "a.txt", "changed\n")
	root := snapRoot(t)
	err := WriteDepSnapshot(src, snap, root, "api", "r1")
	if se := reasonOf(t, err); se.Path != "a.txt" {
		t.Fatalf("error names %q: %v", se.Path, err)
	}
	if _, err := os.Stat(filepath.Join(root, DepManifestName)); !os.IsNotExist(err) {
		t.Errorf("a manifest was written for a failed copy (%v)", err)
	}
	if err := VerifyDepSnapshot(root, snap.Hash()); err == nil {
		t.Error("an incomplete snapshot verifies")
	}
}

func TestDepSnapshotCaseCollision(t *testing.T) {
	probe := t.TempDir()
	if err := os.WriteFile(filepath.Join(probe, "A"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(probe, "a")); err != nil {
		t.Skip("the file system is case-sensitive")
	}
	// A tree with two paths that differ only in case cannot be checked out
	// here, so its scan is made by hand from one file.
	src := t.TempDir()
	write(t, src, "Readme", "x\n")
	e, _, err := inspect(src, "Readme", "")
	if err != nil {
		t.Fatal(err)
	}
	snap := &Snapshot{Files: map[string]Entry{"README": e, "Readme": e}}
	err = WriteDepSnapshot(src, snap, snapRoot(t), "api", "r1")
	if se := reasonOf(t, err); se.Path != "Readme" || !strings.Contains(se.Reason, "same place") {
		t.Fatalf("error = %v", err)
	}
}

func TestCheckLinks(t *testing.T) {
	file := Entry{Hash: "h", Mode: 0o644}
	link := func(target string) Entry { return Entry{Mode: 0o777, Link: target} }
	base := map[string]Entry{
		"file.txt":            file,
		"config.yaml":         file,
		"releases/v2/app.yml": file,
		"sub/x.txt":           file,
	}
	cases := []struct {
		name  string
		links map[string]Entry
		bad   string // the link named, "" when the tree passes
	}{
		{"inside", map[string]Entry{"current": link("releases/v2")}, ""},
		{"inside, from a directory", map[string]Entry{"sub/up": link("../config.yaml")}, ""},
		{"to a link", map[string]Entry{"a": link("config.yaml"), "b": link("a")}, ""},
		{"to the top", map[string]Entry{"top": link(".")}, ""},
		{"absolute", map[string]Entry{"cfg": link("/tmp/config.yaml")}, "cfg"},
		{"out of the tree", map[string]Entry{"shared": link("../shared")}, "shared"},
		{"through a linked directory", map[string]Entry{"d": link("."), "up": link("d/..")}, "up"},
		{"through a linked directory to a file", map[string]Entry{"d": link("sub"), "a": link("d/x.txt")}, "a"},
		{"through a file", map[string]Entry{"link": link("file.txt/../config.yaml")}, "link"},
		{"through a missing directory", map[string]Entry{"link": link("missing/../config.yaml")}, "link"},
		{"to an ignored file", map[string]Entry{"build": link("dist/app")}, "build"},
		{"to git", map[string]Entry{"head": link(".git/HEAD")}, "head"},
		{"to nothing", map[string]Entry{"gone": link("nope")}, "gone"},
		{"file as a directory", map[string]Entry{"slash": link("file.txt/")}, "slash"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]Entry{}
			for p, e := range base {
				files[p] = e
			}
			for p, e := range c.links {
				files[p] = e
			}
			err := CheckLinks(files)
			if c.bad == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if se := reasonOf(t, err); se.Path != c.bad {
				t.Fatalf("names %q, want %q: %v", se.Path, c.bad, err)
			}
		})
	}
}

func TestDepSnapshotRefusesAnEscapingLink(t *testing.T) {
	src := repo(t, map[string]string{"a.txt": "a\n"})
	if err := os.Symlink("/etc/hosts", filepath.Join(src, "hosts")); err != nil {
		t.Fatal(err)
	}
	root := snapRoot(t)
	err := WriteDepSnapshot(src, scanOf(t, src), root, "api", "r1")
	if se := reasonOf(t, err); se.Path != "hosts" {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("the snapshot was started (%v)", err)
	}
}

func TestVerifyDepSnapshotFindsEveryChange(t *testing.T) {
	src := repo(t, map[string]string{"a.txt": "a\n", "sub/b.txt": "b\n"})
	if err := os.Symlink("a.txt", filepath.Join(src, "l")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		change func(tree, root string)
		path   string // named in the error; "" for the snapshot as a whole
	}{
		{"added file", func(tree, _ string) { openDir(t, tree); write(t, tree, "new.txt", "x"); closeDir(t, tree) }, "new.txt"},
		{"added empty directory", func(tree, _ string) { openDir(t, tree); mkdir(t, filepath.Join(tree, "empty")); closeDir(t, tree) }, "empty"},
		{"removed file", func(tree, _ string) {
			openDir(t, filepath.Join(tree, "sub"))
			rm(t, filepath.Join(tree, "sub", "b.txt"))
			closeDir(t, filepath.Join(tree, "sub"))
		}, "sub/b.txt"},
		{"changed content", func(tree, _ string) {
			chmod(t, filepath.Join(tree, "a.txt"), 0o644)
			write(t, tree, "a.txt", "changed")
			chmod(t, filepath.Join(tree, "a.txt"), 0o444)
		}, "a.txt"},
		{"write bit on a file", func(tree, _ string) { chmod(t, filepath.Join(tree, "a.txt"), 0o644) }, "a.txt"},
		{"write bit on a directory", func(tree, _ string) { chmod(t, filepath.Join(tree, "sub"), 0o755) }, "sub"},
		{"write bit on the top", func(tree, _ string) { chmod(t, tree, 0o755) }, "tree/"},
		{"link changed", func(tree, _ string) {
			openDir(t, tree)
			rm(t, filepath.Join(tree, "l"))
			symlink(t, "sub/b.txt", filepath.Join(tree, "l"))
			closeDir(t, tree)
		}, "l"},
		{"manifest removed", func(_, root string) { openDir(t, root); rm(t, filepath.Join(root, DepManifestName)) }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, snap := mustSnapshot(t, src)
			c.change(DepTree(root), root)
			err := VerifyDepSnapshot(root, snap.Hash())
			if err == nil {
				t.Fatal("the changed snapshot verifies")
			}
			if se := reasonOf(t, err); se.Path != c.path {
				t.Fatalf("names %q, want %q: %v", se.Path, c.path, err)
			}
		})
	}
	for _, c := range []struct {
		name   string
		change func(root string)
		want   string
	}{
		{"root replaced by a link", func(root string) {
			moved := root + "-moved"
			if err := os.Rename(root, moved); err != nil {
				t.Fatal(err)
			}
			symlink(t, moved, root)
			t.Cleanup(func() { OpenForRemoval(moved) })
		}, "is a link, not a snapshot's directory"},
		{"root is a file", func(root string) {
			if err := OpenForRemoval(root); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Dir(root), filepath.Base(root), "x")
		}, "it is not a directory"},
		{"manifest replaced by a link", func(root string) {
			openDir(t, root)
			p := filepath.Join(root, DepManifestName)
			if err := os.Rename(p, p+".real"); err != nil {
				t.Fatal(err)
			}
			symlink(t, DepManifestName+".real", p)
			closeDir(t, root)
		}, "is not a regular file"},
		{"write bit on the root", func(root string) { openDir(t, root) }, "its directory "},
		{"write bit on the manifest", func(root string) { chmod(t, filepath.Join(root, DepManifestName), 0o644) }, "its manifest "},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, snap := mustSnapshot(t, src)
			c.change(root)
			err := VerifyDepSnapshot(root, snap.Hash())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
	t.Run("differences beyond the first ten counted", func(t *testing.T) {
		root, snap := mustSnapshot(t, src)
		tree := DepTree(root)
		openDir(t, tree)
		for i := 0; i < 25; i++ {
			write(t, tree, fmt.Sprintf("extra%02d.txt", i), "x")
		}
		se := reasonOf(t, VerifyDepSnapshot(root, snap.Hash()))
		// The top's write bit and 25 added files: ten named, 16 counted.
		if len(se.More) != maxDiffs-1 || se.Omitted != 16 || !strings.Contains(se.Error(), "and 16 more") {
			t.Fatalf("%d named, %d omitted: %v", len(se.More)+1, se.Omitted, se)
		}
	})
	t.Run("every difference named", func(t *testing.T) {
		root, snap := mustSnapshot(t, src)
		tree := DepTree(root)
		openDir(t, tree)
		write(t, tree, "new.txt", "x")
		chmod(t, filepath.Join(tree, "a.txt"), 0o644)
		write(t, tree, "a.txt", "changed")
		err := VerifyDepSnapshot(root, snap.Hash())
		for _, want := range []string{"tree/: a directory with a write bit", "new.txt: a file the manifest does not hold", "a.txt: mode 644", "a.txt: its content differs"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("lacks %q: %v", want, err)
			}
		}
	})
	t.Run("another tree required", func(t *testing.T) {
		root, _ := mustSnapshot(t, src)
		err := VerifyDepSnapshot(root, strings.Repeat("0", 64))
		if se := reasonOf(t, err); !strings.Contains(se.Reason, "names the tree") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("manifest edited to another hash", func(t *testing.T) {
		root, snap := mustSnapshot(t, src)
		p := filepath.Join(root, DepManifestName)
		openDir(t, root)
		chmod(t, p, 0o644)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		other := strings.Repeat("1", 64)
		if err := os.WriteFile(p, []byte(strings.Replace(string(b), snap.Hash(), other, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		err = VerifyDepSnapshot(root, other)
		if se := reasonOf(t, err); !strings.Contains(se.Reason, "hash to") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("not a snapshot", func(t *testing.T) {
		err := VerifyDepSnapshot(src, scanOf(t, src).Hash())
		if se := reasonOf(t, err); !strings.Contains(se.Reason, "is not a snapshot") {
			t.Fatalf("error = %v", err)
		}
	})
}

func openDir(t *testing.T, dir string)  { t.Helper(); chmod(t, dir, 0o755) }
func closeDir(t *testing.T, dir string) { t.Helper(); chmod(t, dir, 0o555) }

func chmod(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.Mkdir(p, 0o555); err != nil {
		t.Fatal(err)
	}
}

func rm(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// The tree hash puts one entry on a line, so a line break in a name or a
// link target could make two trees hash alike: such a tree is refused.
func TestCheckTreeRefusesWhatTheHashCannotTellApart(t *testing.T) {
	h := strings.Repeat("a", 64)
	// Two trees with one serialisation: a link target holding the next
	// entry's line.
	one := map[string]Entry{"a": {Mode: 0o777, Link: "x\nb\x00" + h + "\x00644\x00"}}
	two := map[string]Entry{"a": {Mode: 0o777, Link: "x"}, "b": {Hash: h, Mode: 0o644}}
	if (&Snapshot{Files: one}).Hash() != (&Snapshot{Files: two}).Hash() {
		t.Fatal("the example does not collide")
	}
	if err := CheckTree(one); err == nil {
		t.Fatal("a tree that hashes like another is accepted")
	}
	for _, c := range []struct {
		name  string
		files map[string]Entry
		want  string
	}{
		{"line break in a name", map[string]Entry{"a\nb": {Hash: h, Mode: 0o644}}, "line break"},
		{"line break in a link target", map[string]Entry{"a": {Hash: h, Mode: 0o644}, "l": {Mode: 0o777, Link: "a\nb"}}, "line break"},
		{"absolute path", map[string]Entry{"/etc/passwd": {Hash: h, Mode: 0o644}}, "an absolute path"},
		{"path out of the tree", map[string]Entry{"../x": {Hash: h, Mode: 0o644}}, "leaves the tree"},
		{"unclean path", map[string]Entry{"a//b": {Hash: h, Mode: 0o644}}, "not clean"},
		{"dot", map[string]Entry{".": {Hash: h, Mode: 0o644}}, "empty path"},
		{"no content hash", map[string]Entry{"a": {Hash: "x\n", Mode: 0o644}}, "64 hex digits"},
		{"more than permission bits", map[string]Entry{"a": {Hash: h, Mode: 0o4755}}, "more than permission bits"},
		{"link with a hash", map[string]Entry{"a": {Hash: h, Mode: 0o644}, "l": {Hash: h, Mode: 0o777, Link: "a"}}, "a link with a content hash"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := CheckTree(c.files); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
}

// A manifest is checked before anything in it is used: one with an
// absolute path, which once made the directory walk loop forever, is
// refused although it names the tree its files hash to.
func TestVerifyDepSnapshotRefusesABadManifest(t *testing.T) {
	src := repo(t, map[string]string{"a.txt": "a\n"})
	root, _ := mustSnapshot(t, src)
	files := map[string]Entry{"/abs/x": {Hash: strings.Repeat("a", 64), Mode: 0o644}}
	bad := (&Snapshot{Files: files}).Hash()
	b, err := json.Marshal(DepManifest{Member: "api", RunID: "r1", Tree: bad, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, DepManifestName)
	openDir(t, root)
	chmod(t, p, 0o644)
	if err := os.WriteFile(p, b, 0o444); err != nil {
		t.Fatal(err)
	}
	chmod(t, p, 0o444)
	closeDir(t, root)
	done := make(chan error, 1)
	go func() { done <- VerifyDepSnapshot(root, bad) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "an absolute path") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the verifier did not return")
	}
}
