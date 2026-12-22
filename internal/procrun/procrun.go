//go:build unix

// Package procrun runs one attempt's program in its own process group, with
// capped log capture, graceful termination and process reporting. It is
// shared by every executor that starts an OS process.
package procrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/sandbox"
)

// gateScript waits for the release byte on fd 3, closes it and execs "$@".
// It is the fallback gate when this binary cannot be found (see gateExe).
const gateScript = "read -r _ <&3 || exit 125\nexec 3<&-\nexec \"$@\""

// DefaultMaxLogBytes is the per-stream log size limit.
const DefaultMaxLogBytes = 10 << 20

// Command describes the program to run for an attempt.
type Command struct {
	// Argv is executed directly, never through a shell. Argv[0] is looked up
	// in PATH.
	Argv []string
	// Stdin, if non-nil, is written to the program's standard input, which
	// is then closed. Nil means /dev/null.
	Stdin io.Reader
	// MaxLogBytes caps each of stdout and stderr; 0 means
	// DefaultMaxLogBytes. Output beyond the cap is discarded (the program is
	// never blocked).
	MaxLogBytes int64
	// Sandbox, if non-nil, runs the program under the OS sandbox with this
	// policy. If the sandbox cannot be set up the attempt is an
	// infrastructure error: the program never runs unconfined.
	Sandbox *sandbox.Policy
	// StdoutSink, if non-nil, receives every byte the program writes to
	// standard output, also those beyond the log cap, before the log does.
	// Its errors are ignored: the program's writes never fail or block on
	// it. It is called from one goroutine and only until Run returns.
	StdoutSink io.Writer
	// StallTimeout, if positive, stops the program as stalled once it has
	// written nothing to stdout or stderr for this long, measured on a
	// monotonic clock from its release. Every byte counts, also
	// those beyond the log cap; none is parsed. The attempt then ends
	// OutcomeTimeout with ErrorClass ClassStalled.
	StallTimeout time.Duration
	// Stop, if non-nil, delivers the caller's request to stop the program
	// for its spending (live spend stop), handled like a stall: a deadline
	// or cancellation seen in the same round wins, a program that has
	// already exited keeps its exit status, and otherwise the group is
	// stopped (SIGTERM, SIGKILL after req.KillGrace) and the attempt ends
	// OutcomeFailed with ErrorClass ClassBudget and the request in
	// Result.SpendStop. A request after the program ended is ignored.
	Stop <-chan executor.SpendStop
	// Halt, if non-nil, delivers the caller's request to stop the program
	// at once for what its output showed (a tool its runner forbids). The
	// group is stopped (SIGTERM, SIGKILL after req.KillGrace) and the
	// attempt ends OutcomeFailed with ErrorClass ClassFatal and the reason.
	// Unlike Stop, a deadline or cancellation seen in the same round does
	// not win: the reason is the attempt's outcome. A program that has
	// already exited keeps its exit status (the caller still knows what it
	// asked); a request after the program ended is ignored.
	Halt <-chan string
}

// groupEnvPrefix starts the variables a group of runs sets for the run of
// a member (its id, the member, the directories of the members it depends
// on).
const groupEnvPrefix = "GOGOL_GROUP_"

// EnvLaneBase names the commit a lane's change is measured from.
const EnvLaneBase = "GOGOL_LANE_BASE"

