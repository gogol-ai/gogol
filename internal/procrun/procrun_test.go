//go:build unix

package procrun

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/sandbox"
)

func request(t *testing.T) executor.Request {
	t.Helper()
	dir := t.TempDir()
	return executor.Request{WorkDir: dir,
		StdoutPath: filepath.Join(dir, "logs", "out"), StderrPath: filepath.Join(dir, "logs", "err")}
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

func TestStdinIsDeliveredAndClosed(t *testing.T) {
	req := request(t)
	res := Run(context.Background(), req, Command{Argv: []string{"cat"}, Stdin: strings.NewReader("hello prompt")})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
	out, _ := os.ReadFile(req.StdoutPath)
	if string(out) != "hello prompt" {
		t.Errorf("out = %q", out)
	}
}

func TestUnreadLargeStdinDoesNotBlockTimeout(t *testing.T) {
	req := request(t)
	req.KillGrace = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	big := strings.NewReader(strings.Repeat("x", 4<<20)) // far beyond a pipe buffer
	start := time.Now()
	res := Run(ctx, req, Command{Argv: []string{"sleep", "60"}, Stdin: big})
	if res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("outcome = %s (%s)", res.Outcome, res.Error)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestUnreadStdinWithCleanExitSucceeds(t *testing.T) {
	req := request(t)
	big := strings.NewReader(strings.Repeat("x", 4<<20))
	res := Run(context.Background(), req, Command{Argv: []string{"true"}, Stdin: big})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
}

func TestMissingProgramIsInfraError(t *testing.T) {
	res := Run(context.Background(), request(t), Command{Argv: []string{"definitely-not-a-program-xyz"}})
	if res.Outcome != executor.OutcomeInfraError {
		t.Fatalf("res = %+v", res)
	}
}

func TestArgvIsNotShellInterpreted(t *testing.T) {
	req := request(t)
	res := Run(context.Background(), req, Command{Argv: []string{"echo", "a; echo b $HOME"}})
	out, _ := os.ReadFile(req.StdoutPath)
	if res.Outcome != executor.OutcomeSucceeded || string(out) != "a; echo b $HOME\n" {
		t.Fatalf("res=%+v out=%q", res, out)
	}
}

// A program that exits 0 but leaves a background process behind succeeds,
// whether or not that process still holds its output open, and the leftover
// process does not outlive the attempt.
func TestBackgroundLeftoversAreStopped(t *testing.T) {
	for name, script := range map[string]string{
		"holds stdout":   "sleep 30 & echo hi",
		"detached pipes": "sleep 30 >/dev/null 2>&1 & echo hi",
		"ignores TERM":   "(trap '' TERM; sleep 30) >/dev/null 2>&1 & echo hi",
	} {
		t.Run(name, func(t *testing.T) {
			req := request(t)
			req.KillGrace = 200 * time.Millisecond
			var pgid int
			req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
			start := time.Now()
			res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", script}})
			if res.Outcome != executor.OutcomeSucceeded {
				t.Fatalf("res = %+v", res)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %v", d)
			}
			if out, _ := os.ReadFile(req.StdoutPath); !strings.HasPrefix(string(out), "hi") {
				t.Errorf("stdout = %q", out)
			}
			if pgid == 0 || proc.GroupAlive(pgid) {
				t.Fatalf("process group %d still alive after the attempt", pgid)
			}
			if errOut, _ := os.ReadFile(req.StderrPath); !strings.Contains(string(errOut), "left processes running") {
				t.Errorf("stderr = %q", errOut)
			}
		})
	}
}

// A bare program name is looked up in the task's own PATH: with env that
// has no PATH, an agent CLI cannot be found and the attempt is an
// infrastructure error, as the README promises.
func TestProgramIsFoundInTaskPath(t *testing.T) {
	req := request(t)
	req.Environ = []string{}
	res := Run(context.Background(), req, Command{Argv: []string{"true"}})
	if res.Outcome != executor.OutcomeInfraError || !strings.Contains(res.Error, "no PATH") {
		t.Fatalf("empty env: res = %+v", res)
	}

	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "mytool"), []byte("#!/bin/sh\necho from-mytool\n"), 0o755)
	req = request(t)
	req.Environ = []string{"PATH=" + bin}
	res = Run(context.Background(), req, Command{Argv: []string{"mytool"}})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("task PATH: res = %+v", res)
	}
	if out, _ := os.ReadFile(req.StdoutPath); string(out) != "from-mytool\n" {
		t.Errorf("stdout = %q", out)
	}
	// Gogol's own PATH does not reach it.
	req = request(t)
	res = Run(context.Background(), req, Command{Argv: []string{"mytool"}})
	if res.Outcome != executor.OutcomeInfraError {
		t.Fatalf("gogol PATH: res = %+v", res)
	}
}

