//go:build unix

package shell

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/sandbox"
)

func run(t *testing.T, ctx context.Context, e *Executor, cmd string) (executor.Result, string, string) {
	t.Helper()
	return runReq(t, ctx, e, cmd, func(*executor.Request) {})
}

func runReq(t *testing.T, ctx context.Context, e *Executor, cmd string, tweak func(*executor.Request)) (executor.Result, string, string) {
	t.Helper()
	dir := t.TempDir()
	req := executor.Request{
		WorkDir: dir, Config: map[string]string{"command": cmd},
		StdoutPath: filepath.Join(dir, "logs", "out"), StderrPath: filepath.Join(dir, "logs", "err"),
	}
	tweak(&req)
	res, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	o, _ := os.ReadFile(req.StdoutPath)
	er, _ := os.ReadFile(req.StderrPath)
	return res, string(o), string(er)
}

// timeoutOnce returns a context that times out as soon as ready reports
// true, so a test's timeout strikes at a known point of the command however
// slowly the machine starts it, and a function giving the time it struck.
func timeoutOnce(t *testing.T, ready func() bool) (context.Context, func() time.Time) {
	t.Helper()
	c := &strikeCtx{Context: context.Background(), done: make(chan struct{})}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for deadline := time.Now().Add(2 * time.Minute); !ready(); time.Sleep(5 * time.Millisecond) {
			select {
			case <-stop:
				return
			default:
			}
			if time.Now().After(deadline) {
				t.Error("the command never got to the point of its timeout")
				break
			}
		}
		c.at = time.Now()
		close(c.done)
	}()
	return c, func() time.Time { <-c.done; return c.at }
}

// strikeCtx is a context whose deadline passes when done is closed.
type strikeCtx struct {
	context.Context
	done chan struct{}
	at   time.Time
}

func (c *strikeCtx) Done() <-chan struct{} { return c.done }

func (c *strikeCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// exists returns a function reporting whether path exists.
func exists(path string) func() bool {
	return func() bool {
		_, err := os.Stat(path)
		return err == nil
	}
}

func TestSuccessCapturesOutput(t *testing.T) {
	res, out, errOut := run(t, context.Background(), &Executor{}, "echo hello; echo oops >&2")
	if res.Outcome != executor.OutcomeSucceeded || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("res = %+v", res)
	}
	if out != "hello\n" || errOut != "oops\n" {
		t.Errorf("out=%q err=%q", out, errOut)
	}
	if res.StartedAt.IsZero() || res.FinishedAt.Before(res.StartedAt) {
		t.Errorf("bad timestamps: %+v", res)
	}
}

func TestNonZeroExit(t *testing.T) {
	res, _, _ := run(t, context.Background(), &Executor{}, "exit 3")
	if res.Outcome != executor.OutcomeFailed || res.ExitCode == nil || *res.ExitCode != 3 {
		t.Fatalf("res = %+v", res)
	}
}

func TestRunsInWorkDir(t *testing.T) {
	_, out, _ := run(t, context.Background(), &Executor{}, "pwd")
	if !strings.HasPrefix(strings.TrimSpace(out), "/") {
		t.Errorf("pwd = %q", out)
	}
}