// Run executes c in req.WorkDir. The environment is req.Environ (or the
// inherited one if nil) plus GOGOL_RUN_ID, GOGOL_TASK_ID,
// GOGOL_ATTEMPT, GOGOL_ITERATION (none of the three with req.OmitTaskEnv),
// if req.RunID and req.TaskID are set and
// req.OmitIdempotencyKey is not, GOGOL_IDEMPOTENCY_KEY (an inherited one
// is always removed), if req.NotesDir is set, GOGOL_ARTIFACT_DIR,
// and GOGOL_INPUT_<NAME> for each of req.Inputs. The program starts only after req.Started has returned
// without error. Stdout and stderr are written to
// req.StdoutPath and req.StderrPath. On timeout or cancellation of ctx the
// whole process group receives SIGTERM and, if anything remains after
// req.KillGrace, SIGKILL. A program that cannot be started yields
// OutcomeInfraError.
func Run(ctx context.Context, req executor.Request, c Command) executor.Result {
	res := executor.Result{StartedAt: time.Now()}
	// Every return before the start gate is released: the program has not
	// run, and now never does.
	unstarted := func(o executor.Outcome, msg string) executor.Result {
		res.NotStarted = true
		return end(&res, o, msg)
	}
	if len(c.Argv) == 0 {
		return unstarted(executor.OutcomeInfraError, "empty argv")
	}
	limit := c.MaxLogBytes
	if limit <= 0 {
		limit = DefaultMaxLogBytes
	}
	stdout, err := newLog(req.StdoutPath, limit)
	if err != nil {
		return unstarted(executor.OutcomeInfraError, err.Error())
	}
	defer stdout.Close()
	stdout.sink = c.StdoutSink
	stderr, err := newLog(req.StderrPath, limit)
	if err != nil {
		return unstarted(executor.OutcomeInfraError, err.Error())
	}
	defer stderr.Close()
	// Both logs record when the program last wrote.
	act := &activity{base: time.Now()}
	stdout.act, stderr.act = act, act

	// Resolve the program now so a missing one is an infrastructure error,
	// not an exit status of the gate shell below.
	prog, err := lookPath(c.Argv[0], req.WorkDir, req.Environ)
	if err != nil {
		return unstarted(executor.OutcomeInfraError, fmt.Sprintf("start %s: %v", c.Argv[0], err))
	}
	args := c.Argv[1:]
	if c.Sandbox != nil {
		wrapped, err := sandbox.Wrap(*c.Sandbox, prog, args)
		if err != nil {
			return unstarted(executor.OutcomeInfraError, fmt.Sprintf("sandbox %s: %v", c.Argv[0], err))
		}
		prog, args = wrapped[0], wrapped[1:]
	}
	// The marker lock is inherited as fd 4 by the program and everything it
	// starts, and released when the last of them exits: it tells a later
	// resume whether processes of this attempt still run, which a reused
	// process id cannot fake.
	marker, markerFile := openMarker(req.StdoutPath)
	if markerFile != nil {
		defer os.Remove(marker)
		defer markerFile.Close()
	}
	g := &gated{req: req, c: c, prog: prog, args: args, env: childEnv(req),
		marker: marker, markerFile: markerFile, stdout: stdout, stderr: stderr, act: act}
	r, err := g.start(ctx)
	var ns *notStarted
	if errors.As(err, &ns) {
		return unstarted(ns.outcome, ns.msg)
	}
	if out := r.watch(ctx, c, &res); out != nil {
		return *out
	}
	return r.exited(&res)
}

// end gives the attempt its outcome and its end.
func end(res *executor.Result, o executor.Outcome, msg string) executor.Result {
	res.Outcome, res.Error, res.FinishedAt = o, msg, time.Now()
	return *res
}

