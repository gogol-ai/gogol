//go:build unix

// Package agent implements an executor that runs a coding-agent CLI
// described by a runner definition (see package runner). The program is
// executed directly, never through a shell, under the same process-group,
// timeout and log rules as shell tasks. Agents run with gogol's
// privileges and no isolation beyond what the runner's own flags request.
package agent

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/sandbox"
)

// Artifact kinds written by the agent executor.
const (
	KindPrompt = "prompt"
	KindReply  = "reply"
	KindNote   = "note"
	// KindStreamTail is the end of a JSON-lines stream whose stdout log was
	// cut at the cap: its last complete lines, at most runner.TailBytes.
	KindStreamTail = "stream_tail"
)

// Executor runs agent tasks.
type Executor struct {
	// MaxLogBytes caps each of stdout and stderr; 0 means the procrun
	// default. A json or text reply cut at the cap is unusable; a JSON-lines
	// reply is read as it arrives, from every byte, with lines up to this
	// size.
	MaxLogBytes int64
	// Replay, if set, serves every attempt from a recording instead of
	// starting the runner's program: everything before the
	// launch (the prompt as sent) and after it (reading the reply) is
	// unchanged.
	Replay Replayer

	// versions caches the version each binary reported, by run and
	// identity.
	versions sync.Map
}

// Replayer serves an attempt from a cassette: it checks the recording
// against the request and the prompt as sent, applies the recorded tree
// delta in req.WorkDir, writes the recorded stdout (with this run's paths)
// to req.StdoutPath and through cmd.StdoutSink and the recorded stderr to
// req.StderrPath, and returns the recorded process-level end.
type Replayer interface {
	Replay(ctx context.Context, req executor.Request, prompt string, cmd procrun.Command) Replayed
}

// Replayed is what a Replayer returns: the process-level result (outcome,
// exit code, error, and for a stall its class and measurement), the time
// the recorded attempt ended, from which a recorded reset time is taken,
// and the cassette's id. A result with outcome infra_error and no exit code
// is an attempt the replayer refused (an error starting "replay:").
type Replayed struct {
	Result      executor.Result
	RecordedEnd time.Time
	Cassette    string
}

// Execute runs one attempt of an agent task whose Config was filled by
// runner.Prepare. What differs between starting the runner's program and
// serving the attempt from a recording is the launcher's; everything else
// is done here, the same for both.
func (e *Executor) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	spec, err := runner.SpecFromConfig(req.Config)
	if err != nil {
		// The runner is frozen into the run; one stored by an older build
		// may not pass this build's checks, and never will.
		return infra(fmt.Sprintf("agent executor: %v; the run's runner definition does not pass this gogol's checks: "+
			"start a new run, or resume with --fail %s", err, req.TaskID)), nil
	}
	a := &attempt{e: e, req: req, spec: spec, prof: spec.Profile()}
	l := e.launcher()
	if res, end := ended(l.prepare(a)); end {
		return res, nil
	}
	prompt, ok := a.req.Config[runner.ConfigPrompt]
	if !ok {
		return infra("agent executor: task has no prompt text"), nil
	}
	if a.req.ArtifactDir == "" {
		return infra("agent executor: no artifact directory"), nil
	}
	a.compose(prompt)
	if why := runner.CommandPrompt(spec, a.prompt); why != "" {
		// Preparation refuses such a prompt; this guards a run prepared by
		// an older build. Deterministic for the task: refused before the
		// start, as the checkout's configuration is, and counted against no
		// limit. The notes collected so far are kept.
		a.writeNotes()
		res := notStarted(why + "; the attempt was not started")
		res.Artifacts = a.arts
		return *res, nil
	}
	argv, ignored := runner.BuildArgv(spec, a.values())
	argv, stop, err := l.pin(ctx, a, argv)
	if res, end := ended(stop, err); end {
		return res, nil
	}
	if why := a.unsupported(ignored); why != "" {
		return infra("agent executor: " + why), nil
	}
	if err := a.write(KindPrompt, "prompt.md", a.prompt); err != nil {
		return infra(err.Error()), nil
	}

	cmd := procrun.Command{Argv: argv, MaxLogBytes: e.MaxLogBytes, StallTimeout: a.req.Agent.StallTimeout}
	// A JSON-lines reply is read while the program writes it, from every
	// byte, so the log cap cannot cut it; the reader is used only after the
	// run returned, when the output has been drained.
	if spec.Output.Format == runner.FormatJSONL {
		a.stream = runner.NewStreamReader(spec.Output, int(e.limit()))
		cmd.StdoutSink = a.stream
	}
	if err := l.arm(ctx, a, &cmd); err != nil {
		return infra(fmt.Sprintf("agent executor: %v", err)), nil
	}
	switch spec.PromptVia {
	case runner.PromptStdin:
		cmd.Stdin = strings.NewReader(a.prompt)
	case runner.PromptStdinJSON:
		line, err := runner.PromptLine(spec, a.prompt)
		if err != nil {
			return infra(fmt.Sprintf("agent executor: %v", err)), nil
		}
		cmd.Stdin = bytes.NewReader(line)
	}

	res, refused := l.run(ctx, a, cmd)
	if refused != nil {
		return *refused, nil
	}
	a.res = res
	if a.stoppedForForbidden(l.stoppedAsRecorded(res)) {
		return a.finish()
	}
	exited := res.Outcome == executor.OutcomeSucceeded || res.Outcome == executor.OutcomeFailed
	if !exited || res.Agent.SpendStop != nil {
		// Timeout, cancellation or a program that could not start: there is
		// no complete reply to read. A run stopped for its spending is read
		// as a timed-out one: its partial stream gives no session, cost or
		// usage.
		return a.finish()
	}
	r, ok := a.readReply()
	if !ok {
		return a.finish()
	}
	if code := a.res.ExitCode; code != nil {
		// The program exited by itself: an attempt gogol stopped returned
		// above, and one a signal ended has code -1, which no rule names.
		r.resp = r.resp.Exited(spec.Output, *code)
	}
	a.record(r.resp)
	classify(&a.res, spec, r, a.stream != nil)
	if a.res.ErrorClass == executor.ClassRateLimited {
		// When the limit resets, from the runner's typed field only; an
		// unreadable value is noted and gives none.
		end := a.res.FinishedAt
		if end.IsZero() {
			end = time.Now()
		}
		var note string
		a.res.ResetAt, note = l.resetAt(r.resp, end)
		a.note(note)
	}
	return a.finish()
}

