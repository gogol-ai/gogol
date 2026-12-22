package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// verification is the evidence an attempt produced besides its process
// result: the verdict of its work and the checks the engine ran.
type verification struct {
	verdict runmodel.Verdict
	reason  string
	checks  []runmodel.CheckRecord
	// violations are changes the work made against its task's write rules;
	// the attempt then ran no checks.
	violations []snapshot.Violation
	// unmet: the attempt passed its verdict but did not deliver what its
	// task declares as outputs: its result failed its check
	// (class schema_unmet, resultCheck set) or an output file could not be
	// captured (class unmet), whatever the checks say.
	unmet bool
	// resultCheck is what the check of the result found when it failed;
	// stored with the attempt.
	resultCheck *runmodel.ResultCheck
	// outputs are the outputs captured for a successful attempt; stored
	// with its success.
	outputs *runmodel.AttemptOutputs
	// review is the attempt's review, when its reviewer ran;
	// reviewHuman: the review did not give a pass or a fail (a human,
	// missing or invalid verdict, or a reviewer that did not finish), so a
	// person decides.
	review      *runmodel.ReviewRecord
	reviewHuman bool
	// reviewTree is the tree the reviewer was given; ended the tree as the
	// attempt left it, when a step has just scanned it, for its end.json.
	reviewTree, ended *snapshot.Snapshot
	// tree is the attempt's anchor, commit its run commit and commitNew
	// whether gogol made it; previousMissing is the last recorded run
	// commit when the new one does not contain it.
	tree, commit, previousMissing string
	commitNew                     bool
	// The commit step of a prepared run commit: commit is the
	// prepared commit P, made but not yet on branch, whose head was parent
	// (O) when it was prepared; root is the worktree it is published in,
	// lane and generation name a lane's. branch is "" when the attempt has
	// no commit step.
	root, branch, parent, lane string
	generation                 int
	// rollback is the result of the rollback the attempt started with, nil
	// without one.
	rollback *runmodel.RollbackRecord
	// Assumption approval, for a task under the setting only.
	// assumptions and reviewAssumptions are the lists read from the
	// worker's and the reviewer's verdict lines, nil when no valid list
	// was read; assumptionsCheck what was wrong with the list of a pass
	// (the attempt is then schema_unmet). waitAssumptions: every step
	// passed and an assumption was reported, so the operator decides.
	assumptions, reviewAssumptions *runmodel.AssumptionReport
	assumptionsCheck               *runmodel.AssumptionsCheck
	waitAssumptions                bool
}

// reported is the number of assumptions the worker and the reviewer
// reported in valid lists.
func (v verification) reported() int {
	n := 0
	for _, r := range []*runmodel.AssumptionReport{v.assumptions, v.reviewAssumptions} {
		if r != nil {
			n += len(r.Entries)
		}
	}
	return n
}

// waitCause is why an attempt that ends NeedsHuman waits for a person.
func waitCause(v verification) string {
	switch {
	case v.reviewHuman:
		return runmodel.WaitReview
	case v.waitAssumptions:
		return runmodel.WaitAssumptions
	case v.verdict == runmodel.VerdictHuman:
		return runmodel.WaitAgent
	}
	return runmodel.WaitNoVerdict
}

// checksPassed reports whether every check that ran passed.
func (v verification) checksPassed() bool {
	for _, c := range v.checks {
		if !c.Passed() {
			return false
		}
	}
	return true
}

// verdictOf reads the verdict of an attempt's work. A process that did not
// exit cleanly has no verdict, except that a shell command's non-zero exit
// is its fail verdict. An agent task in VerdictRequired mode must end its
// reply with a verdict line; in VerdictNone mode, and for snapshots from
// before verdicts existed (no mode), a clean exit is a pass.
func verdictOf(t workflow.Task, res executor.Result) (runmodel.Verdict, string) {
	switch res.Outcome {
	case executor.OutcomeSucceeded:
	case executor.OutcomeFailed:
		if !t.Caps().Verdict {
			return runmodel.VerdictFail, ""
		}
		return "", ""
	default:
		return "", ""
	}
	if t.Caps().Verdict && t.Verdict == workflow.VerdictRequired {
		return runmodel.ParseVerdict(res.Agent.Reply)
	}
	return runmodel.VerdictPass, ""
}

