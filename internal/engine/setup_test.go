package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/setup"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// The setup of a run's worktree (execution.setup), on real git and a real
// shell.

// setupFiles is a repository whose deps/ is ignored.
var setupFiles = map[string]string{".gitignore": "deps/\n", "package-lock.json": "{}\n", "a.txt": "a\n"}

// setupScript writes the script a test's setup runs and returns the setup's
// command: the script lies outside every checkout, so a test can change it
// between a run and its resume, as an operator fixes a cause.
func setupScript(t *testing.T, body string) (command, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "setup.sh")
	rewrite(t, path, body)
	return "sh " + path, path
}

func rewrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// setupWF is a workflow with a setup and the given tasks.
func setupWF(t *testing.T, execution, tasks string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution:\n  max_parallel: 4\n" + execution + "tasks:\n" + tasks))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (e *env) setups(t *testing.T, id string) []engine.SetupRecord {
	t.Helper()
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return engine.Setups(evs)
}

// needsDeps is a shell task that passes only where the setup ran.
const needsDeps = "  - {id: build, executor: shell, command: \"test -f deps/ready && echo built\"}\n"

// "Setup succeeds": the setup finishes in the worktree before
// the first task starts, and is journaled with its identity and base.
func TestSetupBeforeFirstTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	wf := setupWF(t, "  setup: {command: \"mkdir -p deps && touch deps/ready && echo prepared\"}\n", needsDeps)
	res, err := e.verifyEngine(nil).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunSucceeded || res.Setup != nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	types := e.eventTypes(t, w.id)
	started, finished, running := indexOf(types, ":setup.started"), indexOf(types, ":setup.finished"), indexOf(types, "build:task.running")
	if started < 0 || !(started < finished && finished < running) {
		t.Fatalf("events = %v", types)
	}
	recs := e.setups(t, w.id)
	if len(recs) != 1 {
		t.Fatalf("setups = %+v", recs)
	}
	r := recs[0]
	if !r.OK() || r.For != workflow.SetupForRun || r.LaneTask != "" || r.BaseTree == "" || r.Tree != r.BaseTree ||
		r.BaseCommit != w.wt.BaseCommit || r.ExitCode == nil || *r.ExitCode != 0 || r.PGID == 0 {
		t.Fatalf("setup = %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(e.stateDir, r.Stdout)); string(b) != "prepared\n" {
		t.Fatalf("stdout log %s = %q", r.Stdout, b)
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, r.Manifest)); err != nil {
		t.Fatalf("base manifest: %v", err)
	}
	// What the setup made is in no run commit.
	if out := gitOut(t, w.wt.Root, "ls-files"); strings.Contains(out, "deps") {
		t.Fatalf("tracked files = %s", out)
	}
}

// "Setup fails", "Setup is not a task" and
// "Logs of a failed setup".
func TestSetupFailsRun(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, setup string
		result      engine.SetupOutcome
		words       []string
		changed     []string
	}{
		{"exit 1", "{command: \"echo no network >&2; echo x >> ../ran; exit 1\"}", setup.Failed, []string{"status 1"}, nil},
		{"timeout", "{command: \"sleep 60\", timeout: 1s}", setup.Timeout, []string{"timeout of 1s"}, nil},
		{"changed checkout", "{command: \"echo '{\\\"v\\\":2}' > package-lock.json\"}", setup.Changed, []string{"package-lock.json"}, []string{"package-lock.json"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			w := newWTRun(t, e, setupFiles)
			wf := setupWF(t, "  setup: "+c.setup+"\n", needsDeps+"  - {id: after, executor: shell, command: \"true\", depends_on: [build]}\n")
			res, err := e.verifyEngine(nil).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
			if err != nil || res.Status != runmodel.RunFailed {
				t.Fatalf("res = %+v, %v", res, err)
			}
			f := res.Setup
			if f == nil || f.Result != c.result || f.For != workflow.SetupForRun || f.Worktree != w.wt.Root {
				t.Fatalf("setup failure = %+v", f)
			}
			for _, word := range c.words {
				if !strings.Contains(f.Error, word) {
					t.Errorf("error %q does not hold %q", f.Error, word)
				}
			}
			for _, p := range []string{f.Stdout, f.Stderr} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("log: %v", err)
				}
			}
			e.wantStates(w.id, map[string]runmodel.TaskState{"build": runmodel.Pending, "after": runmodel.Pending})
			if e.runStatus(w.id) != runmodel.RunFailed {
				t.Fatalf("run status = %s", e.runStatus(w.id))
			}
			recs := e.setups(t, w.id)
			if len(recs) != 1 || recs[0].OK() || !recs[0].Finished || recs[0].Result != c.result || !slices.Equal(recs[0].Changed, c.changed) {
				t.Fatalf("setups = %+v", recs)
			}
			if p := e.payload(t, w.id, "", "setup.finished"); p["error_class"] != "setup_failed" {
				t.Fatalf("setup.finished = %v", p)
			}
			// Not retried on its own: it ran once.
			if c.name == "exit 1" {
				if b, _ := os.ReadFile(filepath.Join(filepath.Dir(w.wt.Root), "ran")); string(b) != "x\n" {
					t.Fatalf("the setup ran %q", b)
				}
			}
			// The worktree and its branch remain.
			if _, err := os.Stat(w.wt.Root); err != nil {
				t.Fatal(err)
			}
			if w.head(t) != w.wt.BaseCommit {
				t.Fatal("the run's branch moved")
			}
		})
	}
}

