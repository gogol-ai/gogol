//go:build unix

package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fixture is a working directory, a state directory with a notes directory
// and a directory outside both that is not a scratch location.
type fixture struct {
	work, state, notes, outside string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	tmp := t.TempDir()
	f := fixture{work: filepath.Join(tmp, "work"), state: filepath.Join(tmp, "state")}
	f.notes = filepath.Join(f.state, "runs", "r", "notes")
	for _, d := range []string{f.work, f.notes} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.outside = nonScratchDir(t)
	if err := os.WriteFile(filepath.Join(f.state, "state.db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// nonScratchDir makes a directory the sandbox treats as outside the working
// directory and outside scratch space (/tmp, /var/tmp, the user's temporary
// directory), which is writable by design. The package directory is used,
// which is not scratch in a normal checkout; when the checkout itself sits
// in scratch (a clone under /tmp) the home directory is used instead. It is
// removed when the test ends.
func nonScratchDir(t *testing.T) string {
	t.Helper()
	base, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	scratch := []string{os.TempDir(), "/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp"}
	for _, s := range scratch {
		if r, err := filepath.EvalSymlinks(s); err == nil {
			scratch = append(scratch, r)
		}
	}
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real
	}
	for _, s := range scratch {
		if base == s || strings.HasPrefix(base, strings.TrimSuffix(s, "/")+"/") {
			home, err := os.UserHomeDir()
			if err != nil {
				t.Skipf("no directory outside scratch space: %v", err)
			}
			base = home
			break
		}
	}
	dir, err := os.MkdirTemp(base, "gogol-outside-")
	if err != nil {
		t.Skipf("cannot make a directory outside scratch space: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	abs, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func (f fixture) policy() Policy {
	return Policy{WorkDir: f.work, StateDir: f.state, NotesDir: f.notes}
}

func requireSandbox(t *testing.T) {
	t.Helper()
	if err := Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
}

// TestSandboxRequired fails where GOGOL_TEST_REQUIRE_SANDBOX is set and this
// machine cannot sandbox a process. The tests of the sandbox, here and in
// other packages, skip themselves on such a machine; a CI job sets the
// variable so that its green result means they ran.
func TestSandboxRequired(t *testing.T) {
	if os.Getenv("GOGOL_TEST_REQUIRE_SANDBOX") == "" {
		t.Skip("GOGOL_TEST_REQUIRE_SANDBOX is not set")
	}
	if err := Check(); err != nil {
		t.Fatalf("GOGOL_TEST_REQUIRE_SANDBOX is set and no sandbox works here: %v", err)
	}
}

// sh runs script under the policy and returns its combined output and
// whether it exited 0.
func sh(t *testing.T, p Policy, dir, script string) (string, bool) {
	t.Helper()
	argv, err := Wrap(p, "/bin/sh", []string{"-c", script})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func mustWrite(t *testing.T, p Policy, dir, path string) {
	t.Helper()
	if out, ok := sh(t, p, dir, "echo x > '"+path+"'"); !ok {
		t.Errorf("write to %s was refused: %s", path, out)
	}
}

func mustFail(t *testing.T, p Policy, dir, script string) {
	t.Helper()
	if out, ok := sh(t, p, dir, script); ok {
		t.Errorf("%q succeeded, output: %s", script, out)
	}
}

func TestEnforcement(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	p := f.policy()

	t.Run("working directory and scratch space are writable", func(t *testing.T) {
		mustWrite(t, p, f.work, filepath.Join(f.work, "a.txt"))
		tmp := t.TempDir()
		mustWrite(t, p, f.work, filepath.Join(tmp, "scratch.txt"))
	})
	t.Run("notes directory is writable", func(t *testing.T) {
		mustWrite(t, p, f.work, filepath.Join(f.notes, "n.txt"))
	})
	t.Run("state is not writable", func(t *testing.T) {
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.state, "evil")+"'")
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.state, "state.db")+"'")
		mustFail(t, p, f.work, "rm '"+filepath.Join(f.state, "state.db")+"'")
		mustFail(t, p, f.work, "mkdir '"+filepath.Join(f.state, "runs", "r2")+"'")
		mustFail(t, p, f.work, "rm -rf '"+filepath.Join(f.state, "runs")+"'")
		if b, err := os.ReadFile(filepath.Join(f.state, "state.db")); err != nil || string(b) != "db" {
			t.Errorf("state.db was changed: %q %v", b, err)
		}
	})
	t.Run("the state directory cannot be renamed away", func(t *testing.T) {
		mustFail(t, p, f.work, "mv '"+f.state+"' '"+f.state+".moved'")
		if _, err := os.Stat(f.state); err != nil {
			t.Errorf("state directory is gone: %v", err)
		}
	})
	t.Run("a symlink does not lead into the state", func(t *testing.T) {
		if err := os.Symlink(f.state, filepath.Join(f.work, "link")); err != nil {
			t.Fatal(err)
		}
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.work, "link", "evil")+"'")
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.work, "link", "state.db")+"'")
	})
	t.Run("other places are not writable", func(t *testing.T) {
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.outside, "o.txt")+"'")
		mustFail(t, p, f.work, "echo x > \"$HOME/.gogol-sandbox-test\"")
	})
	t.Run("sandbox_write opens a path", func(t *testing.T) {
		q := p
		q.Write = []string{f.outside}
		mustWrite(t, q, f.work, filepath.Join(f.outside, "o.txt"))
	})
	t.Run("a writable path inside the state is refused", func(t *testing.T) {
		q := p
		q.Write = []string{filepath.Join(f.state, "runs")}
		if _, err := Wrap(q, "/bin/true", nil); err == nil {
			t.Error("Wrap accepted a write path inside the state directory")
		}
	})
	t.Run("reading is not restricted", func(t *testing.T) {
		if out, ok := sh(t, p, f.work, "cat '"+filepath.Join(f.state, "state.db")+"'"); !ok || out != "db" {
			t.Errorf("read state.db: %q %v", out, ok)
		}
	})
	t.Run("the exit status passes through", func(t *testing.T) {
		argv, err := Wrap(p, "/bin/sh", []string{"-c", "exit 7"})
		if err != nil {
			t.Fatal(err)
		}
		err = exec.Command(argv[0], argv[1:]...).Run()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 {
			t.Errorf("exit status: %v", err)
		}
	})
}