// childEnv is the program's environment, as Run describes it.
func childEnv(req executor.Request) []string {
	base := req.Environ
	if base == nil {
		base = os.Environ()
	} else {
		// The variables a group of runs gives its member's run are gogol's
		// own: an env allowlist, which cannot name them, does not drop them.
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, groupEnvPrefix) {
				base = append(base[:len(base):len(base)], kv)
			}
		}
	}
	env := append(append([]string{}, base...),
		"GOGOL_RUN_ID="+req.RunID,
		"GOGOL_TASK_ID="+req.TaskID,
		"GOGOL_ATTEMPT="+strconv.Itoa(req.Attempt),
		"GOGOL_ITERATION="+strconv.Itoa(max(req.Iteration, 1)),
	)
	if req.OmitTaskEnv {
		// Not an attempt of a task: neither the variables above nor those
		// of an outer gogol, whose task is another.
		env = slices.DeleteFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "GOGOL_TASK_ID=") || strings.HasPrefix(kv, "GOGOL_ATTEMPT=") || strings.HasPrefix(kv, "GOGOL_ITERATION=")
		})
	}
	// The task's idempotency key, and none inherited from an
	// outer gogol, whose task is another.
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, EnvIdempotencyKey+"=") })
	if req.RunID != "" && req.TaskID != "" && !req.OmitIdempotencyKey {
		env = append(env, EnvIdempotencyKey+"="+IdempotencyKey(req.RunID, req.TaskID))
	}
	if req.NotesDir != "" {
		env = append(env, "GOGOL_ARTIFACT_DIR="+req.NotesDir)
	} else {
		// Not one inherited from an outer gogol either: notes written
		// there would land in another task's directory.
		env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GOGOL_ARTIFACT_DIR=") })
	}
	// The base of a lane's change, and none inherited from an
	// outer gogol, whose lane is another.
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, EnvLaneBase+"=") })
	if req.LaneBase != "" {
		env = append(env, EnvLaneBase+"="+req.LaneBase)
	}
	// Inputs from earlier tasks, and none inherited from an outer
	// gogol, whose paths belong to another task.
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, executor.EnvInputPrefix) })
	for _, in := range req.Inputs {
		env = append(env, executor.EnvInputPrefix+strings.ToUpper(in.Name)+"="+in.Path)
	}
	// One entry per name, the last one winning, as os/exec does: gogol
	// gate passes the list to the program as it is, and most programs read
	// the first entry of a name (a gogol run inside a gogol task would
	// otherwise give its programs the outer GOGOL_* values).
	return dedupEnv(env)
}

// notStarted is why a program was not started, or was stopped before its
// start gate was released: it has not run, and now never does.
type notStarted struct {
	outcome executor.Outcome
	msg     string
}

func (e *notStarted) Error() string { return e.msg }

// gated is a program to start held back behind its start gate.
type gated struct {
	req            executor.Request
	c              Command
	prog           string
	args, env      []string
	marker         string
	markerFile     *os.File
	stdout, stderr *logWriter
	act            *activity
	gateR          *os.File
}

// command is the gate process for the program: this binary (gate.go) when
// gate is its path, else a small shell.
func (g *gated) command(gate string) *exec.Cmd {
	var cmd *exec.Cmd
	if gate != "" {
		cmd = exec.Command(gate, append([]string{gateArg, g.prog}, g.args...)...)
	} else {
		cmd = exec.Command("/bin/sh", append([]string{"-c", gateScript, "sh", g.prog}, g.args...)...)
	}
	cmd.ExtraFiles = []*os.File{g.gateR} // becomes fd 3 in the child
	if g.markerFile != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, g.markerFile) // fd 4
	}
	cmd.Dir = g.req.WorkDir
	cmd.Env = g.env
	if gate != "" {
		// Gogol gate gets an empty environment, so variables meant
		// for the program (GOMEMLIMIT, GODEBUG, LD_PRELOAD, ...) cannot
		// affect or break it; the program's arrives through the pipe.
		cmd.Env = []string{}
	}
	cmd.Stdin = g.c.Stdin
	cmd.Stdout, cmd.Stderr = g.stdout, g.stderr
	// A new session, not just a process group: the program has no
	// controlling terminal (a prompt reading /dev/tty fails at once
	// instead of stopping the task with SIGTTIN), and the session id,
	// equal to the group id, identifies the group's processes after its
	// leader is gone (proc.Classify).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// If a descendant keeps the pipes open after the group is killed, or
	// the program never reads its stdin, do not wait for it forever.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// start starts the program behind its gate, has the engine record its