// "Run without a worktree": the setup does not run in the
// operator's own checkout.
func TestSetupNotWithoutWorktree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := plainRepo(t, setupFiles)
	wf := setupWF(t, "  setup: {command: \"mkdir -p deps && touch deps/ready\"}\n",
		"  - {id: build, executor: shell, command: \"test ! -e deps\"}\n")
	id := engine.NewRunID(time.Now())
	res, err := e.verifyEngine(nil).Run(context.Background(), id, wf, dir)
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if recs := e.setups(t, id); len(recs) != 0 {
		t.Fatalf("setups = %+v", recs)
	}
}

// "Resume after a failed setup" and "Resume after a prepared
// start".
func TestResumeRepeatsFailedSetup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	command, script := setupScript(t, "echo run >> \"$GOGOL_REPO_DIR/../count\"\nexit 1\n")
	count := filepath.Join(filepath.Dir(w.top), "count")
	t.Cleanup(func() { os.Remove(count) })
	marker := filepath.Join(filepath.Dir(w.top), "count2")
	wf := setupWF(t, "  setup: {command: \""+command+"\"}\n",
		needsDeps+"  - {id: flaky, executor: shell, command: \"test -f "+marker+"\", depends_on: [build]}\n")
	eng := e.verifyEngine(nil)
	res, err := eng.RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunFailed || res.Setup == nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	// Still broken: the resume runs it again and fails again.
	res, err = e.resume(t, nil, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed || res.Setup == nil || res.Setup.Result != setup.Failed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	// The cause fixed, a plain resume runs the setup and then the tasks.
	rewrite(t, script, "echo run >> \"$GOGOL_REPO_DIR/../count\"\nmkdir -p deps && touch deps/ready\n")
	res, err = e.resume(t, nil, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed || res.Setup != nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"build": runmodel.Succeeded, "flaky": runmodel.Failed})
	recs := e.setups(t, w.id)
	if len(recs) != 3 || recs[0].OK() || recs[1].OK() || !recs[2].OK() {
		t.Fatalf("setups = %+v", recs)
	}
	// Every setup of the worktree repeats the base of the first, and each
	// has logs of its own.
	if recs[1].BaseTree != recs[0].BaseTree || recs[2].BaseTree != recs[0].BaseTree || recs[2].Manifest != recs[0].Manifest ||
		recs[0].Stdout == recs[1].Stdout || recs[1].Stdout == recs[2].Stdout {
		t.Fatalf("setups = %+v", recs)
	}
	// A resume after a prepared start does not run it again.
	rewrite(t, marker, "")
	t.Cleanup(func() { os.Remove(marker) })
	res, err = e.resume(t, nil, w.id, engine.Decisions{Retry: []string{"flaky"}})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if b, _ := os.ReadFile(count); string(b) != "run\nrun\nrun\n" {
		t.Fatalf("the setup ran %q", b)
	}
	if recs := e.setups(t, w.id); len(recs) != 3 {
		t.Fatalf("setups = %+v", recs)
	}
}

// "Resume after a setup that changed a tracked file" and
// "Restored checkout".
func TestResumeRefusesChangedWorktree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	command, script := setupScript(t, "echo '{\"v\":2}' > package-lock.json\n")
	wf := setupWF(t, "  setup: {command: \""+command+"\"}\n", needsDeps)
	res, err := e.verifyEngine(nil).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunFailed || res.Setup == nil || res.Setup.Result != setup.Changed {
		t.Fatalf("res = %+v, %v", res, err)
	}
	// The command is fixed, but the worktree is not restored: refused,
	// without running the command.
	rewrite(t, script, "mkdir -p deps && touch deps/ready\n")
	res, err = e.resume(t, nil, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunFailed || res.Setup == nil || res.Setup.Result != setup.Refused {
		t.Fatalf("res = %+v, %v", res, err)
	}
	for _, word := range []string{"package-lock.json", w.wt.BaseCommit[:12], "checkout " + w.wt.BaseCommit + " -- package-lock.json"} {
		if !strings.Contains(res.Setup.Error, word) {
			t.Errorf("error %q does not hold %q", res.Setup.Error, word)
		}
	}
	if res.Setup.Stdout != "" {
		t.Errorf("a refused setup names logs: %+v", res.Setup)
	}
	if _, err := os.Stat(filepath.Join(w.wt.Root, "deps")); err == nil {
		t.Fatal("the refused setup ran")
	}
	e.wantStates(w.id, map[string]runmodel.TaskState{"build": runmodel.Pending})
	recs := e.setups(t, w.id)
	if len(recs) != 2 || recs[1].Result != setup.Refused || !slices.Equal(recs[1].Refused, []string{"package-lock.json"}) || recs[1].BaseTree != recs[0].BaseTree {
		t.Fatalf("setups = %+v", recs)
	}
	// Restored to the base commit, it runs.
	gitOut(t, w.wt.Root, "checkout", w.wt.BaseCommit, "--", "package-lock.json")
	res, err = e.resume(t, nil, w.id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

// A failed run whose setup succeeded still needs --retry to resume.
func TestFailedRunWithPreparedWorktreeNeedsRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := newWTRun(t, e, setupFiles)
	wf := setupWF(t, "  setup: {command: \"mkdir -p deps\"}\n", "  - {id: build, executor: shell, command: \"exit 1\"}\n")
	res, err := e.verifyEngine(nil).RunIn(context.Background(), w.id, wf, w.wt.Root, &w.wt)
	if err != nil || res.Status != runmodel.RunFailed || res.Setup != nil {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if _, err := e.resume(t, nil, w.id, engine.Decisions{}); !errors.Is(err, engine.ErrBadDecision) {
		t.Fatalf("err = %v", err)
	}
}
