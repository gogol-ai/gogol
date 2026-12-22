//go:build unix

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// The setup of a run's worktree (execution.setup) through the commands.

// setupProj is a wtProject whose workflow sets a setup. The setup runs a
// script outside the repository, so a test rewrites it between a run and
// its resume, as an operator fixes a cause; ctl also holds what the script
// reports. deps/ is ignored; package-lock.json is tracked.
type setupProj struct {
	t                    *testing.T
	dir, wf, state, ctl  string
	script, count, pidAt string
}

// setupOK is a script body that prepares the checkout.
const setupOK = "mkdir -p deps && touch deps/ready && echo prepared\n"

func newSetupProj(t *testing.T, body string) *setupProj {
	t.Helper()
	ctl := t.TempDir()
	if real, err := filepath.EvalSymlinks(ctl); err == nil {
		ctl = real
	}
	p := &setupProj{t: t, ctl: ctl, script: filepath.Join(ctl, "setup.sh"),
		count: filepath.Join(ctl, "count"), pidAt: filepath.Join(ctl, "pid")}
	p.rewrite(body)
	p.dir, p.wf, p.state = wtProject(t, "execution:\n  setup:\n    command: 'sh "+p.script+"'\n")
	for name, text := range map[string]string{
		".gitignore":        "state/\nxdg/\nrunners/\nprompts/\nfake-agent\nwf.yaml\nagent.*\ndeps/\n",
		"package-lock.json": "{}\n",
	} {
		if err := os.WriteFile(filepath.Join(p.dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, p.dir, "add", "-A")
	git(t, p.dir, "commit", "-q", "-m", "deps")
	return p
}

// rewrite replaces the setup's script. Every script first counts its run
// and records its shell's pid.
func (p *setupProj) rewrite(body string) {
	p.t.Helper()
	text := fmt.Sprintf("echo \"$GOGOL_SETUP_FOR\" >> %s\necho $$ > %s\n%s", p.count, p.pidAt, body)
	if err := os.WriteFile(p.script, []byte(text), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// runs is how many times the setup's command started in the run's worktree.
func (p *setupProj) runs() int { return p.ran("run") }

// ran is how many times the setup's command started in a checkout of the
// kind ("run", "lane", "candidate").
func (p *setupProj) ran(kind string) int {
	b, _ := os.ReadFile(p.count)
	return strings.Count(string(b), kind+"\n")
}

// exec runs bin with hooks and returns its output and exit status (-1 when
// a signal ended it).
func (p *setupProj) exec(bin, hooks string, args ...string) (string, string, int) {
	p.t.Helper()
	cmd := command(p.t, bin, append(args, "--state-dir", p.state)...)
	cmd.Dir = p.dir
	cmd.Env = append(childEnv(p.t), "GOGOL_TEST_HOOK="+hooks)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		p.t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

func (p *setupProj) gogol(args ...string) (string, string, int) {
	p.t.Helper()
	return p.exec(binary, "", args...)
}

// start runs the workflow in a worktree and returns the run's id.
func (p *setupProj) start(wantCode int) (id, out string) {
	p.t.Helper()
	out, errOut, code := p.gogol("run", p.wf, "--worktree")
	if code != wantCode {
		p.t.Fatalf("run: exit %d, want %d\n%s\n%s", code, wantCode, out, errOut)
	}
	return runID(p.t, out), out
}

// killedAt starts a run with the hooked binary, which kills itself at the
// point, and returns the run's id.
func (p *setupProj) killedAt(point string) string {
	p.t.Helper()
	out, errOut, code := p.exec(hookedBinary(p.t), point+"=kill", "run", p.wf, "--worktree")
	if code != -1 {
		p.t.Fatalf("run with %s=kill: exit %d\n%s\n%s", point, code, out, errOut)
	}
	p.t.Cleanup(p.killLeftover)
	return runID(p.t, out)
}

// leftover is the pid of the setup's shell, and whether it still runs.
func (p *setupProj) leftover() (int, bool) {
	b, err := os.ReadFile(p.pidAt)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return pid, syscall.Kill(pid, 0) == nil
}

func (p *setupProj) killLeftover() {
	if pid, alive := p.leftover(); alive {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func (p *setupProj) status(id string) string {
	p.t.Helper()
	out, errOut, code := p.gogol("status", id)
	if code != 0 {
		p.t.Fatalf("status: %d\n%s\n%s", code, out, errOut)
	}
	return out
}

// setupLineOf is the Setup: line of the run's status, its duration masked.
func (p *setupProj) setupLineOf(id string) string {
	p.t.Helper()
	for _, l := range strings.Split(p.status(id), "\n") {
		if strings.HasPrefix(l, "Setup:") {
			return regexp.MustCompile(`\((\d+(\.\d+)?m?s)\)`).ReplaceAllString(l, "(DUR)")
		}
	}
	return ""
}

func (p *setupProj) setups(id string) []engine.SetupRecord {
	p.t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(p.state, "state.db"))
	if err != nil {
		p.t.Fatal(err)
	}
	defer s.Close()
	evs, err := s.Events(context.Background(), id)
	if err != nil {
		p.t.Fatal(err)
	}
	return engine.Setups(evs)
}

// taskStarted reports whether any task of the run started.
func (p *setupProj) taskStarted(id string) bool {
	return exists(filepath.Join(worktreeOf(p.state, id), "received.1"))
}

func has(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("output lacks %q:\n%s", w, text)
		}
	}
}

// A successful setup: the tasks run in the prepared worktree; status, its
// JSON and logs --setup show the setup.
func TestSetupShownWhenOK(t *testing.T) {
	t.Parallel()
	p := newSetupProj(t, setupOK)
	id, _ := p.start(0)
	wt := worktreeOf(p.state, id)
	if !exists(filepath.Join(wt, "deps", "ready")) || exists(filepath.Join(p.dir, "deps")) {
		t.Error("the setup did not run in the worktree only")
	}
	if got := p.setupLineOf(id); got != "Setup:    ok (DUR)" {
		t.Errorf("status line = %q", got)
	}

	out, errOut, code := p.gogol("status", id, "--json")
	if code != 0 {
		t.Fatalf("status --json: %d\n%s", code, errOut)
	}
	var rep struct {
		Setup *struct {
			For        string     `json:"for"`
			Result     string     `json:"result"`
			StartedAt  time.Time  `json:"started_at"`
			FinishedAt *time.Time `json:"finished_at"`
			ExitCode   *int       `json:"exit_code"`
			ErrorClass string     `json:"error_class"`
			Stdout     string     `json:"stdout"`
		} `json:"setup"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	s := rep.Setup
	if s == nil || s.For != "run" || s.Result != "ok" || s.ExitCode == nil || *s.ExitCode != 0 || s.FinishedAt == nil ||
		s.StartedAt.IsZero() || s.ErrorClass != "" || s.Stdout != filepath.Join("runs", id, "setup", "run.1.stdout.log") {
		t.Errorf("json setup = %+v\n%s", s, out)
	}

	out, errOut, code = p.gogol("logs", id, "--setup")
	if code != 0 {
		t.Fatalf("logs --setup: %d\n%s", code, errOut)
	}
	out = regexp.MustCompile(`\(\d+(\.\d+)?m?s\)`).ReplaceAllString(out, "(DUR)")
	want := "# " + id + " setup, the run's worktree: ok (DUR)\n# checkout: " + wt + "\n==> stdout <==\nprepared\n==> stderr <==\n"
	if out != want {
		t.Errorf("logs --setup =\n%s\nwant\n%s", out, want)
	}
}

// A workflow without a setup shows none, and logs --setup says so.
func TestSetupAbsent(t *testing.T) {
	t.Parallel()
	dir, wf, state := wtProject(t, "")
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	js, _, _ := gogol(t, dir, "status", id, "--json", "--state-dir", state)
	if strings.Contains(st, "Setup:") || strings.Contains(js, `"setup"`) {
		t.Errorf("a run without a setup shows one:\n%s\n%s", st, js)
	}
	if _, errOut, code := gogol(t, dir, "logs", id, "--setup", "--state-dir", state); code == 0 || !strings.Contains(errOut, "has no setup") {
		t.Errorf("logs --setup: %d %s", code, errOut)
	}
}

// A setup that fails ends the run with exit 1 before any task: the output
// names the logs and the worktree, status the reason. Fixed, a plain resume
// runs it again and the tasks after it.
func TestSetupFailureAndResume(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, line string
		wants            []string
	}{
		{"exit 1", "echo no registry >&2; exit 1\n", "Setup:    failed (exit 1)", []string{"exited with status 1"}},
		{"changed", "echo '{\"v\":2}' > package-lock.json\n", "Setup:    failed (changed: package-lock.json)", []string{"package-lock.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSetupProj(t, tc.body)
			id, out := p.start(1)
			wt := worktreeOf(p.state, id)
			has(t, out, append(tc.wants, "Setup failed before any task started (error class setup_failed)",
				filepath.Join(p.state, "runs", id, "setup", "run.1.stdout.log"),
				filepath.Join(p.state, "runs", id, "setup", "run.1.stderr.log"),
				"worktree: "+wt, "gogol resume "+id)...)
			if strings.Contains(out, "--retry") {
				t.Errorf("the output suggests --retry:\n%s", out)
			}
			if got := p.setupLineOf(id); got != tc.line {
				t.Errorf("status line = %q, want %q", got, tc.line)
			}
			if p.taskStarted(id) {
				t.Error("a task started after a failed setup")
			}
			st := p.status(id)
			has(t, st, "failed")
			for _, task := range []string{"implement", "record"} {
				if l := statusLine(t, p.dir, p.state, id, task); !strings.Contains(l, "pending") {
					t.Errorf("task line = %q", l)
				}
			}
			if tc.name == "exit 1" {
				logs, _, _ := p.gogol("logs", id, "--setup")
				has(t, logs, "failed (exit 1)", "==> stderr <==\nno registry\n")
			}

			if tc.name == "changed" {
				// The worktree is no longer as it was made: restored first.
				git(t, wt, "checkout", "HEAD", "--", "package-lock.json")
			}
			p.rewrite(setupOK)
			out, errOut, code := p.gogol("resume", id)
			if code != 0 {
				t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
			}
			if got := p.setupLineOf(id); got != "Setup:    ok (DUR)" {
				t.Errorf("status line after resume = %q", got)
			}
			if p.runs() != 2 || !exists(filepath.Join(wt, "pwd.txt")) {
				t.Errorf("setup ran %d times; tasks ran: %v", p.runs(), exists(filepath.Join(wt, "pwd.txt")))
			}
			if st := git(t, p.dir, "status", "--porcelain"); st != "" {
				t.Errorf("operator's status:\n%s", st)
			}
		})
	}
}

// A setup that rewrote a tracked file leaves a worktree that is not as it
// was made: the resume refuses to run the setup in it, naming the file and
// the base commit, and starts no task; with the file restored it runs.
func TestSetupRefusedOnChangedWorktree(t *testing.T) {
	t.Parallel()
	p := newSetupProj(t, "echo '{\"v\":2}' > package-lock.json\n")
	id, _ := p.start(1)
	wt := worktreeOf(p.state, id)
	base := git(t, p.dir, "rev-parse", "HEAD")
	p.rewrite(setupOK)

	out, errOut, code := p.gogol("resume", id)
	if code != 1 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	has(t, out, "package-lock.json", base[:7], "setup_failed")
	if p.runs() != 1 || p.taskStarted(id) {
		t.Errorf("the refused setup started (runs %d) or a task did", p.runs())
	}
	if got := p.setupLineOf(id); got != "Setup:    failed (refused, the checkout is not as made: package-lock.json)" {
		t.Errorf("status line = %q", got)
	}

	git(t, wt, "checkout", base, "--", "package-lock.json")
	out, errOut, code = p.gogol("resume", id)
	if code != 0 {
		t.Fatalf("resume after the restore: %d\n%s\n%s", code, out, errOut)
	}
	if p.runs() != 2 || !exists(filepath.Join(wt, "deps", "ready")) || !exists(filepath.Join(wt, "pwd.txt")) {
		t.Errorf("setup runs = %d", p.runs())
	}
}

// The orchestrator is killed at each point of a setup. The resume runs the
// setup again unless its end was journaled, after stopping what it left.
func TestSetupKilledThenResumed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		point string
		// before and after: how many times the command started before
		// the kill and after the resume.
		before, after int
	}{
		{"setup:started:run", 0, 1},  // journaled, the command not started
		{"setup:running:run", 1, 2},  // killed halfway through its output
		{"setup:finished:run", 1, 1}, // prepared: not run again
	} {
		t.Run(tc.point, func(t *testing.T) {
			p := newSetupProj(t, setupOK)
			hang := filepath.Join(p.ctl, "hang")
			p.rewrite("echo halfway\nif [ -f " + hang + " ]; then sleep 60; fi\n" + setupOK)
			if tc.point == "setup:running:run" {
				if err := os.WriteFile(hang, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			id := p.killedAt(tc.point)
			if p.runs() != tc.before || p.taskStarted(id) {
				t.Fatalf("before the resume: setup runs = %d, task started = %v", p.runs(), p.taskStarted(id))
			}
			pid, alive := p.leftover()
			if tc.point == "setup:running:run" && !alive {
				t.Fatal("the killed orchestrator's setup is not running")
			}
			os.Remove(hang)

			out, errOut, code := p.gogol("resume", id)
			if code != 0 {
				t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
			}
			if p.runs() != tc.after {
				t.Errorf("setup runs after the resume = %d, want %d", p.runs(), tc.after)
			}
			if tc.point == "setup:running:run" {
				if syscall.Kill(pid, 0) == nil {
					t.Error("the interrupted setup's processes were left running")
				}
				recs := p.setups(id)
				if len(recs) != 2 || recs[0].Result != "interrupted" || !recs[1].OK() {
					t.Errorf("setups = %+v", recs)
				}
			}
			wt := worktreeOf(p.state, id)
			if !exists(filepath.Join(wt, "deps", "ready")) || !exists(filepath.Join(wt, "pwd.txt")) {
				t.Error("the resumed run did not finish in a prepared worktree")
			}
			if got := p.setupLineOf(id); got != "Setup:    ok (DUR)" {
				t.Errorf("status line = %q", got)
			}
		})
	}
}

// The orchestrator is killed while its setup was writing a tracked file:
// the resume stops the setup and refuses to run it in the changed worktree.
func TestSetupKilledWhileWritingTrackedFile(t *testing.T) {
	t.Parallel()
	p := newSetupProj(t, "echo '{\"half\":' > package-lock.json\necho halfway\nsleep 60\n")
	id := p.killedAt("setup:running:run")
	pid, alive := p.leftover()
	if !alive {
		t.Fatal("the setup is not running")
	}
	p.rewrite(setupOK)

	out, errOut, code := p.gogol("resume", id)
	if code != 1 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	has(t, out, "package-lock.json", "setup_failed")
	if syscall.Kill(pid, 0) == nil {
		t.Error("the interrupted setup was left running")
	}
	if p.runs() != 1 || p.taskStarted(id) {
		t.Errorf("setup runs = %d, task started = %v", p.runs(), p.taskStarted(id))
	}
}

// A process the interrupted setup may have left, which cannot be verified
// as its own, refuses the resume with exit 2, named and not stopped.
func TestSetupUnverifiableLeftover(t *testing.T) {
	t.Parallel()
	p := newSetupProj(t, setupOK)
	id := p.killedAt("setup:started:run")

	// The journal names a live process group without a start time: the
	// record of a group whose identity cannot be checked.
	other := command(t, "/bin/sh", "-c", "exec sleep 60")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := other.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); _ = other.Wait() })
	recs := p.setups(id)
	if len(recs) != 1 || recs[0].Finished {
		t.Fatalf("setups = %+v", recs)
	}
	s, err := sqlite.Open(context.Background(), filepath.Join(p.state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.RecordSetup(context.Background(), id, "", runmodel.EventSetupProcess,
		map[string]any{"setup_id": recs[0].ID, "pgid": pgid, "start_time": "", "marker": ""}, time.Now())
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	before := p.status(id)

	out, errOut, code := p.gogol("resume", id)
	if code != 2 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	has(t, errOut, "the run setup", fmt.Sprintf("process group %d", pgid), "cannot be verified")
	if syscall.Kill(pgid, 0) != nil {
		t.Error("an unverified process was stopped")
	}
	if p.runs() != 0 || p.taskStarted(id) {
		t.Error("the setup or a task started")
	}
	if after := p.status(id); after != before {
		t.Errorf("state changed:\n%s\n---\n%s", before, after)
	}

	// Stopped by the operator, the resume goes on.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	_ = other.Wait()
	if out, errOut, code := p.gogol("resume", id); code != 0 || p.runs() != 1 {
		t.Fatalf("resume after the stop: %d, runs %d\n%s\n%s", code, p.runs(), out, errOut)
	}
}

// A run that failed in a task after its setup is resumed without running
// the setup again.
func TestSetupNotRepeatedForPreparedWorktree(t *testing.T) {
	t.Parallel()
	p := newSetupProj(t, setupOK)
	setenv(t, "FAKE_FAIL", "1")
	id, _ := p.start(1)
	if p.runs() != 1 {
		t.Fatalf("setup runs = %d", p.runs())
	}
	unsetenv(t, "FAKE_FAIL")
	out, errOut, code := p.gogol("resume", id, "--retry", "implement")
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if p.runs() != 1 {
		t.Errorf("the setup ran again: %d", p.runs())
	}
}

// newLaneSetupProj is a setupProj whose workflow has one lane task, impl,
// which overwrites a.go, and a shell task after its merge. The lane's
// check needs deps/who, which only the setup makes, in the lane and on the
// merge's candidate.
func newLaneSetupProj(t *testing.T, body string) *setupProj {
	t.Helper()
	// Built before the project replaces HOME, so that the build uses the
	// module cache that is there.
	hookedBinary(t)
	ctl := t.TempDir()
	if real, err := filepath.EvalSymlinks(ctl); err == nil {
		ctl = real
	}
	p := &setupProj{t: t, ctl: ctl, script: filepath.Join(ctl, "setup.sh"),
		count: filepath.Join(ctl, "count"), pidAt: filepath.Join(ctl, "pid")}
	p.rewrite(body)
	p.dir, _, p.state = anchorProject(t)
	p.wf = writeWF(t, p.dir, `
version: v1
name: lanes
execution:
  worktree: true
  max_parallel: 2
  setup:
    command: 'sh `+p.script+`'
tasks:
  - id: impl
    executor: agent
    runner: fake
    prompt: prompts/do.md
    writes: [a.go]
    isolation: worktree
    checks:
      - {name: prepared, command: 'grep -q . deps/who'}
  - id: after
    executor: shell
    command: 'grep -q cheated a.go && grep -q run deps/who'
    depends_on: [impl]
`)
	f, err := os.OpenFile(filepath.Join(p.dir, ".gitignore"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, "deps/")
	f.Close()
	if err := os.WriteFile(filepath.Join(p.dir, "package-lock.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, p.dir, "add", "-A")
	gitAs(t, p.dir, "commit", "-q", "-m", "deps")
	return p
}

// laneSetupBody prepares a checkout, and hangs after its first output
// while the file hang exists.
func laneSetupBody(hang string) string {
	return "echo halfway\nif [ -f " + hang + " ]; then sleep 60; fi\nmkdir -p deps && echo \"$GOGOL_SETUP_FOR\" > deps/who\n"
}

// The orchestrator is killed at each point of a lane's setup and of its
// candidate's. A lane is compared with its base and set up again unless
// its setup's end was journaled. A candidate is a new clean checkout after
// the resume, set up from the start whatever was journaled: also after its
// setup's success, so its checks never run on a checkout nothing prepared.
func TestLaneSetupKilledThenResumed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		point string
		kind  string
		// before and after: how many times the command started in a
		// checkout of the kind before the kill and after the resume.
		before, after int
	}{
		{"setup:started:lane", "lane", 0, 1},
		{"setup:running:lane", "lane", 1, 2},
		{"setup:finished:lane", "lane", 1, 1},
		{"setup:started:candidate", "candidate", 0, 1},
		{"setup:running:candidate", "candidate", 1, 2},
		{"setup:finished:candidate", "candidate", 1, 2},
	} {
		t.Run(tc.point, func(t *testing.T) {
			p := newLaneSetupProj(t, setupOK)
			hang := filepath.Join(p.ctl, "hang")
			body := laneSetupBody(hang)
			if strings.HasPrefix(tc.point, "setup:running:") {
				// Only the setup of this kind of checkout hangs.
				body = "if [ \"$GOGOL_SETUP_FOR\" != " + tc.kind + " ]; then mkdir -p deps && echo \"$GOGOL_SETUP_FOR\" > deps/who; exit 0; fi\n" + body
				if err := os.WriteFile(hang, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			p.rewrite(body)
			id := p.killedAt(tc.point)
			if p.ran(tc.kind) != tc.before {
				t.Fatalf("before the resume the %s setup ran %d times", tc.kind, p.ran(tc.kind))
			}
			pid, alive := p.leftover()
			if strings.HasPrefix(tc.point, "setup:running:") && !alive {
				t.Fatal("the killed orchestrator's setup is not running")
			}
			os.Remove(hang)

			out, errOut, code := p.gogol("resume", id)
			if code != 0 {
				t.Fatalf("resume: %d\n%s\n%s\n%s", code, out, errOut, p.status(id))
			}
			if p.ran(tc.kind) != tc.after {
				t.Errorf("the %s setup ran %d times after the resume, want %d", tc.kind, p.ran(tc.kind), tc.after)
			}
			if p.ran("run") != 1 || p.ran("lane") < 1 || p.ran("candidate") < 1 {
				t.Errorf("setups ran: run %d, lane %d, candidate %d", p.ran("run"), p.ran("lane"), p.ran("candidate"))
			}
			if strings.HasPrefix(tc.point, "setup:running:") && syscall.Kill(pid, 0) == nil {
				t.Error("the interrupted setup's processes were left running")
			}
			wt := worktreeOf(p.state, id)
			if got := git(t, wt, "show", "HEAD:a.go"); got != "cheated" {
				t.Errorf("a.go on the run's branch: %q", got)
			}
			// The candidate's last setup succeeded, in a checkout of its own.
			var cand []engine.SetupRecord
			for _, r := range p.setups(id) {
				if r.For == "candidate" {
					cand = append(cand, r)
				}
			}
			if len(cand) == 0 || !cand[len(cand)-1].OK() || cand[len(cand)-1].LaneTask != "impl" {
				t.Errorf("candidate setups = %+v", cand)
			}
			if st := git(t, p.dir, "status", "--porcelain"); st != "" {
				t.Errorf("operator's status:\n%s", st)
			}
		})
	}
}

// The orchestrator is killed while a lane's setup was writing a tracked
// file: the resume stops the setup and refuses to run it in the changed
// lane; the attempt fails with setup_failed and no agent starts.
func TestLaneSetupKilledWhileWritingTrackedFile(t *testing.T) {
	t.Parallel()
	p := newLaneSetupProj(t, setupOK)
	p.rewrite("if [ \"$GOGOL_SETUP_FOR\" != lane ]; then mkdir -p deps && echo x > deps/who; exit 0; fi\n" +
		"echo '{\"half\":' > package-lock.json\necho halfway\nsleep 60\n")
	id := p.killedAt("setup:running:lane")
	pid, alive := p.leftover()
	if !alive {
		t.Fatal("the setup is not running")
	}
	p.rewrite(setupOK)

	out, errOut, code := p.gogol("resume", id)
	if code != 1 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Error("the interrupted setup was left running")
	}
	st := p.status(id)
	has(t, st, "setup_failed", "package-lock.json", "0/1 +2 setup failed")
	if p.ran("lane") != 1 {
		t.Errorf("the lane's setup ran %d times", p.ran("lane"))
	}
	lanes, _ := filepath.Glob(filepath.Join(p.state, "worktrees", id+".lanes", "impl.*", "received.*"))
	if len(lanes) != 0 {
		t.Errorf("an agent ran in the lane: %v", lanes)
	}
}

// replaySetupProject is replayProject with examples/replay-setup.yaml: the
// replay example with a setup, whose plan check needs deps/ready, which
// only the setup makes. The setup's script lies outside the repository; it
// records the kind of each checkout it ran in to calls.
func replaySetupProject(t *testing.T) (dir, state, script, calls string, noAgent func()) {
	t.Helper()
	dir, state, noAgent = replayProject(t)
	ctl := t.TempDir()
	script, calls = filepath.Join(ctl, "setup.sh"), filepath.Join(ctl, "calls")
	if err := os.WriteFile(script, []byte("echo \"$GOGOL_SETUP_FOR\" >> "+calls+"\n"+setupOK), 0o644); err != nil {
		t.Fatal(err)
	}
	wf := fileText(t, filepath.Join(dir, "examples", "replay.yaml"))
	wf = strings.Replace(wf, "  worktree: true\n", "  worktree: true\n  setup:\n    command: 'sh "+script+"'\n", 1)
	wf = strings.Replace(wf, "command: test -s replay-demo/plan.txt", "command: test -s replay-demo/plan.txt && test -f deps/ready", 1)
	if !strings.Contains(wf, "setup:") || !strings.Contains(wf, "deps/ready") {
		t.Fatal("the replay example changed: the setup was not added")
	}
	for name, text := range map[string]string{"examples/replay-setup.yaml": wf, ".gitignore": "deps/\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "setup")
	return dir, state, script, calls, noAgent
}

// "Replay with a setup": the setup runs in the replay's
// worktree before the first task, and the comparison with the recording
// does not mention it.
func TestReplayRunsSetup(t *testing.T) {
	t.Parallel()
	dir, state, _, calls, noAgent := replaySetupProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay-setup.yaml", 0)
	if got := fileText(t, calls); got != "run\n" {
		t.Fatalf("setup calls of the recorded run: %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(cas, "workflow.json")); !strings.Contains(string(b), `"setup"`) {
		t.Errorf("the cassette's workflow lacks the setup:\n%s", b)
	}
	noAgent()
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "match the recording") {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	if got := fileText(t, calls); got != "run\nreplay\n" {
		t.Errorf("setup calls: %q", got)
	}
	id := runID(t, out)
	if !exists(filepath.Join(worktreeOf(state, id), "deps", "ready")) {
		t.Error("the replay's worktree was not prepared")
	}
	has(t, out, "Setup:    ok (")
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Replay:") && strings.Contains(strings.ToLower(l), "setup") {
			t.Errorf("the comparison mentions the setup: %s", l)
		}
	}
	js, _, _ := gogol(t, dir, "status", id, "--json", "--state-dir", state)
	has(t, js, `"setup":{"for":"replay","result":"ok"`)
}

// "Setup fails in a replay": the replayed run fails with
// setup_failed, no task starts, and it is not resumed.
func TestReplaySetupFails(t *testing.T) {
	t.Parallel()
	dir, state, script, _, noAgent := replaySetupProject(t)
	_, cas := recordAndExport(t, dir, state, "examples/replay-setup.yaml", 0)
	noAgent()
	if err := os.WriteFile(script, []byte("echo no registry >&2\nexit 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "run", "--replay", cas, "--state-dir", state)
	if code != 1 {
		t.Fatalf("replay: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	has(t, out, "Status:   failed", "Setup:    failed (exit 1)", "Setup failed before any task started (error class setup_failed)",
		filepath.Join(state, "runs", id, "setup", "replay.1.stderr.log"), "A replayed run is not resumed")
	if strings.Contains(out, "gogol resume") || strings.Contains(out, "the recording") && strings.Contains(out, "differs") {
		t.Errorf("the output offers a resume or compares:\n%s", out)
	}
	for _, task := range []string{"plan", "build", "show"} {
		if l := statusLine(t, dir, state, id, task); !strings.Contains(l, "pending") {
			t.Errorf("task line = %q", l)
		}
	}
	if _, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "replay") {
		t.Errorf("resume: %d %q", code, errOut)
	}
}

// gogol doctor reports a configured setup without running it, and warns
// when the run would work in the current directory, where none runs.
func TestDoctorSetup(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	wf := writeWF(t, dir, "version: v1\nname: d\nexecution:\n  worktree: true\n  setup: {command: 'touch "+marker+"', timeout: 2m}\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	doctorRepo(t, dir, "wf.yaml")
	out, errOut, code := gogol(t, dir, "doctor", wf, "--state-dir", t.TempDir())
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "ok", "setup", "(timeout 2m0s) will run in the run's worktree before the first task")
	reported(t, out, "ok", "setup", "doctor does not run it")
	if exists(marker) {
		t.Error("doctor ran the setup")
	}
	out, errOut, code = gogol(t, dir, "doctor", wf, "--no-worktree", "--state-dir", t.TempDir())
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	reported(t, out, "warn", "setup", "no setup runs")

	plain := writeWF(t, dir, "version: v1\nname: d\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ = gogol(t, dir, "doctor", plain, "--state-dir", t.TempDir())
	if strings.Contains(out, " setup ") {
		t.Errorf("a setup line without a setup:\n%s", out)
	}
}

// examples/setup.yaml runs as its header says: the run, verify and a
// squash landing succeed, and the setup ran in the run's worktree, in both
// lanes and on both merges.
func TestSetupExample(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	for _, p := range []string{"examples/setup.yaml", "examples/runners/fake-agent.yaml", "examples/runners/gogol-fake-agent", "examples/prompts/setup-notes.md", ".gitignore"} {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, "gogol-fake-agent") {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(dir, p), b, mode); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.com")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	setenv(t, "PATH", filepath.Join(dir, "examples", "runners")+string(os.PathListSeparator)+getenv(t, "PATH"))
	state := t.TempDir()

	out, errOut, code := gogol(t, dir, "run", "examples/setup.yaml", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	has(t, out, "Status:   succeeded", "Setup:    ok (")
	if got := fileText(t, filepath.Join(worktreeOf(state, id), "setup-demo.out")); got != "prepared for run\n" {
		t.Errorf("the run's worktree: %q", got)
	}
	got := map[string]int{}
	for _, r := range (&setupProj{t: t, state: state}).setups(id) {
		got[r.For+" "+string(r.Result)]++
	}
	if want := map[string]int{"run ok": 1, "lane ok": 2, "candidate ok": 2}; !maps.Equal(got, want) {
		t.Errorf("setups = %v, want %v", got, want)
	}
	out, errOut, code = gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "verify: verified") {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	out, errOut, code = gogol(t, dir, "land", "--squash", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "Landed run "+id) {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	if exists(filepath.Join(dir, "setup-demo.out")) {
		t.Error("a setup ran in the operator's checkout")
	}
}

// The orchestrator is killed before, while or just after a lane's setup
// runs, in a run that allows one agent run. The attempt it left started no
// agent, so it uses up neither the agent run nor an attempt: the resume
// sets the lane up, unless it is, and runs the agent.
func TestLaneSetupKilledUsesNoAgentRun(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"setup:started:lane", "setup:running:lane", "setup:finished:lane"} {
		t.Run(point, func(t *testing.T) {
			p := newLaneSetupProj(t, setupOK)
			wf := strings.Replace(fileText(t, p.wf), "  max_parallel: 2\n", "  max_parallel: 2\n  max_agent_runs: 1\n", 1)
			if err := os.WriteFile(p.wf, []byte(wf), 0o644); err != nil || !strings.Contains(wf, "max_agent_runs") {
				t.Fatal(err)
			}
			hang := filepath.Join(p.ctl, "hang")
			if err := os.WriteFile(hang, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			p.rewrite("if [ \"$GOGOL_SETUP_FOR\" != lane ]; then mkdir -p deps && echo \"$GOGOL_SETUP_FOR\" > deps/who; exit 0; fi\n" + laneSetupBody(hang))
			id := p.killedAt(point)
			os.Remove(hang)

			out, errOut, code := p.gogol("resume", id)
			if code != 0 {
				t.Fatalf("resume: %d\n%s\n%s\n%s", code, out, errOut, p.status(id))
			}
			st := p.status(id)
			has(t, st, "Status:   succeeded")
			if point != "setup:finished:lane" {
				// Killed after the setup's end, the attempt is one that
				// did not start: no agent run either, shown as any such.
				has(t, st, "1/1 +1 setup failed")
			}
			if p.ran("lane") != map[string]int{"setup:started:lane": 1, "setup:running:lane": 2, "setup:finished:lane": 1}[point] {
				t.Errorf("the lane's setup ran %d times", p.ran("lane"))
			}
			if got := git(t, worktreeOf(p.state, id), "show", "HEAD:a.go"); got != "cheated" {
				t.Errorf("a.go on the run's branch: %q", got)
			}
		})
	}
}
