//go:build unix

package cli_test

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// The completion probe through the binary.

// publishWF is a workflow whose task publish counts its runs in ext/count,
// optionally leaves the marker its probe looks for, and then hangs, so that
// the orchestrator can be killed while it runs. announce waits for ext/go.
func publishWF(ext string, marker bool, opts, probe string) string {
	return publishWFIn(ext, marker, opts, probe, false)
}

// guarded gives build a write rule (and so a run commit), which needs git.
func publishWFIn(ext string, marker bool, opts, probe string, guarded bool) string {
	writes := ""
	if guarded {
		writes = `, writes: ["b.txt"]`
	}
	mark := ""
	if marker {
		mark = `touch "$GOGOL_ARTIFACT_DIR/published"; `
	}
	return `version: v1
name: release
tasks:
  - {id: build, executor: shell, command: "printf 'b\n' > b.txt"` + writes + `}
  - id: publish
    executor: shell
    depends_on: [build]
    ` + opts + `
    command: 'echo ran >> ` + ext + `/count; ` + mark + `echo $$ > ` + ext + `/pid; touch ` + ext + `/started; exec sleep 60'
    done_if: ` + probe + `
  - id: announce
    executor: shell
    depends_on: [publish]
    command: "while [ ! -f ` + ext + `/go ]; do sleep 0.1; done; echo announced"
`
}

const markerProbe = `{command: 'echo probe-out; echo probe-err >&2; test -f "$GOGOL_ARTIFACT_DIR/published"'}`

// killedRun starts the workflow, waits until publish runs and kills the
// orchestrator with SIGKILL; publish's process group is left behind.
func killedRun(t *testing.T, dir, state, ext string, args ...string) string {
	t.Helper()
	cmd := command(t, binary, append([]string{"run"}, append(args, "--state-dir", state)...)...)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(ext, "pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		_ = cmd.Process.Kill()
	})
	id := ""
	sc := bufio.NewScanner(stdout)
	for id == "" && sc.Scan() {
		if m := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(sc.Text()); m != nil {
			id = m[1]
		}
	}
	if id == "" {
		t.Fatal("no run id")
	}
	waitFile(t, filepath.Join(ext, "started"))
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return id
}

func realDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if r, err := filepath.EvalSymlinks(d); err == nil {
		d = r
	}
	return d
}

// A killed orchestrator, a probe that finds the effect: publish ran once
// and is adopted, the line about it is printed before its dependent runs,
// status, logs and verify name the adoption.
func TestDoneIfAdoptedEndToEnd(t *testing.T) {
	t.Parallel()
	isolateGit(t)
	setenv(t, "HOME", t.TempDir())
	dir, state, ext := realDir(t), realDir(t), realDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "ci"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ci", "wf.yaml"), []byte(publishWFIn(ext, true, "", markerProbe, true)), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	opCommit(t, dir, "init")
	id := killedRun(t, dir, state, ext, "ci/wf.yaml", "--worktree")

	cmd := command(t, binary, "resume", id, "--kill-orphans", "--state-dir", state)
	cmd.Dir = dir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// announce blocks until ext/go exists: the line about the adoption
	// must be there before, not when the resume ends.
	var late atomic.Bool
	release := func() { _ = os.WriteFile(filepath.Join(ext, "go"), nil, 0o644) }
	timer := time.AfterFunc(30*time.Second, func() { late.Store(true); release() })
	defer timer.Stop()
	var out strings.Builder
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		out.WriteString(sc.Text() + "\n")
		if strings.Contains(sc.Text(), "Task publish adopted: its done_if probe passed (attempt 1); it does not run again") {
			release()
		}
	}
	if err := cmd.Wait(); err != nil || late.Load() {
		t.Fatalf("resume: %v (line missing: %t)\n%s", err, late.Load(), out.String())
	}
	if strings.Contains(out.String(), "Operator decision required") {
		t.Errorf("a decision is asked for after an adoption:\n%s", out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(ext, "count")); string(b) != "ran\n" {
		t.Errorf("publish ran: %q", b)
	}

	st := statusText(t, dir, state, id)
	line := ""
	for _, l := range strings.Split(st, "\n") {
		if strings.HasPrefix(l, "publish") {
			line = l
		}
	}
	if !strings.Contains(line, "succeeded") || !strings.Contains(line, "adopted: done_if passed (attempt 1)") || strings.Contains(line, "verified at") {
		t.Errorf("status line %q in:\n%s", line, st)
	}
	logs, errOut, code := gogol(t, dir, "logs", id, "publish", "--state-dir", state)
	if code != 0 || !strings.Contains(logs, "==> done_if probe of attempt 1: done: echo probe-out") ||
		!strings.Contains(logs, "\nprobe-out\n") || !strings.Contains(logs, "\nprobe-err\n") {
		t.Errorf("logs: %d %s\n%s", code, errOut, logs)
	}
	if one, _, _ := gogol(t, dir, "logs", id, "publish", "--attempt", "1", "--state-dir", state); one != logs {
		t.Errorf("logs --attempt 1 differ:\n%s\n---\n%s", one, logs)
	}
	if bl, _, _ := gogol(t, dir, "logs", id, "build", "--state-dir", state); strings.Contains(bl, "done_if") {
		t.Errorf("logs of a task without a probe:\n%s", bl)
	}
	v, errOut, code := gogol(t, dir, "verify", id, "--state-dir", state)
	if code != 0 || !strings.Contains(v, "verify: verified") || !strings.Contains(v, "adopted by its done_if probe (attempt 1)") ||
		!strings.Contains(v, "probe not re-run") {
		t.Errorf("verify: %d %s\n%s", code, errOut, v)
	}
}