// sandboxPolicy builds the policy of an attempt: it may write its working
// directory, the notes directory, what git needs there, and the paths the
// workflow and the runner list, and may not read the denied paths.
func sandboxPolicy(ctx context.Context, req executor.Request, spec *runner.Spec) (*sandbox.Policy, error) {
	pol := &sandbox.Policy{WorkDir: req.WorkDir, StateDir: req.Sandbox.StateDir, NotesDir: req.NotesDir,
		ReadOnlyWorkDir: req.Sandbox.ReadOnlyWorkDir}
	for _, path := range append(append([]string{}, req.Sandbox.Write...), spec.SandboxWrite...) {
		p, err := sandbox.ExpandHome(path)
		if err != nil {
			return nil, err
		}
		pol.Write = append(pol.Write, p)
	}
	for _, path := range req.Sandbox.DenyRead {
		p, err := sandbox.ExpandHome(path)
		if err != nil {
			return nil, err
		}
		pol.DenyRead = append(pol.DenyRead, p)
	}
	if prof := spec.Profile(); prof != nil {
		// Best effort: a directory that cannot be made stays missing, and
		// the program then runs without it, as it did before.
		for _, path := range prof.StateDirs {
			if p, err := sandbox.ExpandHome(path); err == nil {
				os.MkdirAll(p, 0o700)
			}
		}
		for _, path := range prof.Protected {
			p, err := sandbox.ExpandHome(path)
			if err != nil {
				return nil, err
			}
			pol.Protect = append(pol.Protect, p)
		}
	}
	if prof := spec.Profile(); prof != nil && prof.OwnHome != nil && req.Agent.HomeDir != "" {
		// The runtime paths of this attempt's own home, granted by gogol:
		// computed from the run, task and role, never from sandbox_write,
		// so no other home or state path can be named.
		l := prof.OwnHome
		for _, rel := range l.SandboxWrite {
			p := filepath.Join(req.Agent.HomeDir, filepath.FromSlash(rel))
			if slices.Contains(l.Trees, rel) {
				// bubblewrap binds only what exists.
				if err := os.MkdirAll(p, 0o700); err != nil {
					return nil, err
				}
			}
			pol.Home = append(pol.Home, p)
		}
		pol.Devices = append(pol.Devices, l.Devices...)
	}
	if !pol.ReadOnlyWorkDir {
		pol.Git = sandbox.FindGit(ctx, req.WorkDir)
	}
	return pol, nil
}

func (e *Executor) limit() int64 {
	if e.MaxLogBytes > 0 {
		return e.MaxLogBytes
	}
	return procrun.DefaultMaxLogBytes
}

// sessionIncrease charges a continued attempt only what it added when the
// runner reports the cost of the whole session (output.cost_scope:
// session): the reported total less the cost already counted for that
// session. The total is kept whenever the increase cannot be known safely:
// an earlier cost is unknown, the agent reported another session, or the
// total is below what was counted. It returns a note for the attempt's log.
func sessionIncrease(spec *runner.Spec, req executor.Request, session string, res *executor.Result) string {
	if session == "" || spec.Output.CostScope != runner.CostSession || res.Agent.CostUSD == nil {
		return ""
	}
	total := *res.Agent.CostUSD
	switch {
	case res.Agent.SessionID != session:
		return fmt.Sprintf("the agent reported session %q instead of %q; its cost %s is counted in full", res.Agent.SessionID, session, usd(total))
	case req.Agent.SessionCostUSD == nil:
		return fmt.Sprintf("the runner reports the cost of the whole session and an earlier iteration's cost is unknown; %s is counted in full", usd(total))
	case total < *req.Agent.SessionCostUSD:
		return fmt.Sprintf("the session total %s is below the %s counted for earlier iterations; %s is counted in full", usd(total), usd(*req.Agent.SessionCostUSD), usd(total))
	}
	inc := math.Round((total-*req.Agent.SessionCostUSD)*1e9) / 1e9
	res.Agent.CostUSD = &inc
	return fmt.Sprintf("the runner reported %s for the whole session; %s of it was counted for earlier iterations, so this attempt is charged %s",
		usd(total), usd(*req.Agent.SessionCostUSD), usd(inc))
}

// shortID is a hash as shown: its first 12 hex digits.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func usd(v float64) string { return "$" + strconv.FormatFloat(v, 'f', -1, 64) }

// forbiddenText is the error of an attempt stopped for a forbidden tool.
func forbiddenText(tool string) string {
	return fmt.Sprintf("the agent called %s, which its runner forbids (output.forbidden_tools); it was stopped", tool)
}

// uncheckedText is the error of an attempt stopped for a stream line it
// could not check for forbidden tools.
func uncheckedText(limit int64) string {
	return fmt.Sprintf("a line of the stream was over the line limit of %d bytes, so it could not be checked for the tools its runner forbids (output.forbidden_tools); the agent was stopped", limit)
}