// process group, and releases it. A *notStarted error says why the program
// did not run.
//
// The program is held back until the engine has recorded the process
// group: a gate process (this binary, see gate.go, or else a small shell)
// first waits for a byte on fd 3 and exits (without running anything) if
// the pipe closes instead, e.g. because the orchestrator died. It then
// closes fd 3 and execs the program, so the argv and the environment are
// passed through unchanged, and the program keeps the leader's pid.
func (g *gated) start(ctx context.Context) (*running, error) {
	gateR, gateW, err := os.Pipe()
	if err != nil {
		return nil, &notStarted{executor.OutcomeInfraError, fmt.Sprintf("create start gate: %v", err)}
	}
	defer gateW.Close()
	g.gateR = gateR
	gate := gatePath()
	cmd := g.command(gate)

	if err := ctx.Err(); err != nil {
		gateR.Close()
		return nil, &notStarted{ctxOutcome(err), ctxMessage(err)}
	}
	err = cmd.Start()
	if err != nil && gate != "" && gateUnusable(err) {
		// Gogol binary went away or cannot be run: use the shell.
		gate = ""
		cmd = g.command(gate)
		err = cmd.Start()
	}
	gateR.Close()
	if g.markerFile != nil {
		g.markerFile.Close() // only the attempt's processes hold the lock now
	}
	if err != nil {
		return nil, &notStarted{executor.OutcomeInfraError, fmt.Sprintf("start %s: %v", g.c.Argv[0], err)}
	}
	r := &running{pgid: cmd.Process.Pid, // Setsid: the group and session ids equal the leader's pid
		done: make(chan error, 1), grace: g.req.KillGrace, stdout: g.stdout, stderr: g.stderr, act: g.act}
	go func() { r.done <- cmd.Wait() }()

	if g.req.Started != nil {
		if err := g.req.Started(executor.Process{PGID: r.pgid, StartTime: proc.StartTime(r.pgid), Marker: g.marker}); err != nil {
			stopGroup(r.pgid, 0, r.done) // the program has not run yet
			return nil, &notStarted{executor.OutcomeInfraError, fmt.Sprintf("record process: %v", err)}
		}
	}
	if err := ctx.Err(); err != nil {
		// Cancelled or timed out while the process was being recorded: the
		// program has not run yet, and now never does.
		stopGroup(r.pgid, 0, r.done)
		return nil, &notStarted{ctxOutcome(err), ctxMessage(err)}
	}
	if g.req.BeforeRelease != nil {
		if err := g.req.BeforeRelease(); err != nil {
			// Refused at the last moment: the program has not run, and now
			// never does.
			stopGroup(r.pgid, 0, r.done)
			return nil, &notStarted{executor.OutcomeInfraError, fmt.Sprintf("not released: %v", err)}
		}
	}
	release := []byte("\n") // the shell gate reads one line
	if gate != "" {
		release = gatePayload(g.env)
	}
	g.act.mark() // the stall clock starts with the program, not before
	if _, err := gateW.Write(release); err != nil {
		stopGroup(r.pgid, 0, r.done)
		return nil, &notStarted{executor.OutcomeInfraError, fmt.Sprintf("release start gate: %v", err)}
	}
	return r, nil
}

// running is a released program's process group.
type running struct {
	pgid           int
	done           chan error // the leader's Wait
	grace          time.Duration
	stdout, stderr *logWriter
	act            *activity
	waitErr        error
	// leftovers: processes it left in its group were stopped while its
	// exit status was taken.
	leftovers bool
}

// stop stops the group for msg, which ends the attempt with outcome o and
// error class class; msg is also written to its stderr log.
func (r *running) stop(res *executor.Result, o executor.Outcome, class executor.ErrorClass, msg string) *executor.Result {
	stopGroup(r.pgid, r.grace, r.done)
	fmt.Fprintf(r.stderr, "\ngogol: %s\n", msg)
	res.Truncated = r.stdout.truncated() || r.stderr.truncated()
	res.ErrorClass = class
	out := end(res, o, msg)
	return &out
}

