package worktree

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/guard"
)

// sameAsScan checks that the commit's tree at prefix has what snap saw.
func sameAsScan(t *testing.T, root, commit, prefix string, snap *guard.Snapshot) {
	t.Helper()
	d, err := TreeDiff(context.Background(), root, commit, prefix, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(d) != 0 {
		t.Errorf("differs in %v", d)
	}
}

func TestTreeManifestMatchesScan(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "a.txt", "changed\n")
	write(t, root, "empty", "")
	write(t, root, "deep/er/still/c.txt", "c\n")
	write(t, root, "run.sh", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(root, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("deep/er", filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	write(t, root, "bin/ignored", "x")
	snap, err := guard.Scan(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	p := mustPrepare(t, root, branch)
	sameAsScan(t, root, p.Commit, "", snap)
}

// A working directory below the repository's top compares with the
// commit's subtree at its prefix; files outside it are not looked at.
func TestTreeManifestSubdirectory(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "services/api/main.go", "package main\n")
	write(t, root, "services/api/pkg/x.go", "package pkg\n")
	write(t, root, "a.txt", "outside changed too\n")
	write(t, root, "services/web/y", "y\n")
	dir := filepath.Join(root, "services", "api")
	snap, err := guard.Scan(context.Background(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	p := mustPrepare(t, root, branch)
	prefix, err := Prefix(context.Background(), dir)
	if err != nil || prefix != "services/api" {
		t.Fatalf("prefix %q, %v", prefix, err)
	}
	sameAsScan(t, root, p.Commit, prefix, snap)
}

// The content is compared as a checkout writes it: end-of-line conversion
// applies.
func TestTreeManifestAppliesConversion(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, ".gitattributes", "*.crlf text eol=crlf\n")
	write(t, root, "x.crlf", "one\r\ntwo\r\n")
	snap, err := guard.Scan(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	p := mustPrepare(t, root, branch)
	sameAsScan(t, root, p.Commit, "", snap)
}

// A file changed between the scan and the commit, its mode, and paths
// only on one side are listed; a skipped path is not.
func TestTreeDiffFindsChanges(t *testing.T) {
	_, root, branch := commitRepo(t)
	write(t, root, "gone", "g\n")
	write(t, root, "state/x", "s\n")
	snap, err := guard.Scan(context.Background(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "a.txt", "raced\n")
	write(t, root, "new", "n\n")
	if err := os.Remove(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "src", "b.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, root, "state/x", "changed\n")
	p := mustPrepare(t, root, branch)
	d, err := TreeDiff(context.Background(), root, p.Commit, "", snap, func(p string) bool { return p == "state" || strings.HasPrefix(p, "state/") })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.txt", "gone", "new", "src/b.txt"}; !slices.Equal(d, want) {
		t.Errorf("diff %v, want %v", d, want)
	}
}