// Empty and relative PATH entries are not searched: a program in the task's
// working directory is not picked up through "." or an empty entry.
func TestRelativePathEntriesIgnored(t *testing.T) {
	for _, path := range []string{".", "", ":", "./"} {
		req := request(t)
		os.WriteFile(filepath.Join(req.WorkDir, "mytool"), []byte("#!/bin/sh\necho planted\n"), 0o755)
		req.Environ = []string{"PATH=" + path}
		if res := Run(context.Background(), req, Command{Argv: []string{"mytool"}}); res.Outcome != executor.OutcomeInfraError {
			t.Errorf("PATH=%q: res = %+v", path, res)
		}
	}
}

// Output that cannot be written (a full disk) makes the attempt an
// infrastructure error instead of a success with a silently cut log.
func TestLogWriteFailureIsInfraError(t *testing.T) {
	newLog = func(path string, limit int64) (*logWriter, error) {
		w, err := newLogWriter(path, limit)
		if err == nil {
			w.f.Close() // every write now fails
		}
		return w, err
	}
	t.Cleanup(func() { newLog = newLogWriter })
	res := Run(context.Background(), request(t), Command{Argv: []string{"echo", "hello"}})
	if res.Outcome != executor.OutcomeInfraError || !strings.Contains(res.Error, "write output log") {
		t.Fatalf("res = %+v", res)
	}
}

// On timeout, a descendant gets the rest of kill_grace to clean up even if
// the program itself exits at once on SIGTERM.
func TestDescendantsGetGraceAfterLeaderExits(t *testing.T) {
	req := request(t)
	req.KillGrace = 30 * time.Second // not waited for: the group ends before
	cleaned, ready := filepath.Join(req.WorkDir, "cleaned"), filepath.Join(req.WorkDir, "ready")
	script := `(trap 'sleep 0.5; touch ` + cleaned + `; exit 0' TERM; touch ` + ready + `; while :; do sleep 0.1; done) & sleep 60`
	ctx, _ := timeoutOnce(t, exists(ready))
	res := Run(ctx, req, Command{Argv: []string{"sh", "-c", script}})
	if res.Outcome != executor.OutcomeTimeout {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatal("descendant was killed before it could clean up")
	}
}

// An attempt runs in a session of its own: no controlling terminal, and
// its session id is its process group id.
func TestAttemptRunsInOwnSession(t *testing.T) {
	req := request(t)
	var pgid int
	req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
	out := filepath.Join(req.WorkDir, "sid")
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c",
		`if (: </dev/tty) 2>/dev/null; then echo tty; else echo notty; fi > ` + out}})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
	if b, _ := os.ReadFile(out); strings.TrimSpace(string(b)) != "notty" {
		t.Errorf("attempt has a controlling terminal: %q", b)
	}
	// While it runs, its session id equals its group id.
	req = request(t)
	sid := make(chan int, 1)
	req.Started = func(p executor.Process) error {
		go func() {
			time.Sleep(100 * time.Millisecond)
			s, _ := proc.Getsid(p.PGID)
			sid <- s
		}()
		pgid = p.PGID
		return nil
	}
	Run(context.Background(), req, Command{Argv: []string{"sleep", "0.5"}})
	if s := <-sid; s != pgid {
		t.Errorf("session id %d, group id %d", s, pgid)
	}
}