// A run in a worktree works inside the state directory: the worktree is
// writable, the rest of the state is not.
func TestWorkDirInsideState(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	work := filepath.Join(f.state, "worktrees", "r")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Policy{WorkDir: work, StateDir: f.state, NotesDir: f.notes}
	mustWrite(t, p, work, filepath.Join(work, "a.txt"))
	mustFail(t, p, work, "echo x > '"+filepath.Join(f.state, "state.db")+"'")
	mustFail(t, p, work, "echo x > '"+filepath.Join(f.state, "worktrees", "other")+"'")
}

// The state directory inside the working directory is protected too, and
// stays so after the working directory is allowed.
func TestStateInsideWorkDir(t *testing.T) {
	requireSandbox(t)
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	state := filepath.Join(work, ".gogol")
	notes := filepath.Join(state, "notes")
	if err := os.MkdirAll(notes, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Policy{WorkDir: work, StateDir: state, NotesDir: notes}
	mustWrite(t, p, work, filepath.Join(work, "a.txt"))
	mustWrite(t, p, work, filepath.Join(notes, "n.txt"))
	mustFail(t, p, work, "echo x > '"+filepath.Join(state, "evil")+"'")
	mustFail(t, p, work, "mv '"+state+"' '"+state+".moved'")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestGitPlainCheckout(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	git(t, f.work, "init", "-q")
	if err := os.WriteFile(filepath.Join(f.work, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, f.work, "add", "a")
	git(t, f.work, "commit", "-qm", "one")
	g := FindGit(context.Background(), f.work)
	if g == nil || g.HeadRef == "" {
		t.Fatalf("FindGit: %+v", g)
	}
	p := f.policy()
	p.Git = g
	if out, ok := sh(t, p, f.work, "echo b > b && git add b && git -c user.email=t@t -c user.name=t -c commit.gpgsign=false commit -qm two"); !ok {
		t.Fatalf("commit in the sandbox: %s", out)
	}
	hooks := filepath.Join(f.work, ".git", "hooks", "pre-commit")
	mustFail(t, p, f.work, "echo 'touch /tmp/pwned' > '"+hooks+"'")
	mustFail(t, p, f.work, "git config core.hooksPath /tmp/x")
	mustFail(t, p, f.work, "echo x >> .git/config")
}

func TestGitLinkedWorktree(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	repo := filepath.Join(f.outside, "repo") // not scratch space, which is writable
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a")
	git(t, repo, "commit", "-qm", "one")
	wt := filepath.Join(f.state, "worktrees", "r")
	git(t, repo, "branch", "gogol/other")
	git(t, repo, "branch", "gogol/lane/other/t/1")
	git(t, repo, "worktree", "add", "-q", "-b", "gogol/r", wt)
	g := FindGit(context.Background(), wt)
	if g == nil || g.HeadRef != "refs/heads/gogol/r" || g.Dir == g.Common {
		t.Fatalf("FindGit: %+v", g)
	}
	p := Policy{WorkDir: wt, StateDir: f.state, NotesDir: f.notes, Git: g}
	if out, ok := sh(t, p, wt, "echo b > b && git add b && git -c user.email=t@t -c user.name=t -c commit.gpgsign=false commit -qm two"); !ok {
		t.Fatalf("commit in the sandbox: %s", out)
	}
	// The commit moved the run's branch, and only that.
	if got := git(t, repo, "log", "-1", "--format=%s", "gogol/r"); got != "two" {
		t.Errorf("branch gogol/r is at %q", got)
	}
	if got := git(t, repo, "log", "-1", "--format=%s", "main"); got != "one" {
		t.Errorf("main moved to %q", got)
	}
	// Branches of other runs lie in the same directory.
	refs := filepath.Join(repo, ".git", "refs", "heads", "gogol")
	for _, b := range []string{"gogol/other", "gogol/lane/other/t/1"} {
		mustFail(t, p, wt, "git update-ref refs/heads/"+b+" HEAD")
		mustFail(t, p, wt, "git update-ref -d refs/heads/"+b)
		if got := git(t, repo, "log", "-1", "--format=%s", b); got != "one" {
			t.Errorf("%s moved to %q", b, got)
		}
	}
	mustFail(t, p, wt, "echo x > '"+filepath.Join(refs, "other")+"'")
	mustFail(t, p, wt, "echo x > '"+filepath.Join(repo, ".git", "logs", "refs", "heads", "gogol", "other")+"'")
	mustFail(t, p, wt, "mv '"+refs+"' '"+filepath.Join(wt, "moved")+"'")
	mustFail(t, p, wt, "git branch other")
	mustFail(t, p, wt, "git update-ref refs/heads/main HEAD")
	mustFail(t, p, wt, "echo x >> '"+filepath.Join(repo, ".git", "config")+"'")
	mustFail(t, p, wt, "echo x > '"+filepath.Join(repo, ".git", "hooks", "post-commit")+"'")
}

func TestPlanOrder(t *testing.T) {
	f := newFixture(t)
	pl, err := Policy{WorkDir: f.work, StateDir: f.state, NotesDir: f.notes, Write: []string{f.outside}}.plan()
	if err != nil {
		t.Fatal(err)
	}
	has := func(list []string, p string) bool {
		for _, v := range list {
			if v == Resolve(p) {
				return true
			}
		}
		return false
	}
	if !has(pl.writable, f.work) || !has(pl.writable, f.outside) || !has(pl.denied, f.state) || !has(pl.reopen, f.notes) {
		t.Errorf("plan: %+v", pl)
	}
	if has(pl.writable, f.state) {
		t.Errorf("state is writable: %+v", pl)
	}
}

func TestWriteRefusals(t *testing.T) {
	f := newFixture(t)
	for name, p := range map[string]Policy{
		"relative work dir": {WorkDir: "work", StateDir: f.state},
		"relative state":    {WorkDir: f.work, StateDir: "state"},
		"relative write":    {WorkDir: f.work, StateDir: f.state, Write: []string{"x"}},
		"newline in path":   {WorkDir: f.work, StateDir: f.state, Write: []string{"/a\nb"}},
		"write in state":    {WorkDir: f.work, StateDir: f.state, Write: []string{filepath.Join(f.state, "x")}},
	} {
		if _, err := Wrap(p, "/bin/true", nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestResolveAndWithin(t *testing.T) {
	d := t.TempDir()
	real := filepath.Join(d, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(d, "ln")); err != nil {
		t.Fatal(err)
	}
	want := Resolve(real)
	if got := Resolve(filepath.Join(d, "ln")); got != want {
		t.Errorf("symlink: %q, want %q", got, want)
	}
	if got := Resolve(filepath.Join(d, "ln", "new", "x")); got != filepath.Join(want, "new", "x") {
		t.Errorf("missing tail: %q", got)
	}
	if !Within("/a/b", "/a/b") || !Within("/a/b", "/a/b/c") || Within("/a/b", "/a/bc") || Within("/a/b", "/a") {
		t.Error("Within")
	}
}

// A reviewer's policy leaves its working directory readable and
// unwritable, the state unwritable, and scratch space writable; the same
// directory stays writable for a worker.
func TestReadOnlyWorkDir(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	if err := os.WriteFile(filepath.Join(f.work, "a.go"), []byte("package a"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := Policy{WorkDir: f.work, StateDir: f.state, ReadOnlyWorkDir: true}
	mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.work, "a.go")+"'")
	mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.work, "new.txt")+"'")
	mustFail(t, p, f.work, "rm '"+filepath.Join(f.work, "a.go")+"'")
	mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.state, "evil")+"'")
	if out, ok := sh(t, p, f.work, "cat a.go"); !ok || out != "package a" {
		t.Errorf("read a.go: %q %v", out, ok)
	}
	mustWrite(t, p, f.work, filepath.Join(t.TempDir(), "scratch.txt"))
	if b, _ := os.ReadFile(filepath.Join(f.work, "a.go")); string(b) != "package a" {
		t.Errorf("a.go = %q", b)
	}
	mustWrite(t, f.policy(), f.work, filepath.Join(f.work, "a.go"))
}

// Protect keeps a path read-only inside a writable one, for a worker and
// for a reviewer.
func TestProtect(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	conf := filepath.Join(f.outside, "conf")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(conf, "settings.json")
	os.WriteFile(settings, []byte("{}"), 0o644)
	for _, readOnly := range []bool{false, true} {
		p := f.policy()
		p.ReadOnlyWorkDir = readOnly
		p.Write = []string{conf}
		p.Protect = []string{settings}
		mustWrite(t, p, f.work, filepath.Join(conf, "session"))
		mustFail(t, p, f.work, "echo x >> '"+settings+"'")
		mustFail(t, p, f.work, "mv '"+settings+"' '"+settings+".old'")
		if b, _ := os.ReadFile(settings); string(b) != "{}" {
			t.Errorf("settings changed: %q", b)
		}
	}
	// A protected file that is a symbolic link in a writable directory:
	// neither what it points at nor the link itself can be changed.
	target := filepath.Join(f.outside, "dotfiles.json")
	os.WriteFile(target, []byte("{}"), 0o644)
	link := filepath.Join(conf, "linked.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range []bool{false, true} {
		p := f.policy()
		p.ReadOnlyWorkDir = readOnly
		p.Write = []string{conf}
		p.Protect = []string{link}
		if runtime.GOOS == "linux" {
			// bubblewrap cannot protect the link: nothing is started.
			if _, err := Wrap(p, "/bin/sh", nil); err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("a protected link in a writable directory: %v", err)
			}
			// In a directory that is not writable it needs no protection.
			p.Write = nil
			if _, err := Wrap(p, "/bin/sh", nil); err != nil {
				t.Errorf("a protected link in a read-only directory: %v", err)
			}
			mustFail(t, p, f.work, "rm -f '"+link+"' && test ! -L '"+link+"'")
			continue
		}
		mustWrite(t, p, f.work, filepath.Join(conf, "session2"))
		mustFail(t, p, f.work, "echo x >> '"+link+"'")
		mustFail(t, p, f.work, "rm -f '"+link+"' && test ! -L '"+link+"'")
		mustFail(t, p, f.work, "mv '"+link+"' '"+link+".old'")
		mustFail(t, p, f.work, "echo '{\"x\":1}' > '"+conf+"/new' && mv -f '"+conf+"/new' '"+link+"'")
		if dst, err := os.Readlink(link); err != nil || dst != target {
			t.Errorf("the link changed: %q %v", dst, err)
		}
		if b, _ := os.ReadFile(target); string(b) != "{}" {
			t.Errorf("the link's target changed: %q", b)
		}
	}
	// A chain: a link to a link, and a file reached through a link to its
	// directory. Every link in the writable directory is protected.
	second := filepath.Join(conf, "second.json")
	first := filepath.Join(conf, "first.json")
	realDir := filepath.Join(f.outside, "realdir")
	dirLink := filepath.Join(conf, "dir")
	os.MkdirAll(realDir, 0o755)
	os.WriteFile(filepath.Join(realDir, "s.json"), []byte("{}"), 0o644)
	for l, to := range map[string]string{second: target, first: "second.json", dirLink: realDir} {
		if err := os.Symlink(to, l); err != nil {
			t.Fatal(err)
		}
	}
	// A link whose target goes through a link to a directory and back.
	back := filepath.Join(conf, "back.json")
	if err := os.Symlink("dir/../dotfiles.json", back); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(back); !slices.Contains(got, Resolve(conf)+"/dir") || !slices.Contains(got, Resolve(conf)+"/back.json") {
		t.Errorf("linksOf(%s) = %q, without the link its target goes through", back, got)
	}
	chain := f.policy()
	chain.Write = []string{conf}
	chain.Protect = []string{first, filepath.Join(dirLink, "s.json")}
	pl, err := chain.plan()
	if err != nil {
		t.Fatal(err)
	}
	got := pl.writableLinks()
	for _, l := range []string{first, second, dirLink} {
		if !slices.Contains(got, Resolve(filepath.Dir(l))+"/"+filepath.Base(l)) {
			t.Errorf("link %s is not protected: %q", l, got)
		}
	}
	if runtime.GOOS == "linux" {
		if _, err := Wrap(chain, "/bin/sh", nil); err == nil {
			t.Error("a chain of links in a writable directory was accepted")
		}
	} else {
		for _, l := range []string{first, second, dirLink} {
			mustFail(t, chain, f.work, "rm -f '"+l+"' && test ! -L '"+l+"'")
			mustFail(t, chain, f.work, "mv '"+l+"' '"+l+".old'")
		}
		mustFail(t, chain, f.work, "echo x >> '"+filepath.Join(dirLink, "s.json")+"'")
		mustWrite(t, chain, f.work, filepath.Join(conf, "session3"))
	}
	p := f.policy()
	p.Protect = []string{"relative"}
	if _, err := Wrap(p, "/bin/sh", nil); err == nil {
		t.Error("a relative protected path was accepted")
	}
}

// A protected path that does not exist yet cannot be made by the program:
// git would run a hook, and an agent CLI would read settings, put there.
func TestProtectMissing(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	repo := filepath.Join(f.outside, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main", "--template=")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "one")
	conf := filepath.Join(f.outside, "conf")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	settings, env := filepath.Join(conf, "settings.json"), filepath.Join(conf, ".env")
	p := Policy{WorkDir: repo, StateDir: f.state, NotesDir: f.notes, Git: FindGit(context.Background(), repo),
		Write: []string{conf}, Protect: []string{settings, env}}
	gitDir := filepath.Join(repo, ".git")
	mustFail(t, p, repo, "mkdir -p '"+gitDir+"/hooks' && echo x > '"+gitDir+"/hooks/pre-commit'")
	mustFail(t, p, repo, "echo x > '"+gitDir+"/config.worktree'")
	mustFail(t, p, repo, "echo x > '"+settings+"'")
	mustFail(t, p, repo, "echo x > '"+env+"'")
	mustWrite(t, p, repo, filepath.Join(conf, "session"))
	if out, ok := sh(t, p, repo, "git -c user.email=t@t -c user.name=t -c commit.gpgsign=false commit -q --allow-empty -m two"); !ok {
		t.Errorf("commit in the sandbox: %s", out)
	}
	// What may have been made in their place means nothing to a reader.
	for path, want := range map[string]string{settings: "{}\n", env: ""} {
		if b, err := os.ReadFile(path); err == nil && string(b) != want {
			t.Errorf("%s holds %q", path, b)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(gitDir, "hooks")); len(entries) != 0 {
		t.Errorf("hooks hold %v", entries)
	}
	// Nothing is made where the program could not write anyway.
	p.Write = nil
	other := filepath.Join(f.outside, "other.json")
	p.Protect = []string{other}
	mustFail(t, p, repo, "echo x > '"+other+"'")
	if _, err := os.Lstat(other); err == nil {
		t.Errorf("%s was made", other)
	}
}