// settle takes the exit status of a program that exited before what would
// have stopped it, after stopping what it left in its group.
func (r *running) settle() {
	r.leftovers = stopLeftovers(r.pgid, r.grace)
	r.waitErr = <-r.done
}

// watch waits for the program to exit. It stops the group on a deadline
// or cancellation of ctx, a halt, a spend stop or a stall, and then
// returns the attempt's result; nil means the program exited, its status
// in r.waitErr.
func (r *running) watch(ctx context.Context, c Command, res *executor.Result) *executor.Result {
	// The stall watchdog: a timer armed at release and, when it fires after
	// recent output, re-armed for the rest of the stall timeout, so it fires
	// at most once per StallTimeout of the program's run.
	var stall *time.Timer
	var stallC <-chan time.Time
	if c.StallTimeout > 0 {
		stall = time.NewTimer(c.StallTimeout)
		defer stall.Stop()
		stallC = stall.C
	}
	for {
		select {
		case r.waitErr = <-r.done:
			return nil
		case <-ctx.Done():
			if !leaderExited(r.pgid) {
				stopGroup(r.pgid, r.grace, r.done)
				res.Truncated = r.stdout.truncated() || r.stderr.truncated()
				out := end(res, ctxOutcome(ctx.Err()), ctxMessage(ctx.Err()))
				return &out
			}
			// The program exited before the deadline or cancellation; Wait
			// is only still draining output that a process it left behind
			// holds open. Its exit status is the attempt's result (a timeout
			// would be retried and repeat work that is done): stop the
			// leftovers, then take the status.
			r.settle()
			return nil
		case reason := <-c.Halt:
			if leaderExited(r.pgid) {
				r.settle()
				return nil
			}
			return r.stop(res, executor.OutcomeFailed, executor.ClassFatal, reason)
		case stop := <-c.Stop:
			if ctx.Err() != nil {
				// As for a stall: the deadline or cancellation wins.
				c.Stop = nil
				continue
			}
			if leaderExited(r.pgid) {
				// The program finished first: its exit status decides.
				r.settle()
				return nil
			}
			res.Agent.SpendStop = &stop
			return r.stop(res, executor.OutcomeFailed, executor.ClassBudget, stop.Text())
		case <-stallC:
			silence := r.act.silence()
			if silence < c.StallTimeout {
				stall.Reset(c.StallTimeout - silence)
				continue
			}
			stallNoticed()
			if ctx.Err() != nil {
				// A deadline or cancellation seen in the same round wins:
				// the next round takes the ctx.Done case.
				stallC = nil
				continue
			}
			if leaderExited(r.pgid) {
				// As for a deadline: a finished program's status decides,
				// whatever a leftover holding its output does.
				r.settle()
				return nil
			}
			res.StallTimeout, res.Silence = c.StallTimeout, silence
			msg := fmt.Sprintf("no output for %s; stopped as stalled (stall_timeout %s)", roundDuration(silence), c.StallTimeout)
			return r.stop(res, executor.OutcomeTimeout, executor.ClassStalled, msg)
		}
	}
}