// A program that exited before the deadline keeps its exit status even if
// a process it left behind holds its output open past the deadline: the
// work is done, and a timeout would be retried.
func TestExitBeforeDeadlineIsNotTimeout(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   executor.Outcome
	}{
		{"sleep 30 & echo work-done; exit 0", executor.OutcomeSucceeded},
		{"sleep 30 & exit 3", executor.OutcomeFailed},
	} {
		req := request(t)
		req.KillGrace = 100 * time.Millisecond
		var pgid int
		req.Started = func(p executor.Process) error { pgid = p.PGID; return nil }
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		res := Run(ctx, req, Command{Argv: []string{"sh", "-c", tc.script}})
		cancel()
		if res.Outcome != tc.want {
			t.Errorf("%s: outcome %s (%s), want %s", tc.script, res.Outcome, res.Error, tc.want)
		}
		if proc.GroupAlive(pgid) {
			t.Errorf("%s: leftovers still running", tc.script)
		}
	}
}

// The attempt's processes hold its marker while they run, the program's
// descendants included, and the marker is gone once the attempt ends.
func TestMarkerHeldByAttempt(t *testing.T) {
	req := request(t)
	var p executor.Process
	started := make(chan string, 1)
	req.Started = func(pr executor.Process) error { p = pr; started <- pr.Marker; return nil }
	ready := filepath.Join(req.WorkDir, "ready")
	held := make(chan bool, 1)
	go func() {
		marker := <-started
		for i := 0; i < 500; i++ {
			if _, err := os.Stat(ready); err == nil {
				held <- proc.MarkerHeld(marker)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		held <- false
	}()
	// The leader execs into a shell whose child (a descendant) keeps running.
	res := Run(context.Background(), req, Command{Argv: []string{"sh", "-c", "(touch " + ready + "; sleep 0.5) & wait"}})
	if res.Outcome != executor.OutcomeSucceeded || p.Marker == "" {
		t.Fatalf("res = %+v, process %+v", res, p)
	}
	if !<-held {
		t.Error("marker not held while the attempt ran")
	}
	if _, err := os.Stat(p.Marker); !os.IsNotExist(err) || proc.MarkerHeld(p.Marker) {
		t.Errorf("marker left behind: %v", err)
	}
}

// The program gets exactly the environment it was given: the gate adds
// nothing (a shell would add PWD and SHLVL) and drops nothing (the macOS
// system shell drops DYLD_* variables).
func TestGateKeepsEnvironment(t *testing.T) {
	req := request(t)
	req.Environ = []string{"PATH=/usr/bin:/bin", "DYLD_LIBRARY_PATH=/opt/lib", "KEEP=1"}
	// The test binary prints its environment (TestHelperPrintEnv): a system
	// program such as /usr/bin/env would lose DYLD_* on macOS by itself.
	req.Environ = append(req.Environ, "PROCRUN_HELPER_PRINT_ENV=1")
	res := Run(context.Background(), req, Command{Argv: []string{os.Args[0], "-test.run=^TestHelperPrintEnv$"}})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
	out, _ := os.ReadFile(req.StdoutPath)
	got := map[string]bool{}
	for _, kv := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, _, _ := strings.Cut(kv, "=")
		got[k] = true
	}
	for _, k := range []string{"PATH", "DYLD_LIBRARY_PATH", "KEEP", "GOGOL_RUN_ID", "GOGOL_TASK_ID", "GOGOL_ATTEMPT", "GOGOL_ITERATION"} {
		if !got[k] {
			t.Errorf("%s missing from the program's environment:\n%s", k, out)
		}
	}
	for _, k := range []string{"PWD", "SHLVL", "OLDPWD"} {
		if got[k] {
			t.Errorf("%s added to the program's environment", k)
		}
	}
}

// Found by review: if the attempt is cancelled while its process is being
// recorded, the program never runs.
func TestCancelledWhileRecordingNeverRuns(t *testing.T) {
	req := request(t)
	ran := filepath.Join(req.WorkDir, "ran")
	ctx, cancel := context.WithCancel(context.Background())
	req.Started = func(executor.Process) error { cancel(); return nil }
	res := Run(ctx, req, Command{Argv: []string{"touch", ran}})
	if res.Outcome != executor.OutcomeCancelled {
		t.Errorf("outcome = %s, want cancelled", res.Outcome)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(ran); err == nil {
		t.Error("the program ran after the attempt was cancelled")
	}
}

// TestHelperPrintEnv is not a test: run as a task's program, it prints its
// environment.
func TestHelperPrintEnv(t *testing.T) {
	if os.Getenv("PROCRUN_HELPER_PRINT_ENV") != "1" {
		return
	}
	for _, kv := range os.Environ() {
		fmt.Println(kv)
	}
	os.Exit(0)
}

// Found by review: if gogol binary is deleted or replaced during a
// run (an upgrade), the gate must not fail every later attempt, nor start
// whatever file is now at that path before the attempt is recorded.
func TestGateBinaryGoneOrReplaced(t *testing.T) {
	oldExe, oldFile := gateExe, gateFile
	t.Cleanup(func() { gateExe, gateFile = oldExe, oldFile })
	self, err := os.Stat(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	echo, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("no echo")
	}
	for name, set := range map[string]func(){
		"deleted":  func() { gateExe, gateFile = filepath.Join(t.TempDir(), "gogol"), nil },
		"replaced": func() { gateExe, gateFile = echo, self },
	} {
		set()
		req := request(t)
		var recorded bool
		req.Started = func(executor.Process) error { recorded = true; return nil }
		res := Run(context.Background(), req, Command{Argv: []string{"echo", "ran"}})
		out, _ := os.ReadFile(req.StdoutPath)
		if res.Outcome != executor.OutcomeSucceeded || string(out) != "ran\n" || !recorded {
			t.Errorf("%s: outcome %s, output %q, recorded %v", name, res.Outcome, out, recorded)
		}
	}
}

// Found by review: the shell gate ran a script without "#!" with the
// shell, as shells do; gogol gate must too.
func TestScriptWithoutShebang(t *testing.T) {
	req := request(t)
	script := filepath.Join(t.TempDir(), "job")
	if err := os.WriteFile(script, []byte("echo from-script\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := Run(context.Background(), req, Command{Argv: []string{script}})
	out, _ := os.ReadFile(req.StdoutPath)
	if res.Outcome != executor.OutcomeSucceeded || string(out) != "from-script\n" {
		t.Errorf("outcome %s (%s), output %q", res.Outcome, res.Error, out)
	}
}

// Found by review (fifth round): gogol gate ran with the task's
// environment, so a Go runtime variable meant for the program (here a
// malformed GOMEMLIMIT) crashed the gate and the program never ran.
func TestGateIgnoresProgramEnvironment(t *testing.T) {
	req := request(t)
	req.Environ = []string{"PATH=/usr/bin:/bin", "GOMEMLIMIT=4GB"}
	res := Run(context.Background(), req, Command{Argv: []string{"env"}}) // not a Go program
	out, _ := os.ReadFile(req.StdoutPath)
	if res.Outcome != executor.OutcomeSucceeded || !strings.Contains(string(out), "GOMEMLIMIT=4GB\n") {
		t.Errorf("outcome %s (%s), output %q", res.Outcome, res.Error, out)
	}
}

func TestGatePayload(t *testing.T) {
	for _, env := range [][]string{{}, {"A=1"}, {"A=1", "B=x\ny", "C="}} {
		got, ok := parseGatePayload(gatePayload(env))
		if !ok || strings.Join(got, "|") != strings.Join(env, "|") || len(got) != len(env) {
			t.Errorf("%q: got %q, %v", env, got, ok)
		}
	}
	full := gatePayload([]string{"A=1", "B=2"})
	for _, cut := range [][]byte{nil, full[:1], full[:len(full)-1], []byte("x\n")} {
		if _, ok := parseGatePayload(cut); ok {
			t.Errorf("incomplete release %q accepted", cut)
		}
	}
}

// Found by review (fifth round): any file the kernel refused was handed to
// /bin/sh, which runs a binary line by line (dash) and could succeed.
func TestNonScriptNotRunByShell(t *testing.T) {
	req := request(t)
	bin := filepath.Join(t.TempDir(), "foreign")
	// Not a valid executable, but its second line is a command.
	if err := os.WriteFile(bin, []byte("\x7fELF\x02\x01\x01\x00\x00\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := Run(context.Background(), req, Command{Argv: []string{bin}})
	if res.Outcome == executor.OutcomeSucceeded {
		t.Errorf("a non-script file was run as a shell script: %+v", res)
	}
	for _, c := range []struct {
		head string
		want bool
	}{{"echo hi\n", true}, {"#!/nonexistent\n", false}, {"\x7fELF\x00\n", false}, {"", true}} {
		p := filepath.Join(t.TempDir(), "f")
		os.WriteFile(p, []byte(c.head), 0o644)
		if got := shellScript(p); got != c.want {
			t.Errorf("shellScript(%q) = %v", c.head, got)
		}
	}
}

// Found by review (sixth round): gogol gate passed duplicate entries
// on as they were, and most programs read the first one, so a gogol run
// inside a gogol task gave its programs the outer GOGOL_* values.
func TestEnvironmentLastEntryWins(t *testing.T) {
	req := request(t)
	req.Environ = []string{"PATH=/usr/bin:/bin", "X=first", "GOGOL_TASK_ID=outer", "X=last"}
	res := Run(context.Background(), req, Command{Argv: []string{"env"}})
	out, _ := os.ReadFile(req.StdoutPath)
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("outcome %s (%s)", res.Outcome, res.Error)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "X=first" || line == "GOGOL_TASK_ID=outer" {
			t.Errorf("an overridden entry reached the program: %q in\n%s", line, out)
		}
	}
	if !strings.Contains(string(out), "X=last\n") || !strings.Contains(string(out), "GOGOL_TASK_ID="+req.TaskID+"\n") {
		t.Errorf("output:\n%s", out)
	}
}

// Found by review (seventh round): without a notes directory of its own, a
// program saw the GOGOL_ARTIFACT_DIR of an outer gogol.
func TestNoInheritedArtifactDir(t *testing.T) {
	req := request(t)
	req.NotesDir = ""
	req.Environ = []string{"PATH=/usr/bin:/bin", "GOGOL_ARTIFACT_DIR=/outer/notes"}
	res := Run(context.Background(), req, Command{Argv: []string{"env"}})
	out, _ := os.ReadFile(req.StdoutPath)
	if res.Outcome != executor.OutcomeSucceeded || strings.Contains(string(out), "GOGOL_ARTIFACT_DIR") {
		t.Errorf("outcome %s, output:\n%s", res.Outcome, out)
	}
}

// Inputs reach the program as GOGOL_INPUT_<NAME>, and the inputs of an
// outer gogol do not.
func TestInputEnvironment(t *testing.T) {
	req := request(t)
	req.Environ = []string{"PATH=/usr/bin:/bin", "GOGOL_INPUT_OUTER=/outer/file", "GOGOL_INPUT_PLAN=/outer/plan"}
	req.Inputs = []executor.Input{
		{Name: "plan", Producer: "design", ProducerAttempt: 1, Kind: "file", Path: "/state/plan"},
		{Name: "review_notes", Producer: "review", ProducerAttempt: 2, Kind: "result", Path: "/state/result.json"},
	}
	res := Run(context.Background(), req, Command{Argv: []string{"env"}})
	out, _ := os.ReadFile(req.StdoutPath)
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("outcome %s (%s)", res.Outcome, res.Error)
	}
	lines := strings.Split(string(out), "\n")
	has := func(l string) bool {
		for _, x := range lines {
			if x == l {
				return true
			}
		}
		return false
	}
	if !has("GOGOL_INPUT_PLAN=/state/plan") || !has("GOGOL_INPUT_REVIEW_NOTES=/state/result.json") {
		t.Errorf("inputs missing:\n%s", out)
	}
	if strings.Contains(string(out), "/outer/") {
		t.Errorf("an outer input leaked:\n%s", out)
	}
}

// A program run with a sandbox policy cannot write the denied directory, and
// a policy that cannot be applied is an infrastructure error: the program
// never runs unconfined.
func TestSandboxedProgram(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	req := request(t)
	state := t.TempDir()
	pol := &sandbox.Policy{WorkDir: req.WorkDir, StateDir: state}
	res := Run(context.Background(), req, Command{Sandbox: pol,
		Argv: []string{"/bin/sh", "-c", "echo ok > ok.txt; echo x > '" + filepath.Join(state, "evil") + "'"}})
	if res.Outcome != executor.OutcomeFailed {
		t.Fatalf("writing the state directory should fail the program: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(state, "evil")); err == nil {
		t.Error("the program wrote the state directory")
	}
	if _, err := os.Stat(filepath.Join(req.WorkDir, "ok.txt")); err != nil {
		t.Errorf("the working directory should be writable: %v", err)
	}

	ran := filepath.Join(req.WorkDir, "ran")
	res = Run(context.Background(), req, Command{Sandbox: &sandbox.Policy{WorkDir: "relative", StateDir: state},
		Argv: []string{"/usr/bin/touch", ran}})
	if res.Outcome != executor.OutcomeInfraError || !strings.Contains(res.Error, "sandbox") {
		t.Fatalf("res = %+v", res)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the program ran although its sandbox could not be set up")
	}
}

// The process group the engine records still identifies the attempt while a
// sandboxed program runs, so orphan detection works as without a sandbox: the
// group is Ours and the marker lock is held by the program.
func TestSandboxedProgramIsRecognisedAsOurs(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	req := request(t)
	req.KillGrace = time.Second
	started := make(chan executor.Process, 1)
	req.Started = func(p executor.Process) error { started <- p; return nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan executor.Result, 1)
	go func() {
		done <- Run(ctx, req, Command{Sandbox: &sandbox.Policy{WorkDir: req.WorkDir, StateDir: t.TempDir()},
			Argv: []string{"sleep", "30"}})
	}()
	p := <-started
	deadline := time.Now().Add(5 * time.Second)
	for !proc.MarkerHeld(p.Marker) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !proc.MarkerHeld(p.Marker) {
		t.Error("the sandboxed program does not hold the attempt's marker")
	}
	if st := proc.Classify(p.PGID, p.StartTime, p.Marker); st != proc.Ours {
		t.Errorf("Classify = %s, want ours", st)
	}
	cancel()
	if res := <-done; res.Outcome != executor.OutcomeCancelled {
		t.Errorf("res = %+v", res)
	}
	if proc.GroupAlive(p.PGID) {
		t.Error("the sandboxed group outlived its cancellation")
	}
}

// countSink counts the bytes it gets and fails every write.
type countSink struct {
	n   int64
	err error
}

func (s *countSink) Write(p []byte) (int, error) {
	s.n += int64(len(p))
	return 0, s.err
}

// The stdout sink gets every byte, also beyond the log cap, while the log
// holds the cap; a sink that fails never fails or blocks the program.
func TestStdoutSinkGetsEveryByte(t *testing.T) {
	const limit = 64 << 10
	for _, sinkErr := range []error{nil, fmt.Errorf("parse error")} {
		req := request(t)
		sink := &countSink{err: sinkErr}
		res := Run(context.Background(), req, Command{
			Argv:        []string{"sh", "-c", fmt.Sprintf("head -c %d /dev/zero", 3*limit)},
			MaxLogBytes: limit, StdoutSink: sink})
		if res.Outcome != executor.OutcomeSucceeded || !res.Truncated {
			t.Fatalf("res = %+v", res)
		}
		if sink.n != 3*limit {
			t.Errorf("sink got %d bytes, want %d", sink.n, 3*limit)
		}
		if st, err := os.Stat(req.StdoutPath); err != nil || st.Size() != limit {
			t.Errorf("log size = %v, %v", st, err)
		}
	}
}

// A log that cannot be written still feeds the sink.
func TestStdoutSinkAfterLogFailure(t *testing.T) {
	newLog = func(path string, limit int64) (*logWriter, error) {
		w, err := newLogWriter(path, limit)
		if err == nil {
			w.f.Close()
		}
		return w, err
	}
	t.Cleanup(func() { newLog = newLogWriter })
	sink := &countSink{}
	res := Run(context.Background(), request(t), Command{Argv: []string{"echo", "hello"}, StdoutSink: sink})
	if res.Outcome != executor.OutcomeInfraError || sink.n != int64(len("hello\n")) {
		t.Fatalf("res = %+v, sink got %d bytes", res, sink.n)
	}
}