func TestStartFailureIsInfraError(t *testing.T) {
	dir := t.TempDir()
	res, err := (&Executor{}).Execute(context.Background(), executor.Request{
		WorkDir: filepath.Join(dir, "missing"), Config: map[string]string{"command": "true"},
		StdoutPath: filepath.Join(dir, "o"), StderrPath: filepath.Join(dir, "e"),
	})
	if err != nil || res.Outcome != executor.OutcomeInfraError {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	ctx, _ := timeoutOnce(t, exists(pidFile))
	// The shell starts a background child, records its pid (in one step, so
	// that the file never exists without it), then waits.
	cmd := "sleep 60 & echo $! > " + pidFile + ".new; mv " + pidFile + ".new " + pidFile + "; wait"
	res, _, _ := run(t, ctx, &Executor{}, cmd)
	if res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	// run() uses its own temp dir for WorkDir, but pidFile is absolute.
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil || zombie(pid) {
			return // child is gone (a zombie, with no init to reap it, is dead too)
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d still alive after timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() { <-started; cancel() }()
	close(started)
	res, _, _ := run(t, ctx, &Executor{}, "sleep 60")
	if res.Outcome != executor.OutcomeCancelled {
		t.Fatalf("outcome = %s", res.Outcome)
	}
}

func TestOutputIsBounded(t *testing.T) {
	res, out, _ := run(t, context.Background(), &Executor{MaxLogBytes: 100},
		"i=0; while [ $i -lt 1000 ]; do echo 0123456789; i=$((i+1)); done")
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	if len(out) != 100 || !res.Truncated {
		t.Errorf("len(out)=%d truncated=%v", len(out), res.Truncated)
	}
}

func TestRunIdentityEnvironment(t *testing.T) {
	_, out, _ := runReq(t, context.Background(), &Executor{}, `echo "$GOGOL_RUN_ID/$GOGOL_TASK_ID/$GOGOL_ATTEMPT"`,
		func(r *executor.Request) { r.RunID, r.TaskID, r.Attempt = "run-1", "build", 2 })
	if strings.TrimSpace(out) != "run-1/build/2" {
		t.Errorf("env = %q", out)
	}
}

func TestIterationEnvironment(t *testing.T) {
	for _, c := range []struct {
		iteration int
		want      string
	}{{0, "1"}, {1, "1"}, {3, "3"}} {
		_, out, _ := runReq(t, context.Background(), &Executor{}, `echo "$GOGOL_ITERATION"`,
			func(r *executor.Request) { r.Iteration = c.iteration })
		if strings.TrimSpace(out) != c.want {
			t.Errorf("iteration %d: GOGOL_ITERATION = %q, want %s", c.iteration, out, c.want)
		}
	}
}

func TestStartedCallbackReportsProcessGroup(t *testing.T) {
	var got executor.Process
	called := 0
	res, _, _ := runReq(t, context.Background(), &Executor{}, "true", func(r *executor.Request) {
		r.Started = func(p executor.Process) error { got = p; called++; return nil }
	})
	if res.Outcome != executor.OutcomeSucceeded || called != 1 || got.PGID <= 1 {
		t.Fatalf("called=%d process=%+v res=%+v", called, got, res)
	}
}

func TestTermHandledWithinGrace(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	ctx, struck := timeoutOnce(t, exists(ready))
	// Short sleeps: one just being started can miss the group's SIGTERM.
	res, out, _ := runReq(t, ctx, &Executor{}, `trap 'echo got-term; exit 0' TERM; touch `+ready+`; while :; do sleep 0.1; done`,
		func(r *executor.Request) { r.KillGrace = 30 * time.Second })
	if res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	if !strings.Contains(out, "got-term") {
		t.Errorf("SIGTERM handler did not run; out=%q", out)
	}
	if d := time.Since(struck()); d > 25*time.Second {
		t.Errorf("waited for the grace period although the command exited: %v", d)
	}
}

func TestSigtermIgnoredIsKilledAfterGrace(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	ctx, struck := timeoutOnce(t, exists(ready))
	// Ignored signals are inherited, so sleep ignores SIGTERM too.
	res, _, _ := runReq(t, ctx, &Executor{}, `trap '' TERM; touch `+ready+`; sleep 60`,
		func(r *executor.Request) { r.KillGrace = 400 * time.Millisecond })
	if res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("outcome = %s", res.Outcome)
	}
	if d := time.Since(struck()); d < 400*time.Millisecond || d > 45*time.Second {
		t.Errorf("ended %v after its timeout: expected the grace (400ms), and not the command's 60s", d)
	}
}

func TestZeroGraceKillsImmediately(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, _, _ := runReq(t, ctx, &Executor{}, `trap '' TERM; sleep 60`, func(r *executor.Request) { r.KillGrace = 0 })
	if res.Outcome != executor.OutcomeTimeout || time.Since(start) > 10*time.Second {
		t.Fatalf("res=%+v elapsed=%v", res, time.Since(start))
	}
}

func TestCommandWaitsForStartedCallback(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	var existedDuringCallback bool
	res, _, _ := runReq(t, context.Background(), &Executor{}, "touch "+marker, func(r *executor.Request) {
		r.Started = func(executor.Process) error {
			_, err := os.Stat(marker)
			existedDuringCallback = err == nil
			return nil
		}
	})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if existedDuringCallback {
		t.Error("command ran before the process was recorded")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("command did not run after the callback: %v", err)
	}
}

func TestCommandNotRunIfRecordingFails(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	res, _, _ := runReq(t, context.Background(), &Executor{}, "touch "+marker, func(r *executor.Request) {
		r.Started = func(executor.Process) error { return os.ErrPermission }
	})
	if res.Outcome != executor.OutcomeInfraError || !strings.Contains(res.Error, "record process") {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("command ran although its process could not be recorded")
	}
}

func TestGateIsNotInheritedByCommand(t *testing.T) {
	// fd 3 must be closed before the user's command runs.
	_, out, _ := run(t, context.Background(), &Executor{}, `if (: <&3) 2>/dev/null; then echo open; else echo closed; fi`)
	if strings.TrimSpace(out) != "closed" {
		t.Errorf("fd 3 visible to the command: %q", out)
	}
}

func TestEnvironRestrictsEnvironment(t *testing.T) {
	t.Setenv("GOGOL_TEST_SECRET", "s3cret")
	script := `echo "secret=[$GOGOL_TEST_SECRET] kept=[$KEPT] id=[$GOGOL_TASK_ID]"`

	_, out, _ := runReq(t, context.Background(), &Executor{}, script, func(r *executor.Request) { r.TaskID = "t" })
	if !strings.Contains(out, "secret=[s3cret]") {
		t.Errorf("nil Environ must inherit the environment: %q", out)
	}

	_, out, _ = runReq(t, context.Background(), &Executor{}, script, func(r *executor.Request) {
		r.TaskID, r.Environ = "t", []string{"KEPT=yes"}
	})
	if !strings.Contains(out, "secret=[]") || !strings.Contains(out, "kept=[yes]") || !strings.Contains(out, "id=[t]") {
		t.Errorf("restricted environment: %q", out)
	}

	_, out, _ = runReq(t, context.Background(), &Executor{}, script, func(r *executor.Request) {
		r.TaskID, r.Environ = "t", []string{}
	})
	if !strings.Contains(out, "secret=[]") || !strings.Contains(out, "kept=[]") || !strings.Contains(out, "id=[t]") {
		t.Errorf("empty (clean) environment: %q", out)
	}
}

// zombie reports whether process pid has exited but not been reaped.
func zombie(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// With Request.Sandbox (only gogol verify sets it) the command
// runs under the OS sandbox: it can write its working directory, not the
// state directory.
func TestSandboxedCommand(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	state, work := filepath.Join(root, "state"), filepath.Join(root, "work")
	for _, d := range []string{state, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	req := func(cmd string) executor.Request {
		return executor.Request{WorkDir: work, Config: map[string]string{"command": cmd},
			StdoutPath: filepath.Join(root, "out.log"), StderrPath: filepath.Join(root, "err.log"),
			Sandbox: &executor.Sandbox{StateDir: state}}
	}
	res, err := (&Executor{}).Execute(context.Background(), req("echo x > "+filepath.Join(state, "db")+"; echo y > here.txt; exit 7"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != executor.OutcomeFailed || res.ExitCode == nil || *res.ExitCode != 7 {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(state, "db")); err == nil {
		t.Error("the sandboxed command wrote the state directory")
	}
	if _, err := os.Stat(filepath.Join(work, "here.txt")); err != nil {
		t.Error("the sandboxed command could not write its working directory")
	}
	// An invalid policy: the command does not run.
	bad := req("touch ran")
	bad.Sandbox.StateDir = "relative"
	res, err = (&Executor{}).Execute(context.Background(), bad)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != executor.OutcomeInfraError {
		t.Errorf("invalid policy: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(work, "ran")); err == nil {
		t.Error("the command ran with an invalid policy")
	}
}
