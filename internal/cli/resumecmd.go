//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/serve"
	"github.com/gogol-ai/gogol/internal/workflow"
)

const resumeUsage = "resume <run-id> [--retry TASK]... [--fail TASK]... [--approve TASK]... [--reject TASK]... [--accept-changes TASK]... [--assumption-decisions FILE]... [--reason TEXT] [--kill-orphans] [--max-spend-usd USD] [--max-agent-runs N] [--expect-head HASH] [--ack-file FILE]"

// resumeRequest is what one resume was asked: its flags as parsed, then
// the decisions read from its decision files.
type resumeRequest struct {
	runID    string
	stateDir string
	verbose  bool

	retry, fail, approve, reject, acceptChanges stringList
	decisionFiles                               stringList
	// decisions are the parsed --assumption-decisions files.
	decisions []engine.DecisionsFile

	reason      string
	killOrphans bool
	// spendLimit and runsLimit are nil unless given: zero is not "unset".
	spendLimit *float64
	runsLimit  *int
	expectHead string
	ackFile    string
}

func (e *env) resume(ctx context.Context, args []string) (rc int) {
	req, code, ok := e.parseResume(args)
	if !ok {
		return code
	}
	// From here on every end is acknowledged, if asked: a refusal while no
	// decision was applied, or the acceptance once all were.
	ack := &resumeAck{path: req.ackFile}
	if ack.path != "" {
		stderr := e.stderr
		e.stderr = io.MultiWriter(stderr, &ack.said)
		defer func() {
			e.stderr = stderr
			ack.finish(rc, stderr)
		}()
	}
	if code, ok := e.validateResume(req); !ok {
		return code
	}
	return e.runResume(ctx, req, ack)
}

// parseResume parses resume's flags. The acknowledgement must be this
// resume's: a file left by another one would be read as its outcome, so it
// is refused, and left as it is.
func (e *env) parseResume(args []string) (*resumeRequest, int, bool) {
	c := e.newCommand("resume", true)
	req := &resumeRequest{}
	c.fs.Var(&req.decisionFiles, "assumption-decisions", "decide the assumptions a task waits for, from a YAML file: one file per task (repeatable)")
	c.fs.Var(&req.retry, "retry", "run an interrupted, waiting or failed task again (repeatable)")
	c.fs.Var(&req.fail, "fail", "mark an interrupted task failed (repeatable)")
	c.fs.Var(&req.approve, "approve", "accept a task waiting for a person as succeeded (repeatable)")
	c.fs.Var(&req.reject, "reject", "mark a task waiting for a person failed (repeatable)")
	c.fs.Var(&req.acceptChanges, "accept-changes", "approve a task although the tree changed since it was judged; needs --approve for it and --reason (repeatable)")
	reason := c.fs.String("reason", "", "why: recorded with every decision of this resume")
	killOrphans := c.fs.Bool("kill-orphans", false, "terminate task processes that outlived the previous orchestrator")
	maxSpend := c.fs.Float64("max-spend-usd", 0, "replace the run's spend limit (execution.max_spend_usd) from now on")
	maxRuns := c.fs.Int("max-agent-runs", 0, "replace the run's agent run limit (execution.max_agent_runs) from now on")
	expect := c.fs.String("expect-head", "", "refuse, changing nothing, unless the run's journal head is still HASH")
	ackFile := c.fs.String("ack-file", "", "write to FILE whether the decisions were taken, or why they were refused")
	pos, code, ok := e.args(c, args, 1, resumeUsage)
	if !ok {
		return nil, code, false
	}
	if *ackFile != "" {
		if _, err := os.Lstat(*ackFile); !errors.Is(err, os.ErrNotExist) {
			return nil, e.resumeUsageError("--ack-file %s already exists: give a new file for each resume", *ackFile), false
		}
	}
	req.runID, req.stateDir, req.verbose = pos[0], *c.stateDir, *c.verbose
	req.reason, req.killOrphans, req.expectHead, req.ackFile = *reason, *killOrphans, *expect, *ackFile
	c.fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-spend-usd":
			req.spendLimit = maxSpend
		case "max-agent-runs":
			req.runsLimit = maxRuns
		}
	})
	return req, 0, true
}

// resumeUsageError reports a usage error of resume: nothing was opened.
func (e *env) resumeUsageError(format string, a ...any) int {
	fmt.Fprintf(e.stderr, "gogol: "+format+"\nusage: gogol %s\n", append(a, resumeUsage)...)
	return ExitUsage
}