// A probe that does not say "done" leaves the task to the operator, with
// what it answered next to the task in status and in the resume's message.
func TestDoneIfWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, probe, status, resume, line string
	}{
		{"not done", `{command: "exit 1"}`, "done_if: not done", "publish (done_if: not done)", "Task publish: done_if probe answered not done (attempt 1)"},
		{"exit 127", `{command: "no-such-program-here"}`, "done_if: no answer (exit 127)", "publish (done_if: no answer: exit 127)", "Task publish: done_if probe gave no answer (exit 127)"},
		{"timeout", `{command: "sleep 30", timeout: 1s}`, "done_if: no answer (timed out)", "publish (done_if: no answer: timed out)", "Task publish: done_if probe gave no answer (timed out)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, ext := realDir(t), realDir(t)
			state := filepath.Join(dir, "state")
			// retry_safe on the two that gave no answer: no answer grants
			// no retry.
			opts := "retry_safe: true\n    max_attempts: 2"
			if tc.name == "not done" {
				opts = ""
			}
			wf := writeWF(t, dir, publishWF(ext, false, opts, tc.probe))
			id := killedRun(t, dir, state, ext, wf)
			out, errOut, code := gogol(t, dir, "resume", id, "--kill-orphans", "--state-dir", state)
			if code != 1 || !strings.Contains(out, "Operator decision required for interrupted task(s): "+tc.resume) || !strings.Contains(out, tc.line) {
				t.Fatalf("resume: %d %s\n%s", code, errOut, out)
			}
			if !strings.Contains(out, "gogol resume "+id+" --retry <task>") {
				t.Errorf("resume does not say how to decide:\n%s", out)
			}
			if st := statusLine(t, dir, state, id, "publish"); !strings.Contains(st, "interrupted") || !strings.Contains(st, tc.status) ||
				!strings.Contains(st, "operator decision required") {
				t.Errorf("status line: %q", st)
			}
			publish := readJSONStatus(t, dir, state, id).Tasks[1]
			result := "undetermined"
			if tc.name == "not done" {
				result = "not_done"
			}
			if publish.ID != "publish" || publish.State != "interrupted" || publish.Adopted ||
				publish.Probe == nil || publish.Probe.Attempt != 1 || publish.Probe.Result != result || publish.Probe.Reason == "" {
				t.Fatalf("interrupted JSON task: %+v, probe: %+v", publish, publish.Probe)
			}
			if publish.Decision == nil || !slices.Equal(publish.Decision.Actions, []string{"retry", "fail"}) {
				t.Fatalf("interrupted JSON decision: %+v", publish.Decision)
			}
			if b, _ := os.ReadFile(filepath.Join(ext, "count")); string(b) != "ran\n" {
				t.Errorf("publish ran: %q", b)
			}
			// The operator's decision outranks the probe: no probe, one
			// more run.
			_ = os.WriteFile(filepath.Join(ext, "go"), nil, 0o644)
			cmd := command(t, binary, "resume", id, "--retry", "publish", "--state-dir", state)
			cmd.Dir = dir
			var buf strings.Builder
			cmd.Stdout = &buf
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				if b, _ := os.ReadFile(filepath.Join(ext, "count")); string(b) == "ran\nran\n" {
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatalf("publish did not run again:\n%s", buf.String())
				}
				time.Sleep(50 * time.Millisecond)
			}
			_ = cmd.Process.Signal(syscall.SIGINT)
			_ = cmd.Wait()
			if strings.Contains(buf.String(), "done_if probe") {
				t.Errorf("a probe ran after --retry:\n%s", buf.String())
			}
		})
	}
}