// exited ends the attempt of a program that exited by its exit status.
func (r *running) exited(res *executor.Result) executor.Result {
	// The attempt ends with its program: anything it left running in its
	// process group (a background job, an agent's helper server) is stopped
	// now, so no process of a finished attempt outlives it unrecorded.
	if stopLeftovers(r.pgid, r.grace) || r.leftovers {
		fmt.Fprintf(r.stderr, "\ngogol: the program exited but left processes running in its process group; they were stopped\n")
	}
	waitErr := r.waitErr
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		// The program exited 0 (a non-zero status would be an ExitError), but
		// a descendant still held stdout or stderr open after WaitDelay. The
		// exit status is what counts; only late output is missing.
		fmt.Fprintf(r.stderr, "\ngogol: output was still held open by a background process after the program exited; later output is not captured\n")
		waitErr = nil
	}
	res.Truncated = r.stdout.truncated() || r.stderr.truncated()
	// The logs are the attempt's record, and an agent's reply is read from
	// stdout: an attempt whose output could not be written in full (a full
	// disk, a file size limit) has no trustworthy result.
	if err := errors.Join(r.stdout.finish(), r.stderr.finish()); err != nil {
		return end(res, executor.OutcomeInfraError, "write output log: "+err.Error())
	}
	var ee *exec.ExitError
	switch {
	case waitErr == nil:
		zero := 0
		res.ExitCode = &zero
		return end(res, executor.OutcomeSucceeded, "")
	case errors.As(waitErr, &ee):
		code := ee.ExitCode() // -1 if killed by a signal
		res.ExitCode = &code
		return end(res, executor.OutcomeFailed, ee.Error())
	}
	return end(res, executor.OutcomeInfraError, waitErr.Error())
}

// LookPath resolves the program of a process the way Start does: name
// relative to dir, or in the PATH of env (gogol's own if env is nil).
// gogol doctor uses it to find a runner's program as a run would.
func LookPath(name, dir string, env []string) (string, error) {
	return lookPath(name, dir, env)
}

// lookPath resolves name like exec.Command would, with two differences: a
// relative path containing a slash is taken relative to dir (the program's
// working directory), not gogol's, and a bare name is searched in the
// PATH of the program's environment env (gogol's if env is nil), so
// a task restricted with env gets only the programs its own PATH reaches.
// Only absolute PATH entries are searched.
func lookPath(name, dir string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) && dir != "" {
			name = filepath.Join(dir, name)
		}
		p, err := exec.LookPath(name)
		if err != nil {
			return "", err
		}
		return filepath.Abs(p)
	}
	path := os.Getenv("PATH")
	if env != nil {
		path = ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "PATH="); ok {
				path = v // the last one wins, as in the program's environment
			}
		}
	}
	for _, d := range filepath.SplitList(path) {
		// Empty and relative entries ("", ".") would find a program in the
		// working directory, where an earlier task may have put one. Like
		// exec.LookPath's ErrDot rule, they are not searched.
		if !filepath.IsAbs(d) {
			continue
		}
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return filepath.Abs(p)
		}
	}
	if env != nil && path == "" {
		return "", fmt.Errorf("%q not found: the task's environment has no PATH (add PATH to env)", name)
	}
	return "", fmt.Errorf("%q: %w", name, exec.ErrNotFound)
}

// stopGroup asks the process group to terminate, forces it after grace, and
// waits for the leader to be reaped. Stragglers that survived the leader are
// always killed.
func stopGroup(pgid int, grace time.Duration, done <-chan error) {
	if grace > 0 {
		deadline := time.Now().Add(grace)
		terminate(pgid)
		t := time.NewTimer(grace)
		select {
		case <-done:
			t.Stop()
			// The leader is gone; the rest of the group (a git or go command
			// the program started) gets the rest of the grace period to clean
			// up, then whatever remains is killed.
			for proc.GroupAlive(pgid) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			return
		case <-t.C:
		}
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	<-done
}

// openMarker creates the marker file of an attempt next to its stdout log
// and locks it. It returns no file if that fails (the attempt still runs;
// its leftovers can then not be verified after its program exits).
func openMarker(stdoutPath string) (string, *os.File) {
	if stdoutPath == "" {
		return "", nil
	}
	path := stdoutPath + ".alive"
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", nil
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return "", nil
	}
	return path, f
}

// leaderExited reports whether the program (the group leader, pid pgid)
// has exited and been reaped. Its pid is not reused while its group lives.
func leaderExited(pgid int) bool {
	return syscall.Kill(pgid, 0) == syscall.ESRCH
}