// validateResume finds the usage errors of a resume before the state is
// even opened: a malformed head, a limit out of range, a task given more
// than one decision, a decision file that cannot be read, an acceptance of
// changes without its approval or reason, a reason without a decision. It
// lowercases the expected head and reads the decision files.
func (e *env) validateResume(req *resumeRequest) (int, bool) {
	req.expectHead = strings.ToLower(req.expectHead)
	if req.expectHead != "" {
		if _, ok := journal.ParseHex(req.expectHead); !ok {
			return e.resumeUsageError("--expect-head needs the full 64-digit hash as printed by run, resume, status or journal"), false
		}
	}
	if req.spendLimit != nil && !workflow.ValidSpendLimit(*req.spendLimit) {
		return e.resumeUsageError("--max-spend-usd must be a positive amount in USD with at most 2 decimals"), false
	}
	if req.runsLimit != nil && (*req.runsLimit < 1 || *req.runsLimit > workflow.MaxAgentRunsLimit) {
		return e.resumeUsageError("--max-agent-runs must be between 1 and %d", workflow.MaxAgentRunsLimit), false
	}
	// A task may get only one decision.
	named := map[string]string{}
	for _, l := range []struct {
		flag string
		ids  stringList
	}{{"retry", req.retry}, {"fail", req.fail}, {"approve", req.approve}, {"reject", req.reject}} {
		for _, id := range l.ids {
			if prev, dup := named[id]; dup {
				what := fmt.Sprintf("more than one decision (--%s and --%s)", prev, l.flag)
				if prev == l.flag {
					what = "to --" + prev + " twice"
				}
				return e.resumeUsageError("task %s given %s", id, what), false
			}
			named[id] = l.flag
		}
	}
	if code, ok := e.readDecisionFiles(req, named); !ok {
		return code, false
	}
	accepted := map[string]bool{}
	for _, id := range req.acceptChanges {
		msg := ""
		switch {
		case accepted[id]:
			msg = "task " + id + " given to --accept-changes twice"
		case named[id] != "approve":
			msg = "--accept-changes " + id + " needs --approve " + id + ": only an approval accepts a tree"
		case req.reason == "":
			msg = "--accept-changes " + id + " needs --reason: the journal records why the changes were accepted"
		}
		if msg != "" {
			return e.resumeUsageError("%s", msg), false
		}
		accepted[id] = true
	}
	// A new limit is a decision too: its reason goes into run.limits.
	if req.reason != "" && len(named) == 0 && req.spendLimit == nil && req.runsLimit == nil {
		return e.resumeUsageError("--reason needs a decision or a new limit"), false
	}
	return 0, true
}

// readDecisionFiles reads and parses every --assumption-decisions file;
// each names a task no other decision names, which it adds to named.
func (e *env) readDecisionFiles(req *resumeRequest, named map[string]string) (int, bool) {
	for _, path := range req.decisionFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			return e.resumeUsageError("--assumption-decisions: %v", err), false
		}
		f, err := engine.ParseDecisionsFile(path, data)
		if err != nil {
			return e.resumeUsageError("--assumption-decisions %v", err), false
		}
		if prev, dup := named[f.Task]; dup {
			what := fmt.Sprintf("more than one decision (--%s and --assumption-decisions %s)", prev, path)
			if prev == "assumption-decisions" {
				what = "to --assumption-decisions twice (one file per task)"
			}
			return e.resumeUsageError("task %s given %s", f.Task, what), false
		}
		named[f.Task] = "assumption-decisions"
		req.decisions = append(req.decisions, f)
	}
	return 0, true
}

// runResume opens the state, runs the engine's resume preflight and
// resumes the run. A refusal of the preflight is a usage error: nothing
// has changed.
func (e *env) runResume(ctx context.Context, req *resumeRequest, ack *resumeAck) int {
	s, stateDir, err := openStore(ctx, req.stateDir, false)
	if err != nil {
		if errors.Is(err, errNoState) {
			ack.reason = serve.RefusalNotFound
		}
		return e.fail("%v", err)
	}
	defer s.Close()
	// Registered after Close, so it runs before: a refusal names the head
	// the run has when this resume ends.
	defer ack.readHead(context.WithoutCancel(ctx), sqliteReader{s}, req.runID)
	if _, err := s.GetRun(ctx, req.runID); errors.Is(err, runmodel.ErrNotFound) {
		ack.reason = serve.RefusalNotFound
	}
	eng := e.engines.newEngine(s, stateDir, req.verbose)
	// The preflight's warnings are this resume's, acknowledged with it.
	warnings, err := eng.ResumePreflight(ctx, req.runID)
	e.warn(warnings)
	if err != nil {
		ack.classify(err)
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage // nothing has changed
	}
	if len(req.retry) > 0 {
		// "Fix the cause, then --retry": the cause cannot be in the
		// workflow file, which the run no longer reads.
		fmt.Fprintf(e.stderr, "gogol: note: a resumed run runs its workflow as stored when it started; edits to the workflow file or its prompts take effect only in a new run\n")
	}
	res, err := eng.Resume(ctx, req.runID, engine.Decisions{
		Retry: req.retry, Fail: req.fail, Approve: req.approve, Reject: req.reject, AcceptChanges: req.acceptChanges,
		Assumptions: req.decisions,
		Reason:      req.reason, KillOrphans: req.killOrphans,
		MaxSpendUSD: req.spendLimit, MaxAgentRuns: req.runsLimit,
		ExpectHead: req.expectHead,
		OnApplied:  func() { ack.applied = true },
		OnDecided:  ack.onDecided(e.stderr),
		// One line per done_if probe, when its result is stored: before
		// any task of the run starts, not when the resume ends.
		OnProbe: e.printProbe,
	})
	if res.RunID == "" {
		res.RunID = req.runID
	}
	ack.classify(err)
	return e.finish(ctx, sqliteReader{s}, stateDir, res, err)
}

// printProbe is the line of one done_if probe's result.
func (e *env) printProbe(p engine.ProbeOutcome) {
	switch p.Result {
	case runmodel.ProbeDone:
		fmt.Fprintf(e.stdout, "Task %s adopted: its done_if probe passed (attempt %d); it does not run again\n", p.Task, p.Attempt)
	case runmodel.ProbeNotDone:
		fmt.Fprintf(e.stdout, "Task %s: done_if probe answered not done (attempt %d)\n", p.Task, p.Attempt)
	default:
		fmt.Fprintf(e.stdout, "Task %s: done_if probe gave no answer (%s)\n", p.Task, printable(p.Reason))
	}
}
