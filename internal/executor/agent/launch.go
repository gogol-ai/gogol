//go:build unix

package agent

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// launcher is what differs between starting the runner's program and
// serving the attempt from a recording: everything else, the
// prompt as sent and the reading of the reply, is the same for both. A
// method that returns a non-nil result ends the attempt with it, unstarted;
// an error ends it as an infrastructure error.
type launcher interface {
	// prepare readies the program's environment before the prompt is
	// built.
	prepare(a *attempt) (*executor.Result, error)
	// pin settles the program that argv starts, and returns argv as it
	// will run.
	pin(ctx context.Context, a *attempt, argv []string) ([]string, *executor.Result, error)
	// arm sets cmd's confinement and the stops gogol may ask for while the
	// program runs; a.stream, if any, is already cmd's stdout sink.
	arm(ctx context.Context, a *attempt, cmd *procrun.Command) error
	// run runs cmd and returns its process-level result.
	run(ctx context.Context, a *attempt, cmd procrun.Command) (executor.Result, *executor.Result)
	// stoppedAsRecorded reports whether res is a recorded stop for a
	// forbidden tool, which keeps its class whatever the stream shows.
	stoppedAsRecorded(res executor.Result) bool
	// resetAt is when a rate limit resets, read from resp for an attempt
	// that ended at end, and a note when the value is unreadable.
	resetAt(resp runner.Response, end time.Time) (*time.Time, string)
}

// launcher returns how e runs an attempt.
func (e *Executor) launcher() launcher {
	if e.Replay != nil {
		return &replayLaunch{replayer: e.Replay}
	}
	return &liveLaunch{}
}

// liveLaunch starts the runner's program.
type liveLaunch struct {
	// checks is whether the program's binary is identified and its version
	// checked; binary is the one checked.
	checks bool
	binary binaryID
	// home is the program's own home layout, set once the home is ready.
	home *runner.HomeLayout
}

// systemRoot is prepended to a profile's SystemFiles: "" outside tests.
var systemRoot string

func (l *liveLaunch) prepare(a *attempt) (*executor.Result, error) {
	prof := a.prof
	if prof == nil {
		return nil, nil
	}
	l.checks = len(prof.Versions) > 0
	if why := prof.SystemRefusal(runtime.GOOS); why != "" {
		return notStarted(why), nil
	}
	if why := prof.SystemFileRefusal(systemRoot); why != "" {
		return notStarted(why + ", so the attempt was not started"), nil
	}
	// Nothing in or above the checkout may choose the program's endpoint
	// or credentials, and nothing in the environment its sandbox, settings
	// or state directory.
	if path := configIn(prof, a.req.WorkDir); path != "" {
		return notStarted(fmt.Sprintf("%s exists in or above the working directory; %s would load it and %s, "+
			"so the attempt was not started: remove or move the file", path, prof.Display, prof.ConfigReason)), nil
	}
	a.req.Environ = profileEnviron(prof, a.req.Environ)
	if prof.OwnHome != nil {
		why, err := prepareHome(prof, a.req.Agent.HomeDir)
		if err != nil {
			return nil, err
		}
		if why != "" {
			return notStarted(why), nil
		}
		a.req.Environ = append(a.req.Environ, "HOME="+a.req.Agent.HomeDir)
		l.home = prof.OwnHome
	}
	a.req.Environ = append(a.req.Environ, prof.SetEnv...)
	return nil, nil
}

func (l *liveLaunch) pin(ctx context.Context, a *attempt, argv []string) ([]string, *executor.Result, error) {
	if l.checks {
		// What will run is the binary checked here, started directly: no
		// wrapper or shell in between (the wrapper's one setting is in
		// SetEnv).
		id, why, err := identifyBinary(a.prof, argv[0], a.req.WorkDir, a.req.Environ)
		if err == nil && why == "" {
			why, err = a.e.checkVersion(ctx, a.prof, id, a.req.RunID, a.req.WorkDir, a.req.Environ)
		}
		if err != nil {
			return nil, nil, err
		}
		if why != "" {
			return nil, notStarted(why), nil
		}
		l.binary, argv[0] = id, id.path
	}
	if l.home != nil && l.home.SettingsFlag != "" {
		// gogol's settings, right after the program: a runner may not pass
		// its own.
		argv = append([]string{argv[0], l.home.SettingsFlag, l.home.SettingsJSON}, argv[1:]...)
	}
	return argv, nil, nil
}