// validate names the task and both fields; run creates no run.
func TestDoneIfValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `version: v1
name: bad
tasks:
  - id: publish
    executor: shell
    command: "true"
    done_if: {command: "true"}
    checks:
      - {name: c, command: "true"}
`)
	for _, cmd := range []string{"validate", "run"} {
		args := []string{cmd, wf}
		if cmd == "run" {
			args = append(args, "--state-dir", state)
		}
		out, errOut, code := gogol(t, dir, args...)
		all := out + errOut
		if code != 2 || !strings.Contains(all, "publish") || !strings.Contains(all, "done_if") || !strings.Contains(all, "checks") {
			t.Errorf("%s: %d\n%s", cmd, code, all)
		}
	}
	if out, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(out, "bad") {
		t.Errorf("a run was created:\n%s", out)
	}
}

// brittle is a store that stops accepting transitions on demand.
type brittle struct {
	engine.Store
	dead atomic.Bool
}

func (b *brittle) Transition(ctx context.Context, t runmodel.Transition) (int64, error) {
	if b.dead.Load() {
		return 0, errors.New("injected storage failure")
	}
	return b.Store.Transition(ctx, t)
}

// RecordJudgement fails too: a dead store judges nothing.
func (b *brittle) RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error {
	if b.dead.Load() {
		return errors.New("injected storage failure")
	}
	return b.Store.RecordJudgement(ctx, runID, taskID, n, record, detail, at)
}

// scripted is a shell executor for a state made by the engine in the test:
// the probe answers with status, writing its output; a task's command
// reports a process when started is set, and kills the store when it runs.
type scripted struct {
	store   *brittle
	status  int
	started bool
}

func (s scripted) Execute(_ context.Context, req executor.Request) (executor.Result, error) {
	now := time.Now()
	res := executor.Result{Outcome: executor.OutcomeSucceeded, StartedAt: now, FinishedAt: now}
	if req.Config[workflow.ConfigCommand] == "probe" {
		_ = os.MkdirAll(filepath.Dir(req.StdoutPath), 0o700)
		_ = os.WriteFile(req.StdoutPath, []byte("the receipt is there\n"), 0o600)
		_ = os.WriteFile(req.StderrPath, nil, 0o600)
		res.ExitCode = &s.status
		if s.status != 0 {
			res.Outcome = executor.OutcomeFailed
		}
		return res, nil
	}
	if s.started {
		if err := req.Started(executor.Process{PGID: 1}); err != nil {
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: err.Error(), StartedAt: now, FinishedAt: now}, nil
		}
	}
	s.store.dead.Store(true)
	return res, nil
}