// verify runs in the worker goroutine after the work of an attempt ended.
// It judges the attempt in order, stopping at the first step that does not
// pass: the verdict, the result check, the checks in order, the review, the
// capture of outputs. It reads the verdict and, after a
// pass, runs the task's checks in order until one fails. A fail verdict or a failing check makes the attempt a
// failure of class unmet, a declared result that fails its check one of
// class schema_unmet; a check that cannot run is an infrastructure
// error, and a run cancelled during a check cancels the attempt. The
// process outcome of the work itself is otherwise left as it was.
func (w *worker) verify(ctx context.Context, t workflow.Task, req executor.Request, res *executor.Result) verification {
	var v verification
	v.verdict, v.reason = verdictOf(t, *res)
	if res.Outcome != executor.OutcomeSucceeded {
		return v
	}
	// Under assumption approval the verdict line reports the decisions the
	// agent took on its own. After a pass the list is required:
	// a missing or invalid one fails the attempt like a result that fails
	// its check, before anything else is looked at. With a fail or human
	// verdict a valid list is a record and an invalid one is dropped.
	if t.UnderAssumptionApproval() && (v.verdict == runmodel.VerdictPass || v.verdict == runmodel.VerdictFail || v.verdict == runmodel.VerdictHuman) {
		_, _, _, raw := runmodel.ParseVerdictLine(res.Agent.Reply)
		rep, check := runmodel.ReadAssumptions(raw)
		v.assumptions = rep
		if check != nil && v.verdict == runmodel.VerdictPass {
			res.ErrorClass, res.Error = executor.ClassSchemaUnmet, "assumptions: "+check.Reason()
			v.unmet = true
			v.assumptionsCheck = check
			return v
		}
	}
	switch v.verdict {
	case runmodel.VerdictFail:
		res.ErrorClass, res.Error = executor.ClassUnmet, "verdict fail"
		if v.reason != "" {
			res.Error += ": " + v.reason
		}
		return v
	case runmodel.VerdictPass:
	default:
		return v
	}
	// The task's result is read and checked before its checks run: a result
	// that does not match is a failure like a fail verdict.
	// A result that fails its check is class schema_unmet, with
	// the typed record of what the check found; the checks do not run.
	result := ""
	if t.HasResult() {
		raw, rc := readResult(t, *res, req.StdoutPath)
		if rc == nil {
			var err error
			if result, rc, err = checkResult(t, raw); err != nil {
				res.Outcome, res.Error = executor.OutcomeInfraError, err.Error()
				res.FinishedAt = w.clock.Now()
				return v
			}
		}
		if rc != nil {
			res.ErrorClass, res.Error = executor.ClassSchemaUnmet, "result: "+rc.Reason()
			v.unmet = true
			v.resultCheck = rc
			return v
		}
	}
	if len(t.Checks) > 0 {
		v.checks = w.runChecks(ctx, t, req)
		w.writeCheckNotes(t, req, v.checks)
		last := v.checks[len(v.checks)-1]
		switch last.Outcome {
		case executor.OutcomeSucceeded:
		case executor.OutcomeFailed, executor.OutcomeTimeout:
			res.ErrorClass, res.Error = executor.ClassUnmet, checkFailure(last)
		case executor.OutcomeCancelled:
			res.Outcome, res.Error = executor.OutcomeCancelled, fmt.Sprintf("cancelled during check %q", last.Name)
		default:
			res.Outcome, res.Error = executor.OutcomeInfraError, fmt.Sprintf("check %q could not run: %s", last.Name, last.Error)
		}
		res.FinishedAt = w.clock.Now()
	}
	// The review comes after the checks: a reviewer paid to look at work
	// that fails its tests adds nothing.
	if t.Review != nil && res.Outcome == executor.OutcomeSucceeded && v.checksPassed() {
		(&reviewer{w: w, ctx: ctx, t: t, req: req, res: res, v: &v}).run()
	}
	// Outputs are captured only from an attempt that earned its success,
	// from the tree its reviewer saw and left unchanged.
	if t.HasOutputs() && res.Outcome == executor.OutcomeSucceeded && v.checksPassed() && !v.unmet && !v.reviewHuman {
		recs, err := w.captureOutputs(req.WorkDir, req.RunID, t, req.Attempt, result)
		var ce *captureError
		switch {
		case errors.As(err, &ce) && ce.unmet:
			res.ErrorClass, res.Error = executor.ClassUnmet, ce.Error()
			v.unmet = true
		case err != nil:
			res.Outcome, res.Error = executor.OutcomeInfraError, "capture outputs: "+err.Error()
		default:
			v.outputs = &runmodel.AttemptOutputs{N: req.Attempt, Records: recs}
		}
		res.FinishedAt = w.clock.Now()
	}
	// The last step: everything that earns a success passed,
	// and the worker or the reviewer reported an assumption.
	if t.UnderAssumptionApproval() && res.Outcome == executor.OutcomeSucceeded && v.checksPassed() && !v.unmet && !v.reviewHuman &&
		len(v.violations) == 0 && v.reported() > 0 {
		v.waitAssumptions = true
	}
	return v
}

