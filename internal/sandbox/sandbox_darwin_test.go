//go:build darwin

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfile(t *testing.T) {
	pl := plan{
		writable: []string{"/w", `/odd"dir`},
		denied:   []string{"/s"},
		reopen:   []string{"/s/n"},
		protect:  []string{"/w/.git/hooks"},
	}
	prof, err := pl.profile()
	if err != nil {
		t.Fatal(err)
	}
	iAllow := strings.Index(prof, `(allow file-write* (subpath "/w") (subpath "/odd\"dir"))`)
	iDeny := strings.Index(prof, `(deny file-write* (subpath "/s"))`)
	iReopen := strings.Index(prof, `(allow file-write* (subpath "/s/n"))`)
	iProtect := strings.Index(prof, `(deny file-write* (subpath "/w/.git/hooks"))`)
	if iAllow < 0 || iDeny < iAllow || iReopen < iDeny || iProtect < iReopen {
		t.Errorf("rules missing or out of order:\n%s", prof)
	}
	if !strings.HasPrefix(prof, "(version 1)\n(allow default)\n(deny file-write*)\n") {
		t.Errorf("profile does not start by denying writes:\n%s", prof)
	}
	if _, err := (plan{writable: []string{"/a\nb"}}).profile(); err == nil {
		t.Error("a path with a newline was accepted")
	}
}

// The directory of the branch's ref is missing when all refs in it are
// packed: a commit makes it again, and no other branch can be made there.
func TestGitPackedRefs(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	repo := filepath.Join(f.outside, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "one")
	wt := filepath.Join(f.state, "worktrees", "r")
	git(t, repo, "branch", "gogol/other")
	git(t, repo, "worktree", "add", "-q", "-b", "gogol/r", wt)
	git(t, repo, "pack-refs", "--all", "--prune")
	p := Policy{WorkDir: wt, StateDir: f.state, NotesDir: f.notes, Git: FindGit(context.Background(), wt)}
	if out, ok := sh(t, p, wt, "git -c user.email=t@t -c user.name=t -c commit.gpgsign=false commit -q --allow-empty -m two"); !ok {
		t.Fatalf("commit in the sandbox: %s", out)
	}
	mustFail(t, p, wt, "git update-ref refs/heads/gogol/other HEAD")
	mustFail(t, p, wt, "git branch gogol/new")
}