// Adopted from attempt 1 while attempt 2 was created and never started:
// status names attempt 1, logs show attempt 2 and then the probe of
// attempt 1, and --attempt 1 shows the probe with its attempt.
func TestDoneIfAdoptedFromEarlierAttempt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	w, err := workflowfile.Parse(strings.NewReader(`version: v1
name: t
tasks:
  - {id: publish, executor: shell, command: x, retry_safe: true, max_attempts: 2, done_if: {command: probe}}
`))
	if err != nil {
		t.Fatal(err)
	}
	st := &brittle{Store: db}
	eng := func(s scripted) *engine.Engine {
		s.store = st
		e := engine.New(st, engine.Executors{ByType: map[string]engine.Executor{workflow.ExecutorShell: s}, Checks: s}, state, nil, local.Collaborators(forge.NewRegistry()))
		return e
	}
	id := engine.NewRunID(time.Now())
	// Attempt 1 starts and the orchestrator dies.
	if _, err := eng(scripted{started: true}).Run(context.Background(), id, w, dir); err == nil {
		t.Fatal("expected orchestration error")
	}
	st.dead.Store(false)
	// The probe says not done; attempt 2 is created and the orchestrator
	// dies before its process is recorded.
	if _, err := eng(scripted{status: 1}).Resume(context.Background(), id, engine.Decisions{}); err == nil {
		t.Fatal("expected orchestration error")
	}
	st.dead.Store(false)
	// The effect is there now.
	res, err := eng(scripted{}).Resume(context.Background(), id, engine.Decisions{})
	if err != nil || res.Status != runmodel.RunSucceeded {
		t.Fatalf("resume: %+v %v", res, err)
	}
	db.Close()

	if l := statusLine(t, dir, state, id, "publish"); !strings.Contains(l, "succeeded") || !strings.Contains(l, "adopted: done_if passed (attempt 1)") {
		t.Errorf("status line: %q", l)
	}
	publish := readJSONStatus(t, dir, state, id).Tasks[0]
	if publish.State != "succeeded" || !publish.Adopted || publish.Probe == nil || publish.Probe.Attempt != 1 ||
		publish.Probe.Result != "done" || publish.LastAttempt == nil || publish.LastAttempt.Number != 2 {
		t.Fatalf("adopted JSON task: %+v, probe: %+v, last attempt: %+v", publish, publish.Probe, publish.LastAttempt)
	}
	logs, errOut, code := gogol(t, dir, "logs", id, "publish", "--state-dir", state)
	if code != 0 || !strings.Contains(logs, "/publish attempt 2: infra_error") ||
		!strings.Contains(logs, "==> done_if probe of attempt 1: done: probe <==\nthe receipt is there\n") {
		t.Errorf("logs: %d %s\n%s", code, errOut, logs)
	}
	one, _, code := gogol(t, dir, "logs", id, "publish", "--attempt", "1", "--state-dir", state)
	if code != 0 || !strings.Contains(one, "/publish attempt 1: unknown") || !strings.Contains(one, "==> done_if probe of attempt 1: done: probe <==\nthe receipt is there\n") {
		t.Errorf("logs --attempt 1: %d\n%s", code, one)
	}
	two, _, _ := gogol(t, dir, "logs", id, "publish", "--attempt", "2", "--state-dir", state)
	if strings.Contains(two, "done_if") {
		t.Errorf("logs --attempt 2 show a probe it does not have:\n%s", two)
	}
}

// A resume is killed while its probe runs and before the probe's result is
// stored. The next resume's probe has files of its own, with only its own
// output, and the first probe's output is left as it was. (A probe's output
// reaches its log through gogol, so a probe that goes on after gogol was
// killed can no longer write there.)
func TestDoneIfProbeOutlivesKilledResume(t *testing.T) {
	t.Parallel()
	dir, ext := realDir(t), realDir(t)
	state := filepath.Join(dir, "state")
	probe := `{command: 'echo $$; if [ -f ` + ext + `/second ]; then exit 1; fi; trap "" TERM; touch ` + ext + `/probing; while :; do echo tick; sleep 0.1; done'}`
	wf := writeWF(t, dir, publishWF(ext, false, "", probe))
	id := killedRun(t, dir, state, ext, wf)

	first := command(t, binary, "resume", id, "--kill-orphans", "--state-dir", state)
	first.Dir = dir
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	logsOf := func() []string {
		m, _ := filepath.Glob(filepath.Join(state, "runs", id, "logs", "publish.1.done-if.*.stdout.log"))
		return m
	}
	// The probe's output reaches its file through gogol: kill gogol only
	// once a tick is there, or the file may hold no tick to keep.
	waitFile(t, filepath.Join(ext, "probing"))
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if m := logsOf(); len(m) == 1 {
			if b, _ := os.ReadFile(m[0]); strings.Contains(string(b), "tick") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the first probe's output: %v", logsOf())
		}
	}
	_ = first.Process.Kill()
	_ = first.Wait()
	if m := logsOf(); len(m) != 1 {
		t.Fatalf("probe logs after the killed resume: %v", m)
	}
	running := logsOf()[0]
	t.Cleanup(func() {
		if b, err := os.ReadFile(running); err == nil {
			if pid, err := strconv.Atoi(strings.SplitN(string(b), "\n", 2)[0]); err == nil {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})

	if err := os.WriteFile(filepath.Join(ext, "second"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "Task publish: done_if probe answered not done (attempt 1)") {
		t.Fatalf("second resume: %d %s\n%s", code, errOut, out)
	}
	all := logsOf()
	if len(all) != 2 {
		t.Fatalf("probe logs: %v", all)
	}
	for _, p := range all {
		b, _ := os.ReadFile(p)
		if p == running {
			if !strings.Contains(string(b), "tick") {
				t.Errorf("the first probe's file lost its output: %q", b)
			}
			continue
		}
		if strings.Contains(string(b), "tick") || strings.Count(string(b), "\n") != 1 {
			t.Errorf("the second probe's file holds another probe's output: %q", b)
		}
	}
}