// stopLeftovers stops processes still in group pgid after its leader has
// been reaped: SIGTERM, then SIGKILL if any remain after grace. It reports
// whether there were any. POSIX does not reuse a pid as a process id while
// a process group with that id exists, so the group is still ours.
func stopLeftovers(pgid int, grace time.Duration) bool {
	if !proc.GroupAlive(pgid) {
		return false
	}
	if grace > 0 {
		terminate(pgid)
		deadline := time.Now().Add(grace)
		for proc.GroupAlive(pgid) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if proc.GroupAlive(pgid) {
		_ = proc.KillGroup(pgid, 5*time.Second)
	}
	return true
}

// terminate asks group pgid to exit: SIGTERM, then SIGCONT, because a
// stopped process (e.g. by SIGTTIN after reading the terminal) acts on
// SIGTERM only once it runs again.
func terminate(pgid int) {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	_ = syscall.Kill(-pgid, syscall.SIGCONT)
}

// ctxMessage says why ctx ended, in the words of an attempt's result.
func ctxMessage(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "" // the report says "timed out after <timeout>"
	}
	return "cancelled"
}

func ctxOutcome(err error) executor.Outcome {
	if errors.Is(err, context.DeadlineExceeded) {
		return executor.OutcomeTimeout
	}
	return executor.OutcomeCancelled
}

// activity is when the program last wrote to stdout or stderr: a
// monotonic offset from base, stored by both log writers on every write. base
// never changes once the logs exist.
type activity struct {
	base time.Time
	last atomic.Int64 // nanoseconds since base
}

// mark records output, or the program's release, now.
func (a *activity) mark() { a.last.Store(int64(time.Since(a.base))) }

// silence is how long ago the program last wrote (or was released).
func (a *activity) silence() time.Duration {
	return time.Since(a.base) - time.Duration(a.last.Load())
}

// stallNoticed is called when the stall timer finds the program silent,
// before the deadline and cancellation are checked; tests replace it.
var stallNoticed = func() {}

// roundDuration rounds d for a message: to the second from a second on,
// else to the millisecond.
func roundDuration(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second)
	}
	return d.Round(time.Millisecond)
}

// logWriter writes to a file up to a limit and silently discards the rest.
// A sink, if set, gets every byte first; act, if set, records the write.
type logWriter struct {
	mu      sync.Mutex
	sink    io.Writer
	act     *activity
	f       *os.File
	left    int64
	trunc   bool
	closed  bool
	failure error
}

// newLog creates the log writers; tests replace it.
var newLog = newLogWriter

func newLogWriter(path string, limit int64) (*logWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create log file: %w", err)
	}
	return &logWriter{f: f, left: limit}, nil
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	if w.act != nil && n > 0 {
		w.act.mark() // before the cap: every byte is progress
	}
	if w.sink != nil {
		_, _ = w.sink.Write(p)
	}
	if w.failure != nil {
		return n, nil
	}
	if int64(len(p)) > w.left {
		p = p[:w.left]
		w.trunc = true
	}
	if len(p) > 0 {
		m, err := w.f.Write(p)
		w.left -= int64(m)
		if err != nil {
			w.failure = err
		}
	}
	return n, nil // never fail the child's writes
}

func (w *logWriter) truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.trunc
}

// finish closes the file and returns the first error writing or closing
// it. Close may still be called afterwards.
func (w *logWriter) finish() error {
	err := w.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failure != nil {
		return w.failure
	}
	return err
}

// Close closes the file once; later calls return nil.
func (w *logWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	return w.f.Close()
}

// dedupEnv keeps only the last entry of each name.
func dedupEnv(env []string) []string {
	last := make(map[string]int, len(env))
	for i, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		last[k] = i
	}
	out := make([]string, 0, len(last))
	for i, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); last[k] == i {
			out = append(out, kv)
		}
	}
	return out
}
