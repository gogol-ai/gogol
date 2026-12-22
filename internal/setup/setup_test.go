//go:build unix

package setup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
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

// repo is a repository with one commit: a lock file, an ignore rule for
// deps/ and .env, web/app.js and shared/config.json.
func repo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	write(t, dir, ".gitignore", "deps/\n.env\n")
	write(t, dir, "package-lock.json", "{}\n")
	write(t, dir, "web/app.js", "app\n")
	write(t, dir, "shared/config.json", "{}\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// request is a setup of the checkout at root, run in its subdirectory sub.
func request(t *testing.T, root, sub, command string) Request {
	t.Helper()
	logs := t.TempDir()
	return Request{
		Setup:    &workflow.Setup{Command: command, Timeout: time.Minute},
		Checkout: Checkout{Root: root, Dir: filepath.Join(root, filepath.FromSlash(sub))},
		RunID:    "run-1", For: workflow.SetupForRun,
		StdoutPath: filepath.Join(logs, "out.log"), StderrPath: filepath.Join(logs, "err.log"),
	}
}

// run begins and runs a setup on a checkout without a recorded base.
func run(t *testing.T, r Request) Result {
	t.Helper()
	st, err := Begin(context.Background(), r.Checkout, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return Run(context.Background(), r, st)
}

// Task 2.1: exit status 0 and 1.
func TestExitStatus(t *testing.T) {
	root := repo(t)
	r := request(t, root, "", "echo preparing; mkdir -p deps && echo x > deps/lib")
	res := run(t, r)
	if !res.Succeeded() || res.ExitCode == nil || *res.ExitCode != 0 || res.Tree == "" || res.Error != "" {
		t.Fatalf("result = %+v", res)
	}
	if b, _ := os.ReadFile(r.StdoutPath); string(b) != "preparing\n" {
		t.Fatalf("stdout log = %q", b)
	}
	r = request(t, root, "", "echo broken >&2; exit 1")
	res = run(t, r)
	if res.Outcome != Failed || res.ExitCode == nil || *res.ExitCode != 1 || !strings.Contains(res.Error, "status 1") {
		t.Fatalf("result = %+v", res)
	}
	if b, _ := os.ReadFile(r.StderrPath); string(b) != "broken\n" {
		t.Fatalf("stderr log = %q", b)
	}
}

// Task 2.1, "Timeout": the whole process group is stopped.
func TestTimeoutKillsGroup(t *testing.T) {
	root := repo(t)
	r := request(t, root, "", "mkdir -p deps; sleep 300 & echo $! > deps/child; wait")
	r.Setup.Timeout = time.Second
	res := run(t, r)
	if res.Outcome != Timeout || !strings.Contains(res.Error, "timeout of 1s") {
		t.Fatalf("result = %+v", res)
	}
	b, err := os.ReadFile(filepath.Join(root, "deps", "child"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && syscall.Kill(pid, 0) == nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the setup's background process %d outlived the timeout", pid)
	}
}

// Task 2.1, "Setup environment": an empty allowlist leaves
// only gogol's variables and the default PATH.
func TestEnvironment(t *testing.T) {
	root := repo(t)
	t.Setenv("SECRET_TOKEN", "s3cret")
	// What an outer gogol would have set is not passed on.
	t.Setenv("GOGOL_LANE_TASK", "outer")
	t.Setenv("GOGOL_TASK_ID", "outer")
	r := request(t, root, "", "mkdir -p deps && env > deps/env")
	r.Environ = []string{"PATH=/usr/bin:/bin"}
	if res := run(t, r); !res.Succeeded() {
		t.Fatalf("result = %+v", res)
	}
	got := map[string]string{}
	b, _ := os.ReadFile(filepath.Join(root, "deps", "env"))
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		// The shell's own.
		if slices.Contains([]string{"PWD", "OLDPWD", "SHLVL", "_"}, k) {
			continue
		}
		got[k] = v
	}
	want := map[string]string{"PATH": "/usr/bin:/bin", "GOGOL_RUN_ID": "run-1", "GOGOL_SETUP_FOR": "run", "GOGOL_REPO_DIR": root}
	if len(got) != len(want) {
		t.Fatalf("environment = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	// A lane's setup is told its task; without an allowlist the rest is
	// inherited.
	r = request(t, root, "", `mkdir -p deps && echo "$GOGOL_SETUP_FOR $GOGOL_LANE_TASK $SECRET_TOKEN ${GOGOL_TASK_ID-unset}" > deps/lane`)
	r.For, r.LaneTask = workflow.SetupForLane, "api"
	if res := run(t, r); !res.Succeeded() {
		t.Fatalf("result = %+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "deps", "lane")); string(b) != "lane api s3cret unset\n" {
		t.Fatalf("lane environment = %q", b)
	}
}

// Task 2.1, "Copying an ignored file": GOGOL_REPO_DIR is the
// main working tree also from a linked worktree, and the setup runs in the
// run's subdirectory of the checkout.
func TestRepoDirFromLinkedWorktree(t *testing.T) {
	root := repo(t)
	write(t, root, ".env", "KEY=1\n")
	wt := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-wt")
	git(t, root, "worktree", "add", "-q", "--detach", wt)
	t.Cleanup(func() { os.RemoveAll(wt) })
	r := request(t, wt, "web", `cp "$GOGOL_REPO_DIR/.env" ../.env && mkdir -p ../deps && pwd > ../deps/pwd`)
	res := run(t, r)
	if !res.Succeeded() {
		t.Fatalf("result = %+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(wt, ".env")); string(b) != "KEY=1\n" {
		t.Fatalf(".env in the checkout = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "deps", "pwd")); strings.TrimSpace(string(b)) != filepath.Join(wt, "web") {
		t.Fatalf("working directory = %q, want %s", b, filepath.Join(wt, "web"))
	}
}

// Task 2.2, "Setup leaves the checkout unchanged".
func TestCheckoutRule(t *testing.T) {
	cases := []struct {
		name, sub, command string
		outcome            string
		changed            []guard.Change
	}{
		{"ignored directory created", "", "mkdir -p deps/a && echo x > deps/a/b", OK, nil},
		{"tracked file rewritten", "", "echo '{\"v\":2}' > package-lock.json", Changed,
			[]guard.Change{{Path: "package-lock.json", Change: guard.Modified}}},
		{"tracked file rewritten and exit 1", "", "echo x > package-lock.json; exit 1", Failed,
			[]guard.Change{{Path: "package-lock.json", Change: guard.Modified}}},
		{"untracked file created", "", "echo x > notes.txt", Changed,
			[]guard.Change{{Path: "notes.txt", Change: guard.Created}}},
		{"tracked file removed", "", "rm web/app.js", Changed,
			[]guard.Change{{Path: "web/app.js", Change: guard.Deleted}}},
		{"file outside the working subdirectory", "web", "echo '{\"x\":1}' > ../shared/config.json", Changed,
			[]guard.Change{{Path: "shared/config.json", Change: guard.Modified}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := repo(t)
			res := run(t, request(t, root, c.sub, c.command))
			if res.Outcome != c.outcome || !slices.Equal(res.Changed, c.changed) || res.ChangedTotal != len(c.changed) {
				t.Fatalf("result = %+v", res)
			}
			if (res.Tree == "") != (len(c.changed) > 0) {
				t.Fatalf("tree %q with changes %v", res.Tree, res.Changed)
			}
			for _, ch := range c.changed {
				if !strings.Contains(res.Error, ch.Path) {
					t.Errorf("error %q does not name %s", res.Error, ch.Path)
				}
			}
		})
	}
}

// Task 2.2: at most MaxPaths paths are named, and their number is kept.
func TestCheckoutRuleNamesTenPaths(t *testing.T) {
	root := repo(t)
	res := run(t, request(t, root, "", "for i in 01 02 03 04 05 06 07 08 09 10 11 12; do echo x > new-$i.txt; done"))
	if res.Outcome != Changed || len(res.Changed) != MaxPaths || res.ChangedTotal != 12 || !strings.Contains(res.Error, "and 2 more") {
		t.Fatalf("result = %+v", res)
	}
}

// Task 2.2: a submodule the setup initialises is not part of the hash.
func TestSubmoduleInitialised(t *testing.T) {
	root := repo(t)
	sub := t.TempDir()
	git(t, sub, "init", "-q", "-b", "main")
	git(t, sub, "config", "user.email", "t@example.com")
	git(t, sub, "config", "user.name", "t")
	write(t, sub, "lib.txt", "lib\n")
	git(t, sub, "add", "-A")
	git(t, sub, "commit", "-q", "-m", "lib")
	git(t, root, "submodule", "add", "-q", sub, "vendor/lib")
	git(t, root, "commit", "-q", "-m", "add submodule")
	wt := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-wt")
	git(t, root, "worktree", "add", "-q", "--detach", wt)
	t.Cleanup(func() { os.RemoveAll(wt) })
	if _, err := os.Stat(filepath.Join(wt, "vendor", "lib", "lib.txt")); err == nil {
		t.Fatal("the submodule is already initialised in the new worktree")
	}
	res := run(t, request(t, wt, "", "git -c protocol.file.allow=always submodule update --init -q"))
	if !res.Succeeded() {
		b, _ := os.ReadFile(request(t, wt, "", "").StderrPath)
		t.Fatalf("result = %+v\n%s", res, b)
	}
	if _, err := os.Stat(filepath.Join(wt, "vendor", "lib", "lib.txt")); err != nil {
		t.Fatalf("the submodule was not initialised: %v", err)
	}
}

// Task 2.3, "A setup starts from the checkout as made".
func TestBaseRule(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	commit := git(t, root, "rev-parse", "HEAD")
	manifest := filepath.Join(t.TempDir(), "setup", "run.base.json")
	ran := filepath.Join(root, "deps", "ran")
	r := request(t, root, "", "mkdir -p deps && echo x >> deps/ran")

	// A first setup takes the base and writes its manifest before running.
	st, err := Begin(ctx, r.Checkout, nil, commit, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Taken || st.IsRefused() || st.Base.Tree == "" || st.Base.Commit != commit || st.Base.Manifest != manifest {
		t.Fatalf("start = %+v", st)
	}
	m, err := guard.LoadFile(manifest)
	if err != nil || m.Hash() != st.Base.Tree {
		t.Fatalf("manifest: %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("Begin ran the command")
	}
	if res := Run(ctx, r, st); !res.Succeeded() || res.Tree != st.Base.Tree {
		t.Fatalf("result = %+v", res)
	}
	base := st.Base

	// A repeat on the unchanged checkout runs, over the ignored files the
	// first one left.
	st, err = Begin(ctx, r.Checkout, &base, "", "")
	if err != nil || st.Taken || st.IsRefused() || st.Base != base {
		t.Fatalf("start = %+v, %v", st, err)
	}
	if res := Run(ctx, r, st); !res.Succeeded() {
		t.Fatalf("result = %+v", res)
	}
	if b, _ := os.ReadFile(ran); string(b) != "x\nx\n" {
		t.Fatalf("ran = %q", b)
	}

	refused := func(want []guard.Change, words ...string) {
		t.Helper()
		st, err := Begin(ctx, r.Checkout, &base, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !st.IsRefused() || !slices.Equal(st.Refused, want) {
			t.Fatalf("refused = %+v, want %+v", st.Refused, want)
		}
		res := Run(ctx, r, st)
		if res.Outcome != Refused || !res.NotStarted || res.ExitCode != nil {
			t.Fatalf("result = %+v", res)
		}
		for _, w := range append(words, commit[:12]) {
			if !strings.Contains(res.Error, w) {
				t.Errorf("error %q does not hold %q", res.Error, w)
			}
		}
		if b, _ := os.ReadFile(ran); string(b) != "x\nx\n" {
			t.Fatalf("the refused setup ran: %q", b)
		}
	}
	// A rewritten tracked file.
	write(t, root, "package-lock.json", "{\"v\":2}\n")
	refused([]guard.Change{{Path: "package-lock.json", Change: guard.Modified}},
		"modified package-lock.json", "checkout "+commit+" -- package-lock.json")
	git(t, root, "checkout", commit, "--", "package-lock.json")
	// An added untracked file.
	write(t, root, "left over.txt", "x\n")
	refused([]guard.Change{{Path: "left over.txt", Change: guard.Created}}, "created left over.txt", "clean -f -- 'left over.txt'")
	os.Remove(filepath.Join(root, "left over.txt"))
	// A removed tracked file is named from the manifest.
	os.Remove(filepath.Join(root, "web", "app.js"))
	refused([]guard.Change{{Path: "web/app.js", Change: guard.Deleted}}, "deleted web/app.js", "checkout "+commit+" -- web/app.js")
	git(t, root, "checkout", commit, "--", "web/app.js")

	// Restored, it runs again.
	st, err = Begin(ctx, r.Checkout, &base, "", "")
	if err != nil || st.IsRefused() {
		t.Fatalf("start = %+v, %v", st, err)
	}
	if res := Run(ctx, r, st); !res.Succeeded() {
		t.Fatalf("result = %+v", res)
	}
}

// Task 2.3: without its manifest a changed checkout is still refused.
func TestBaseRuleWithoutManifest(t *testing.T) {
	ctx := context.Background()
	root := repo(t)
	r := request(t, root, "", "true")
	st, err := Begin(ctx, r.Checkout, nil, "abc", filepath.Join(t.TempDir(), "m.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := st.Base
	os.Remove(base.Manifest)
	write(t, root, "package-lock.json", "changed\n")
	st, err = Begin(ctx, r.Checkout, &base, "", "")
	if err != nil || !st.IsRefused() {
		t.Fatalf("start = %+v, %v", st, err)
	}
	if res := Run(ctx, r, st); res.Outcome != Refused || !strings.Contains(res.Error, "manifest is missing") {
		t.Fatalf("result = %+v", res)
	}
}

// The command's first output is reported once; its process group is
// reported before it starts, and an error there keeps it from running.
func TestCallbacks(t *testing.T) {
	root := repo(t)
	r := request(t, root, "", "echo one; echo two")
	outputs := 0
	r.OnOutput = func() { outputs++ }
	var seen executor.Process
	r.Started = func(p executor.Process) error { seen = p; return nil }
	if res := run(t, r); !res.Succeeded() || outputs != 1 || seen.PGID == 0 {
		t.Fatalf("result = %+v, outputs = %d, process = %+v", res, outputs, seen)
	}
	r = request(t, root, "", "mkdir -p deps && touch deps/started")
	r.Started = func(executor.Process) error { return errors.New("not recorded") }
	res := run(t, r)
	if res.Outcome != Error || !res.NotStarted || !strings.Contains(res.Error, "not recorded") {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "deps", "started")); err == nil {
		t.Fatal("the command ran although its process could not be recorded")
	}
}

// library is a repository with two commits, to clone or add as a submodule.
func library(t *testing.T) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	write(t, dir, "lib.txt", "one\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "one")
	first = git(t, dir, "rev-parse", "HEAD")
	write(t, dir, "lib.txt", "two\n")
	git(t, dir, "commit", "-q", "-am", "two")
	return dir, first, git(t, dir, "rev-parse", "HEAD")
}

func changedHas(res Result, part string) bool {
	for _, c := range res.Changed {
		if strings.Contains(c.Change+" "+c.Path, part) {
			return true
		}
	}
	return false
}

// A nested git repository is no file, so the tree hash does not see it,
// while a commit of the checkout would record it as a gitlink: a setup
// that makes one git does not ignore changed the checkout, and one below
// an ignored path did not.
func TestNestedRepositoryIsAChange(t *testing.T) {
	lib, _, _ := library(t)
	t.Run("not ignored", func(t *testing.T) {
		root := repo(t)
		res := run(t, request(t, root, "", "git clone -q "+lib+" vendor"))
		if res.Outcome != Changed || !changedHas(res, "created (a git repository git does not ignore) vendor") {
			t.Fatalf("result = %+v", res)
		}
		if !strings.Contains(res.Error, "vendor") {
			t.Errorf("error = %q", res.Error)
		}
	})
	t.Run("without a commit", func(t *testing.T) {
		root := repo(t)
		res := run(t, request(t, root, "", "git init -q tools/cache"))
		if res.Outcome != Changed || !changedHas(res, "tools/cache") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("ignored", func(t *testing.T) {
		root := repo(t)
		if res := run(t, request(t, root, "", "git clone -q "+lib+" deps/lib")); !res.Succeeded() {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("refuses a repeated setup", func(t *testing.T) {
		ctx := context.Background()
		root := repo(t)
		manifest := filepath.Join(t.TempDir(), "run.base.json")
		r := request(t, root, "", "git clone -q "+lib+" vendor")
		st, err := Begin(ctx, r.Checkout, nil, "", manifest)
		if err != nil {
			t.Fatal(err)
		}
		if res := Run(ctx, r, st); res.Outcome != Changed {
			t.Fatalf("result = %+v", res)
		}
		again, err := Begin(ctx, r.Checkout, &st.Base, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !again.IsRefused() || !strings.Contains(again.Refusal(root), "vendor") {
			t.Fatalf("start = %+v", again)
		}
		if res := Run(ctx, r, again); res.Outcome != Refused || !res.NotStarted {
			t.Fatalf("result = %+v", res)
		}
	})
}

// A submodule checked out at the commit the checkout records is no change;
// at another commit it is, since a commit of the checkout would move it.
func TestSubmoduleCommitIsAChange(t *testing.T) {
	lib, first, second := library(t)
	root := repo(t)
	git(t, root, "-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "vendor/lib")
	git(t, root, "commit", "-q", "-m", "add submodule")
	if got := git(t, root, "rev-parse", "HEAD:vendor/lib"); got != second {
		t.Fatalf("recorded %s, want %s", got, second)
	}
	worktree := func(t *testing.T) string {
		wt := filepath.Join(t.TempDir(), "wt")
		git(t, root, "worktree", "add", "-q", "--detach", wt)
		return wt
	}
	const update = "git -c protocol.file.allow=always submodule update --init -q"
	t.Run("at the recorded commit", func(t *testing.T) {
		if res := run(t, request(t, worktree(t), "", update)); !res.Succeeded() {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("at another commit", func(t *testing.T) {
		res := run(t, request(t, worktree(t), "", update+" && git -C vendor/lib checkout -q "+first))
		if res.Outcome != Changed || !changedHas(res, "modified (the commit of submodule) vendor/lib") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("stale before", func(t *testing.T) {
		// A temporary checkout keeps a submodule an earlier setup checked
		// out. A setup that puts it at the recorded commit succeeds; one
		// that leaves it elsewhere fails, though it did not move it:
		// checks must not run on another commit than the one recorded.
		wt := worktree(t)
		if res := run(t, request(t, wt, "", update)); !res.Succeeded() {
			t.Fatalf("result = %+v", res)
		}
		git(t, filepath.Join(wt, "vendor", "lib"), "checkout", "-q", first)
		if res := run(t, request(t, wt, "", "true")); res.Outcome != Changed || !changedHas(res, "modified (the commit of submodule) vendor/lib") {
			t.Fatalf("result = %+v", res)
		}
		if res := run(t, request(t, wt, "", update)); !res.Succeeded() {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("removed", func(t *testing.T) {
		// Without its directory a commit would drop the submodule's entry.
		for _, initialised := range []bool{false, true} {
			wt := worktree(t)
			cmd := "rm -rf vendor/lib"
			if initialised {
				cmd = update + " && " + cmd
			}
			res := run(t, request(t, wt, "", cmd))
			if res.Outcome != Changed || !changedHas(res, "deleted (the submodule entry) vendor/lib") {
				t.Fatalf("initialised %v: result = %+v", initialised, res)
			}
		}
	})
	t.Run("not initialised", func(t *testing.T) {
		if res := run(t, request(t, worktree(t), "", "true")); !res.Succeeded() {
			t.Fatalf("result = %+v", res)
		}
	})
}

// Every comparison is made against HEAD, so a setup that commits what it
// made would pass them all: HEAD must stand, and a repeated setup is
// refused on a checkout whose HEAD is not its base commit.
func TestHeadMustStand(t *testing.T) {
	ctx := context.Background()
	lib, _, _ := library(t)
	root := repo(t)
	commit := git(t, root, "rev-parse", "HEAD")
	manifest := filepath.Join(t.TempDir(), "run.base.json")
	const identity = "git -c user.email=s@example.com -c user.name=s "
	r := request(t, root, "", "git clone -q "+lib+" vendor && git add vendor 2>/dev/null && "+identity+"commit -q -m vendored")
	st, err := Begin(ctx, r.Checkout, nil, commit, manifest)
	if err != nil {
		t.Fatal(err)
	}
	res := Run(ctx, r, st)
	if res.Outcome != Changed || !changedHas(res, "modified (HEAD, which was "+commit[:12]) {
		t.Fatalf("result = %+v", res)
	}
	if git(t, root, "rev-parse", "HEAD") == commit {
		t.Fatal("the setup did not commit")
	}
	again, err := Begin(ctx, r.Checkout, &st.Base, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !again.IsRefused() || !strings.Contains(again.Refusal(root), "HEAD") {
		t.Fatalf("start = %+v", again)
	}
	// Put back, the setup runs again.
	git(t, root, "reset", "-q", "--hard", commit)
	os.RemoveAll(filepath.Join(root, "vendor"))
	ok := request(t, root, "", "mkdir -p deps && echo x > deps/ran")
	back, err := Begin(ctx, ok.Checkout, &st.Base, "", "")
	if err != nil || back.IsRefused() {
		t.Fatalf("start = %+v, %v", back, err)
	}
	if res := Run(ctx, ok, back); !res.Succeeded() {
		t.Fatalf("result = %+v", res)
	}

	// A commit of an ordinary change, with the files left as they were.
	t.Run("empty commit", func(t *testing.T) {
		root := repo(t)
		res := run(t, request(t, root, "", identity+"commit -q --allow-empty -m nothing"))
		if res.Outcome != Changed || !changedHas(res, "(HEAD, which was ") {
			t.Fatalf("result = %+v", res)
		}
	})
}