func checkFailure(c runmodel.CheckRecord) string {
	switch {
	case c.Outcome == executor.OutcomeTimeout:
		return fmt.Sprintf("check %q timed out", c.Name)
	case c.ExitCode != nil:
		return fmt.Sprintf("check %q failed (exit code %d)", c.Name, *c.ExitCode)
	}
	return fmt.Sprintf("check %q failed", c.Name)
}

// runChecks runs the checks of an attempt through the shell executor, under
// the same process rules as the task (process group recorded for orphan
// detection, kill grace, environment policy), each bounded by its own
// timeout. It stops after the first check that does not pass. Checks are
// never sandboxed in a run, whatever the attempt's request asks.
func (w *worker) runChecks(ctx context.Context, t workflow.Task, req executor.Request) []runmodel.CheckRecord {
	ex := w.checks
	req.Sandbox = nil
	return rules.CheckLoop(ctx, ex, t.Checks, req, func(c workflow.Check) (string, string) {
		return checkLogPaths(req.RunID, t.ID, req.Attempt, c.Name)
	}, w.stateDir, w.clock.Now, true)
}

// writeCheckNotes copies the output of an attempt's checks into the task's
// notes directory as checks/attempt-<n>.txt, so that a later attempt that
// can read files sees why this one failed. Gogol never reads it back: a
// fresh agent session is told the same from gogol's own records, in the
// earlier-attempts block.
func (w *worker) writeCheckNotes(t workflow.Task, req executor.Request, checks []runmodel.CheckRecord) {
	if req.NotesDir == "" || len(checks) == 0 {
		return
	}
	f, err := openNote(req.NotesDir, "checks", req.Attempt)
	if err != nil {
		w.log.Error("write check notes failed", "task", t.ID, "error", err)
		return
	}
	defer f.Close()
	for _, c := range checks {
		status := "passed"
		if !c.Passed() {
			status = checkFailure(c)
			if c.Outcome != executor.OutcomeFailed && c.Outcome != executor.OutcomeTimeout {
				status = string(c.Outcome)
			}
		}
		fmt.Fprintf(f, "== check %s: %s\n$ %s\n", c.Name, status, c.Command)
		for _, rel := range []string{c.StdoutPath, c.StderrPath} {
			if src, err := os.Open(filepath.Join(w.stateDir, rel)); err == nil {
				_, _ = io.Copy(f, src)
				src.Close()
			}
		}
		fmt.Fprintln(f)
	}
}

// runProbe runs the done_if probe of task t for its probed attempt a, as a
// check runs: the command through the shell executor, in
// the task's working directory, with the task's environment policy, its
// inputs and the GOGOL_* variables of that attempt, bounded by the probe's
// own timeout and never sandboxed. Unlike a check its process group is not
// recorded: there is no open attempt to record it on. Each start writes to
// log files of its own. ctx is the resume's: cancelling it stops the probe,
// whose result is then undetermined. The record returned is not stored.
func (pb *prober) runProbe(ctx context.Context, runID, workDir string, wf *workflow.Workflow, t workflow.Task, a *runmodel.AttemptRecord) runmodel.ProbeRecord {
	now := pb.clock.Now()
	rec := runmodel.ProbeRecord{Command: t.DoneIf.Command, Result: runmodel.ProbeUndetermined, StartedAt: now, FinishedAt: now}
	id, err := newProbeID()
	if err != nil {
		rec.Error = "create the probe's identifier: " + err.Error()
		return rec
	}
	rec.ID = id
	outRel, errRel := probeLogPaths(runID, t.ID, a.N, id)
	req := pb.requests.attemptRequest(runID, workDir, t, a.N, a.Iteration, outRel, errRel)
	req.AttemptID = a.ID
	req.Config = map[string]string{workflow.ConfigCommand: t.DoneIf.Command}
	// A probe is a command of gogol's too: no artifacts, no agent part.
	req.ArtifactDir, req.Agent = "", executor.AgentRequest{}
	if len(t.Inputs) > 0 {
		inputs, _, err := pb.requests.resolveInputs(context.WithoutCancel(ctx), runID, wf, t)
		if err != nil {
			rec.Error = "inputs could not be delivered, so the probe did not run: " + err.Error()
			return rec
		}
		req.Inputs = inputs
	}
	rec.StdoutPath, rec.StderrPath = outRel, errRel
	res := rules.RunCheck(ctx, pb.checks, *t.DoneIf, req, pb.clock.Now)
	rec.Result, rec.Error = probeResult(res)
	rec.ExitCode, rec.StartedAt, rec.FinishedAt = res.ExitCode, res.StartedAt, res.FinishedAt
	return rec
}

func checkLogPaths(runID, taskID string, attempt int, check string) (stdout, stderr string) {
	base := filepath.Join("runs", runID, "logs", fmt.Sprintf("%s.%d.check-%s", taskID, attempt, check))
	return base + ".stdout.log", base + ".stderr.log"
}