func (l *liveLaunch) arm(ctx context.Context, a *attempt, cmd *procrun.Command) error {
	req, spec := a.req, a.spec
	if req.Agent.TrustedOwnSandbox {
		a.note(fmt.Sprintf("runner %q confines itself with its own sandbox; the attempt is rollback-eligible on that trust: gogol does not check the runner's confinement", spec.Name))
	}
	if req.Sandbox != nil {
		switch {
		case spec.OwnSandbox && req.Sandbox.ReadOnlyWorkDir:
			a.note(fmt.Sprintf("runner %q confines itself with its own sandbox (permission_mode %q), which is the reviewer's read-only mode; the run's sandbox does not wrap it",
				spec.Name, req.Config[workflow.ConfigPermissionMode]))
		case spec.OwnSandbox:
			// Not wrapped: it confines itself, and the OS does not nest
			// sandboxes. The task's permission_mode picks that sandbox.
			a.note(fmt.Sprintf("runner %q confines itself with its own sandbox (permission_mode %q); the run's sandbox does not wrap it",
				spec.Name, req.Config[workflow.ConfigPermissionMode]))
		default:
			pol, err := sandboxPolicy(ctx, req, spec)
			if err != nil {
				return err
			}
			cmd.Sandbox = pol
			if pol.ReadOnlyWorkDir {
				a.note(fmt.Sprintf("the reviewer ran in a %s sandbox: it may write scratch space and %d configured path(s), not the working directory or the state directory", sandbox.Mechanism(), len(pol.Write)))
			} else {
				a.note(fmt.Sprintf("the agent ran in a %s sandbox: it may write the working directory, scratch space and %d configured path(s), not the state directory", sandbox.Mechanism(), len(pol.Write)))
			}
			if denied := req.Sandbox.DenyRead; len(denied) > 0 {
				a.note(fmt.Sprintf("the sandbox did not let it read %s (execution.sandbox_deny_read adds paths, execution.sandbox_allow_read takes an entry off the built-in list)", strings.Join(denied, ", ")))
			}
		}
	}
	stream := a.stream
	// The live spend stop: the meter sees the usage after every usage line,
	// in the goroutine that copies the program's output, and a stop it asks
	// for goes to procrun without blocking.
	if req.Agent.Spend != nil && stream != nil && spec.Output.LiveUsage != nil {
		a.metered = true
		stopC := make(chan executor.SpendStop, 1)
		cmd.Stop = stopC
		stream.OnLiveUsage(func(u executor.LiveUsage) {
			if stop := req.Agent.Spend.Observe(u); stop != nil {
				select {
				case stopC <- *stop:
				default:
				}
			}
		})
	}
	// A tool the runner forbids (output.forbidden_tools), or a line too long
	// to be checked for one, stops the program as soon as the stream shows
	// it, from the goroutine that copies the output; the request goes to
	// procrun without blocking, and the first one stands.
	if stream != nil && spec.Output.ForbiddenTools != nil {
		haltC := make(chan string, 1)
		cmd.Halt = haltC
		halt := func(reason string) {
			select {
			case haltC <- reason:
			default:
			}
		}
		limit := a.e.limit()
		stream.OnForbidden(func(tool string) { halt(forbiddenText(tool)) })
		stream.OnUnchecked(func() { halt(uncheckedText(limit)) })
	}
	return nil
}

func (l *liveLaunch) run(ctx context.Context, a *attempt, cmd procrun.Command) (executor.Result, *executor.Result) {
	if l.checks {
		// Taken again right before the start: the binary checked is the one
		// that runs.
		if now, err := statID(l.binary.path); err != nil || now != l.binary {
			return executor.Result{}, notStarted(fmt.Sprintf("%s changed after its version was checked; the attempt was not started", l.binary.path))
		}
	}
	return procrun.Run(ctx, a.req, cmd), nil
}

func (l *liveLaunch) stoppedAsRecorded(executor.Result) bool { return false }

func (l *liveLaunch) resetAt(resp runner.Response, end time.Time) (*time.Time, string) {
	return resp.ResetTime(end)
}

// replayLaunch serves the attempt from a recording: no process runs, so
// there is nothing to check, confine or stop.
type replayLaunch struct {
	replayer Replayer
	// recordedEnd is when the recorded attempt ended, once run.
	recordedEnd time.Time
}

func (l *replayLaunch) prepare(*attempt) (*executor.Result, error) { return nil, nil }

func (l *replayLaunch) pin(_ context.Context, _ *attempt, argv []string) ([]string, *executor.Result, error) {
	return argv, nil, nil
}

// arm sets nothing: a replay is never metered (its stream arrives in one
// write, and its recorded end says how it ended) and never halted.
func (l *replayLaunch) arm(context.Context, *attempt, *procrun.Command) error { return nil }

func (l *replayLaunch) run(ctx context.Context, a *attempt, cmd procrun.Command) (executor.Result, *executor.Result) {
	// No process: the recording's output and end, and its tree delta
	// applied. There is nothing to confine (D11) and no
	// process group to record, so req.Started is not called.
	rp := l.replayer.Replay(ctx, a.req, a.prompt, cmd)
	l.recordedEnd = rp.RecordedEnd
	a.note(fmt.Sprintf("replayed from cassette %s: no agent process ran", shortID(rp.Cassette)))
	if a.req.Sandbox != nil {
		a.note("the run's sandbox confined nothing: no agent process ran")
	}
	if d := rp.Result.Agent.PromptDrift; d != nil {
		why := "--allow-prompt-drift"
		if d.Expected {
			why = "expected after the fault injected into the cassette before this attempt"
		}
		a.note(fmt.Sprintf("the prompt differs from the recorded one (sha256 %s recorded, %s now); served anyway (%s)",
			shortID(d.Recorded), shortID(d.Actual), why))
	}
	return rp.Result, nil
}

// stoppedAsRecorded: the cassette's forbidden_tool end is failed, fatal,
// with no exit code. A scrubbed stream may no longer show the call.
func (l *replayLaunch) stoppedAsRecorded(res executor.Result) bool {
	return res.Outcome == executor.OutcomeFailed && res.ErrorClass == executor.ClassFatal &&
		res.ExitCode == nil && res.Error != ""
}

func (l *replayLaunch) resetAt(resp runner.Response, end time.Time) (*time.Time, string) {
	if l.recordedEnd.IsZero() {
		return resp.ResetTime(end)
	}
	// Read as of the recorded end, then moved by as much as this end is
	// later: the wait is the recorded one.
	at, note := resp.ResetTime(l.recordedEnd)
	if at != nil {
		moved := at.Add(end.Sub(l.recordedEnd))
		at = &moved
	}
	return at, note
}
