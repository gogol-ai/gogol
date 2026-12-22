//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// attemptView prints what "gogol logs" shows of one attempt: each method
// writes one part of it to out.
type attemptView struct {
	out io.Writer
}

func (e *env) logs(ctx context.Context, args []string) int {
	c := e.newCommand("logs", false)
	av := attemptView{out: e.stdout}
	attempt := c.fs.Int("attempt", 0, "attempt number (default: latest)")
	ofSetup := c.fs.Bool("setup", false, "print the output of the run's last setup (execution.setup), or with a task of the last one in that lane task's checkouts")
	const usage = "logs <run-id> <task-id> [--attempt N] | logs <run-id> [<task-id>] --setup"
	pos, err := parse(c.fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	if err != nil {
		return ExitUsage
	}
	if (*ofSetup && (len(pos) < 1 || len(pos) > 2 || *attempt != 0)) || (!*ofSetup && len(pos) != 2) {
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", usage)
		return ExitUsage
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	if *ofSetup {
		task := ""
		if len(pos) == 2 {
			task = pos[1]
		}
		return e.logsSetup(ctx, s, stateDir, pos[0], task)
	}
	runID, taskID := pos[0], pos[1]
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return e.fail("%v", err)
	}
	atts, a, err := pickAttempt(ctx, s, runID, taskID, *attempt)
	if err != nil {
		return e.fail("%v", err)
	}
	// A verdict that was not a pass is overridden when an operator approves
	// the task: the task's state says so, the attempt does not.
	approved := false
	if a.N == atts[len(atts)-1].N {
		recs, err := s.TaskRuns(ctx, runID)
		if err != nil {
			return e.fail("%v", err)
		}
		for _, r := range recs {
			approved = approved || (r.TaskID == taskID && r.State == runmodel.Succeeded)
		}
	}
	av.printAttemptHeader(run, taskID, a, approved)
	// What the live spend stop recorded of the attempt: its stop and what
	// its meter could not see, whatever the outcome.
	var am runmodel.AttemptMeters
	if evs, err := s.Events(ctx, runID); err == nil {
		am = runmodel.CompletionMeters(evs)[runmodel.AttemptKey{Task: taskID, Attempt: a.N}]
	}
	work, review := engine.CapsUSD(taskDef(run, taskID))
	av.printSpend("", am.SpendStop, am.LiveMeter, work)
	av.printOutcomeNotes(a)
	av.printAssumptions(ctx, s, runID, taskID, a.N)
	av.printRollback(stateDir, a)
	av.printInterruptedRollback(stateDir, a)
	av.printAnchor(a)
	av.printResultCheck(a)
	av.printAttemptFiles(ctx, s, stateDir, a)
	for _, f := range []struct{ name, rel string }{{"stdout", a.StdoutPath}, {"stderr", a.StderrPath}} {
		fmt.Fprintf(e.stdout, "==> %s <==\n", f.name)
		if err := copyLog(e.stdout, stateDir, f.rel); err != nil {
			fmt.Fprintf(e.stdout, "(unavailable: %v)\n", err)
		}
	}
	if a.Truncated {
		fmt.Fprintln(e.stdout, "(output was truncated at the size limit)")
	}
	av.printHistory(ctx, sqliteReader{s}, stateDir, runID, taskID, a)
	checks, err := s.Checks(ctx, a.ID)
	if err != nil {
		return e.fail("%v", err)
	}
	av.printChecks(stateDir, checks)
	if r := a.Review; r != nil {
		av.printReview(stateDir, a.N, *r, run.Replay)
		av.printSpend("review ", am.ReviewSpendStop, am.ReviewLiveMeter, review)
	}
	// The done_if probe recorded on the attempt. A probe belongs
	// to the attempt it asked about, which need not be the last: without
	// --attempt the probe of an earlier attempt is shown as well, so that
	// the plain command always shows what an adoption rests on.
	if a.Probe != nil {
		av.printProbe(stateDir, a)
	} else if *attempt == 0 {
		for i := len(atts) - 1; i >= 0; i-- {
			if atts[i].Probe != nil {
				av.printProbe(stateDir, atts[i])
				break
			}
		}
	}
	return ExitOK
}

// logsStore is what gogol logs reads of a task's attempts, besides what
// printHistory and logsSetup read.
type logsStore interface {
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error)
	Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error)
	Inputs(ctx context.Context, attemptID int64) ([]runmodel.InputRecord, error)
	Outputs(ctx context.Context, attemptID int64) ([]runmodel.OutputRecord, error)
	Artifacts(ctx context.Context, attemptID int64) ([]runmodel.ArtifactRecord, error)
}

// pickAttempt returns the task's attempts and the one asked for: n, or the
// latest when n is 0. The error says what is missing.
func pickAttempt(ctx context.Context, s logsStore, runID, taskID string, n int) ([]runmodel.AttemptRecord, runmodel.AttemptRecord, error) {
	atts, err := s.Attempts(ctx, runID, taskID)
	if err != nil {
		return nil, runmodel.AttemptRecord{}, err
	}
	if len(atts) == 0 {
		if recs, err := s.TaskRuns(ctx, runID); err == nil && !slices.ContainsFunc(recs, func(r runmodel.TaskRecord) bool { return r.TaskID == taskID }) {
			return nil, runmodel.AttemptRecord{}, fmt.Errorf("run %s has no task %q", runID, taskID)
		}
		return nil, runmodel.AttemptRecord{}, fmt.Errorf("task %q has no attempts in run %s (it has not run yet)", taskID, runID)
	}
	a := atts[len(atts)-1]
	if n != 0 {
		found := false
		for _, x := range atts {
			if x.N == n {
				a, found = x, true
			}
		}
		if !found {
			return nil, runmodel.AttemptRecord{}, fmt.Errorf("task %q has no attempt %d", taskID, n)
		}
	}
	return atts, a, nil
}

// printAttemptHeader prints the attempt's outcome line, and its replay,
// sessions, cost and usage.
func (av attemptView) printAttemptHeader(run runmodel.RunRecord, taskID string, a runmodel.AttemptRecord, approved bool) {
	fmt.Fprintf(av.out, "# %s/%s attempt %d: %s\n", run.ID, taskID, a.N, printable(outcomeLabel(a, approved)))
	// A replayed run's agent attempts and reviews are recordings, their costs
	// the recording's (D10).
	costSuffix := ""
	if m := run.Replay; m != nil && taskCaps(run, taskID).Replay {
		fmt.Fprintf(av.out, "# replayed from cassette %s: no agent process ran\n", m.Short())
		costSuffix = replayedCost
	}
	if a.ContinuedSession != "" {
		fmt.Fprintf(av.out, "# continued session: %s\n", printable(a.ContinuedSession))
	}
	if a.SessionID != "" {
		fmt.Fprintf(av.out, "# session: %s\n", printable(a.SessionID))
	}
	if a.CostUSD != nil {
		fmt.Fprintf(av.out, "# cost: %s%s\n", fmtUSD(*a.CostUSD), costSuffix)
	} else if a.CostEstimateMicros != nil {
		fmt.Fprintf(av.out, "# cost: %s%s\n", estimateNote(*a.CostEstimateMicros, taskModel(run, taskID)), costSuffix)
	}
	if a.Usage != nil {
		fmt.Fprintf(av.out, "# usage: %s%s\n", usageLine(a.Usage), costSuffix)
	}
}

// printSpend prints what the live spend stop recorded of the work ("") or
// the review ("review "): its stop against capUSD, what its meter could
// not see, and its measured excess.
func (av attemptView) printSpend(of string, stop *runmodel.SpendStopDetail, meter *runmodel.LiveMeterDetail, capUSD float64) {
	if stop != nil {
		fmt.Fprintf(av.out, "# %sspend stop: %s\n", of, stopText(*stop, capUSD))
	}
	for _, n := range meterNotes(meter) {
		fmt.Fprintf(av.out, "# %slive spend stop: %s\n", of, printable(n))
	}
	if meter != nil && meter.ExcessUSD > 0 {
		fmt.Fprintf(av.out, "# %smeasured excess: %s above its cap (%s), counted before every later start\n", of, money(meter.ExcessUSD), liveEstimateNote)
	}
}

// printOutcomeNotes prints what explains the attempt's outcome: a rate
// limit, refused actions, the verdict and the assumptions check.
func (av attemptView) printOutcomeNotes(a runmodel.AttemptRecord) {
	if a.ErrorClass == executor.ClassRateLimited {
		switch {
		case a.ResetAt == nil:
			fmt.Fprintf(av.out, "# rate limited: no reset time reported\n")
		case a.WaitUntil != nil:
			fmt.Fprintf(av.out, "# rate limited: resets %s, waited until %s\n", fmtWhen(*a.ResetAt), fmtWhen(*a.WaitUntil))
		default:
			fmt.Fprintf(av.out, "# rate limited: resets %s, not waited for\n", fmtWhen(*a.ResetAt))
		}
	}
	for _, d := range a.Denials {
		fmt.Fprintf(av.out, "# permission denied: %s\n", printable(d))
	}
	if a.Verdict != "" {
		v := string(a.Verdict)
		if a.VerdictReason != "" {
			v += ": " + a.VerdictReason
		}
		fmt.Fprintf(av.out, "# verdict: %s\n", printable(v))
	}
	if c := a.AssumptionsCheck; c != nil {
		fmt.Fprintf(av.out, "# assumptions check: %s\n", printable(c.Reason()))
	}
}

// printAssumptions prints every assumption of attempt n in full, with how
// it was decided. The texts are an agent's and an operator's.
func (av attemptView) printAssumptions(ctx context.Context, s logsStore, runID, taskID string, n int) {
	rows, err := s.Assumptions(ctx, runID, taskID)
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.Attempt != n {
			continue
		}
		state := string(r.State)
		switch r.State {
		case runmodel.AssumptionOpen:
			state = "waits for a decision"
		case runmodel.AssumptionUndecided:
			state = "not decided"
		case runmodel.AssumptionRecord:
			state = "recorded, not for decision"
		}
		fmt.Fprintf(av.out, "# assumption %s (%s, %s): %s\n", r.ID, r.Source, state, printable(r.Decision))
		fmt.Fprintf(av.out, "#   reason: %s\n", printable(r.Reason))
		fmt.Fprintf(av.out, "#   impact: %s\n", printable(r.Impact))
		if r.State == runmodel.AssumptionRejected {
			fmt.Fprintf(av.out, "#   answer: %s\n", printable(r.Answer))
		}
	}
}

// printResultCheck prints the attempt's write violations and the check of
// its result.
func (av attemptView) printResultCheck(a runmodel.AttemptRecord) {
	for _, v := range a.Violations {
		fmt.Fprintf(av.out, "# write violation: %s\n", printable(violationLine(v)))
	}
	if rc := a.ResultCheck; rc != nil {
		fmt.Fprintf(av.out, "# result check: %s: %s\n", printable(rc.Kind), printable(rc.Detail))
		for _, v := range rc.Violations {
			fmt.Fprintf(av.out, "# result violation: %s: %s\n", printable(v.Path), printable(v.Rule))
		}
		if rc.More {
			fmt.Fprintf(av.out, "# result violation: [further violations left out]\n")
		}
	}
}

// printAttemptFiles prints the attempt's inputs, its outputs (a result in
// full, clipped) and its artifacts other than logs.
func (av attemptView) printAttemptFiles(ctx context.Context, s logsStore, stateDir string, a runmodel.AttemptRecord) {
	if ins, err := s.Inputs(ctx, a.ID); err == nil {
		for _, in := range ins {
			fmt.Fprintf(av.out, "# input %s: %s attempt %d\n", printable(in.Name), printable(in.ProducerTask), in.ProducerAttempt)
		}
	}
	if outs, err := s.Outputs(ctx, a.ID); err == nil {
		for _, o := range outs {
			path := filepath.Join(stateDir, o.Path)
			if o.Kind == runmodel.OutputResult {
				fmt.Fprintf(av.out, "# result: %s\n", printable(clipResult(o.JSON, path)))
			}
			fmt.Fprintf(av.out, "# output %s: %s (%d bytes, sha256 %s)\n", printable(o.Name), printable(path), o.Size, o.SHA256)
		}
	}
	if arts, err := s.Artifacts(ctx, a.ID); err == nil {
		for _, art := range arts {
			if art.Kind != "log" {
				// "stream_tail" reads "stream tail": the end of a JSON-lines
				// stream whose log was cut.
				fmt.Fprintf(av.out, "# %s: %s\n", strings.ReplaceAll(art.Kind, "_", " "), filepath.Join(stateDir, art.Path))
			}
		}
	}
}

// printChecks prints each check of the attempt with its output.
func (av attemptView) printChecks(stateDir string, checks []runmodel.CheckRecord) {
	for _, c := range checks {
		status := "passed"
		if !c.Passed() {
			status = string(c.Outcome)
			if c.ExitCode != nil {
				status += fmt.Sprintf(", exit code %d", *c.ExitCode)
			}
		}
		fmt.Fprintf(av.out, "==> check %s (%s): %s <==\n", c.Name, status, c.Command)
		for _, rel := range []string{c.StdoutPath, c.StderrPath} {
			if err := copyLog(av.out, stateDir, rel); err != nil {
				fmt.Fprintf(av.out, "(unavailable: %v)\n", err)
			}
		}
	}
}

// printProbe prints the done_if probe recorded on attempt a: a line naming
// the attempt, the result and the command, then the probe's stdout and
// stderr. A probe that was not run has no output.
func (av attemptView) printProbe(stateDir string, a runmodel.AttemptRecord) {
	p := a.Probe
	fmt.Fprintf(av.out, "==> done_if probe of attempt %d: %s: %s <==\n", a.N, printable(probeText(*p)), printable(p.Command))
	for _, rel := range []string{p.StdoutPath, p.StderrPath} {
		if rel == "" {
			continue
		}
		if err := copyLog(av.out, stateDir, rel); err != nil {
			fmt.Fprintf(av.out, "(unavailable: %v)\n", err)
		}
	}
}

// printRollback prints the rollback an attempt started with: what
// it rolled back to which task start, the counts, both tree hashes, the
// changes made after the rolled-back attempt ended and where the evidence
// is; for a failed rollback, why, and each path it could not restore.
func (av attemptView) printRollback(stateDir string, a runmodel.AttemptRecord) {
	r := a.Rollback
	switch {
	case a.RollbackFrom == 0 && r == nil:
		return
	case r == nil:
		fmt.Fprintf(av.out, "# rollback: attempt %d to be rolled back to the task start (no result recorded)\n", a.RollbackFrom)
		return
	}
	// rollback_failed is the interrupted rollback's when that one failed: the
	// loop rollback before it completed.
	interruptedFailed := a.InterruptedRollback != nil && a.InterruptedRollback.Outcome == runmodel.RollbackFailedOutcome
	if a.ErrorClass == executor.ClassRollbackFailed && !interruptedFailed {
		fmt.Fprintf(av.out, "# rollback failed: attempt %d was to be rolled back to the task start (attempt %d): %s\n",
			r.RolledBackAttempt, r.BaseAttempt, printable(a.Error))
		av.printRollbackErrors(r.Errors)
		av.printRollbackEvidence(stateDir, r.Patch, r.Changes)
		return
	}
	between := "unknown"
	if r.BetweenChanged != nil {
		between = fmt.Sprint(*r.BetweenChanged)
	}
	recovered := ""
	if r.Recovered {
		recovered = " (recovered)"
	}
	fmt.Fprintf(av.out, "# rollback: attempt %d rolled back to the task start (attempt %d, tree %s): restored %d, removed %d, dirs %d; "+
		"tree before %s, after %s; changed after attempt %d ended: %s; patch %s (%d bytes), changes %s%s\n",
		r.RolledBackAttempt, r.BaseAttempt, short12(r.BaseTreeSHA256), r.Restored, r.Removed, r.DirsRemoved,
		r.TreeBefore, r.TreeAfter, r.RolledBackAttempt, between, filepath.Join(stateDir, r.Patch), r.PatchBytes,
		filepath.Join(stateDir, r.Changes), recovered)
}

// printRollbackErrors prints each path a rollback could not restore, and
// why.
func (av attemptView) printRollbackErrors(errs []runmodel.RollbackError) {
	for _, x := range errs {
		p := x.Path
		if p == "" {
			p = "(directory)"
		}
		fmt.Fprintf(av.out, "# rollback path: %s: %s\n", printable(p), printable(x.Error))
	}
}

// printRollbackEvidence prints where a rollback's patch and list of changes
// are, if they are still there.
func (av attemptView) printRollbackEvidence(stateDir, patch, changes string) {
	if changes == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(stateDir, changes)); err == nil {
		fmt.Fprintf(av.out, "# rollback evidence: patch %s, changes %s\n", filepath.Join(stateDir, patch), filepath.Join(stateDir, changes))
	}
}

// printInterruptedRollback prints the rollback of an interrupted attempt: its
// outcome, and for a failed one the step, the path
// errors and the paths not restored, as for a loop rollback.
func (av attemptView) printInterruptedRollback(stateDir string, a runmodel.AttemptRecord) {
	r := a.InterruptedRollback
	if r == nil {
		return
	}
	head := ""
	if r.Checkpoint != nil {
		head = " (checkpoint " + short12(r.Checkpoint.Head) + ")"
	}
	switch r.Outcome {
	case "":
		fmt.Fprintf(av.out, "# interrupted rollback: attempt %d to be rolled back to its start%s; pending\n", a.N, head)
	case runmodel.RollbackDone:
		fmt.Fprintf(av.out, "# interrupted rollback: attempt %d rolled back to its start%s: restored %d, removed %d, dirs %d; tree before %s, after %s\n",
			a.N, head, r.Restored, r.Removed, r.DirsRemoved, r.TreeBefore, r.TreeAfter)
	case runmodel.RollbackAbandonedOutcome:
		begun := ""
		if r.RestoreBegun {
			begun = "; the restore had begun, so the tree may be partially restored"
		}
		fmt.Fprintf(av.out, "# interrupted rollback: attempt %d not rolled back: abandoned by --fail%s\n", a.N, begun)
	case runmodel.RollbackFailedOutcome:
		fmt.Fprintf(av.out, "# interrupted rollback failed at %s: attempt %d was to be rolled back to its start%s: %s\n",
			r.FailedStep, a.N, head, printable(r.Error))
		av.printRollbackErrors(r.Errors)
		if len(r.NotRestored) > 0 {
			fmt.Fprintf(av.out, "# rollback not restored: %s\n", printable(strings.Join(r.NotRestored, ", ")))
		}
	}
	av.printRollbackEvidence(stateDir, r.Patch, r.Changes)
}

// printReview prints an attempt's review: what the reviewer
// judged, the tree it was given, where its input and output are, any
// change it made, then its output.
func (av attemptView) printReview(stateDir string, attempt int, r runmodel.ReviewRecord, replay *runmodel.ReplayMarker) {
	costSuffix := ""
	if replay != nil {
		fmt.Fprintf(av.out, "# replayed from cassette %s: no agent process ran (review)\n", replay.Short())
		costSuffix = replayedCost
	}
	what := string(r.Verdict)
	if what == "" {
		what = "no verdict"
	}
	if r.Reason != "" {
		what += ": " + r.Reason
	}
	who := r.Runner
	if r.Model != "" {
		who += " " + r.Model
	}
	fmt.Fprintf(av.out, "# review: %s\n", printable(what))
	outcome := string(r.Outcome)
	if r.ErrorClass != "" {
		outcome += " (" + string(r.ErrorClass) + ")"
	}
	if r.ExitCode != nil {
		outcome += fmt.Sprintf(", exit code %d", *r.ExitCode)
	}
	if r.Error != "" {
		outcome += ": " + r.Error
	}
	fmt.Fprintf(av.out, "# review outcome: %s\n", printable(outcome))
	fmt.Fprintf(av.out, "# review runner: %s\n", printable(who))
	if r.SessionID != "" {
		fmt.Fprintf(av.out, "# review session: %s\n", printable(r.SessionID))
	}
	if r.CostUSD != nil {
		fmt.Fprintf(av.out, "# review cost: %s%s\n", fmtUSD(*r.CostUSD), costSuffix)
	} else if r.CostEstimateMicros != nil {
		fmt.Fprintf(av.out, "# review cost: %s%s\n", estimateNote(*r.CostEstimateMicros, r.Model), costSuffix)
	}
	if r.Usage != nil {
		fmt.Fprintf(av.out, "# review usage: %s%s\n", usageLine(r.Usage), costSuffix)
	}
	fmt.Fprintf(av.out, "# review tree: sha256 %s\n", r.TreeSHA256)
	if r.DiffPath != "" {
		fmt.Fprintf(av.out, "# review diff: %s (%s)\n", filepath.Join(stateDir, r.DiffPath), reviewDiffDetail(attempt, r))
	}
	if r.PromptPath != "" {
		fmt.Fprintf(av.out, "# review prompt: %s\n", filepath.Join(stateDir, r.PromptPath))
	}
	if r.ReplyPath != "" {
		fmt.Fprintf(av.out, "# review reply: %s\n", filepath.Join(stateDir, r.ReplyPath))
	}
	for _, v := range r.Violations {
		fmt.Fprintf(av.out, "# review violation: %s\n", printable(violationLine(v)))
	}
	for _, f := range []struct{ name, rel string }{{"stdout", r.StdoutPath}, {"stderr", r.StderrPath}} {
		if f.rel == "" {
			continue
		}
		fmt.Fprintf(av.out, "==> review %s <==\n", f.name)
		if err := copyLog(av.out, stateDir, f.rel); err != nil {
			fmt.Fprintf(av.out, "(unavailable: %v)\n", err)
		}
	}
}

// outcomeLabel describes how an attempt ended. The process outcome alone
// can mislead: a program that exited 0 can still fail the task through its
// verdict or checks, or leave it waiting for a person.
// approved says the task succeeded with this as its last attempt.
// maxResultShown is how much of a result `logs` prints.
const maxResultShown = 2 << 10

// clipResult is a result's JSON for display: all of it up to 2 KiB, then
// its start and where the whole of it is.
func clipResult(js, path string) string {
	if len(js) <= maxResultShown {
		return js
	}
	n := maxResultShown
	for n > 0 && !utf8.RuneStart(js[n]) {
		n--
	}
	return fmt.Sprintf("%s ... (cut: %d of %d bytes shown; whole result in %s)", js[:n], n, len(js), path)
}

func outcomeLabel(a runmodel.AttemptRecord, approved bool) string {
	if a.Outcome == "" {
		return "in progress"
	}
	label := string(a.Outcome)
	if a.ExitCode != nil {
		label = fmt.Sprintf("%s (exit code %d)", a.Outcome, *a.ExitCode)
	}
	if a.ErrorClass == executor.ClassViolation {
		return label + ": " + violationLabel(a)
	}
	if a.Outcome != executor.OutcomeSucceeded {
		return label
	}
	switch {
	case a.ErrorClass != "":
		return "failed: " + failureDetail(a, workflow.Task{}) + "; the program " + label
	case a.WaitCause == runmodel.WaitAssumptions && !approved:
		return "waits for a decision on its assumptions; the program " + label
	case reviewWaits(a) && approved:
		return fmt.Sprintf("approved by operator (%s); the program %s", a.Error, label)
	case reviewWaits(a):
		return fmt.Sprintf("needs a person (%s); the program %s", a.Error, label)
	case a.Verdict != "" && a.Verdict != runmodel.VerdictPass && approved:
		return fmt.Sprintf("approved by operator (verdict: %s); the program %s", a.Verdict, label)
	case a.Verdict != "" && a.Verdict != runmodel.VerdictPass:
		return fmt.Sprintf("needs a person (verdict: %s); the program %s", a.Verdict, label)
	}
	return label
}

// violationLabel is the class and the number of offending paths of an
// attempt that broke its task's write rules.
func violationLabel(a runmodel.AttemptRecord) string {
	n := len(a.Violations)
	if r := a.Review; n == 0 && r != nil && len(r.Violations) > 0 {
		if len(r.Violations) == 1 {
			return "violation by the reviewer (1 path)"
		}
		return fmt.Sprintf("violation by the reviewer (%d paths)", len(r.Violations))
	}
	switch n {
	case 0:
		return string(executor.ClassViolation)
	case 1:
		return "violation (1 path)"
	}
	return fmt.Sprintf("violation (%d paths)", n)
}

// violationLine says what happened to one path: how it changed, which rule
// it broke and whether it was put back.
func violationLine(v guard.Violation) string {
	rule := "protected"
	switch v.Rule {
	case guard.RuleOutsideWrites:
		rule = "outside writes"
	case guard.RuleReadOnly:
		rule = "changed by the reviewer"
	}
	state := "not restored"
	switch {
	case v.Restored:
		state = "restored"
	case v.Error != "":
		state += " (" + v.Error + ")"
	}
	return fmt.Sprintf("%s: %s, %s, %s", v.Path, v.Change, rule, state)
}

func copyLog(w io.Writer, stateDir, rel string) error {
	// rel comes from our own database; refuse anything that leaves stateDir.
	p := filepath.Join(stateDir, rel)
	if r, err := filepath.Rel(stateDir, p); err != nil || strings.HasPrefix(r, "..") {
		return fmt.Errorf("log path escapes state directory")
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// printAnchor prints an attempt's evidence anchor for logs.
func (av attemptView) printAnchor(a runmodel.AttemptRecord) {
	if a.TreeSHA256 != "" {
		fmt.Fprintf(av.out, "# tree: sha256 %s\n", a.TreeSHA256)
	}
	if a.ApprovedTreeSHA256 != "" {
		fmt.Fprintf(av.out, "# accepted tree: sha256 %s (approved with changes)\n", a.ApprovedTreeSHA256)
	}
	switch {
	case a.CommitSHA == "":
	case a.Outcome == executor.OutcomeUnknown:
		fmt.Fprintf(av.out, "# unrecorded run commit: %s (made before gogol stopped; its evidence was not stored, so it is not adopted)\n", a.CommitSHA)
	case a.CommitNew:
		fmt.Fprintf(av.out, "# commit: %s (made by gogol)\n", a.CommitSHA)
	default:
		fmt.Fprintf(av.out, "# commit: %s (the branch head, which already held this tree)\n", a.CommitSHA)
	}
}

// historyCap is how much of the block and of the failure note logs prints.
const historyCap = 64 << 10

// printHistory prints the earlier-attempts block as the attempt's prompt
// sent it and the attempt's failure note, each when it exists.
// Both are read without following a link; the task may write its notes
// directory.
func (av attemptView) printHistory(ctx context.Context, s runReader, stateDir, runID, taskID string, a runmodel.AttemptRecord) {
	if arts, err := s.Artifacts(ctx, a.ID); err == nil {
		for _, art := range arts {
			if art.Kind != "prompt" {
				continue
			}
			b, _, err := readCapped(filepath.Join(stateDir, art.Path), 4*historyCap)
			if err != nil {
				continue
			}
			if block := engine.DecisionsBlock(string(b)); block != "" {
				fmt.Fprintln(av.out, "==> operator decisions (as sent in the prompt) <==")
				printCapped(av.out, []byte(block+"\n"), false)
			}
			if block := engine.HistoryBlock(string(b)); block != "" {
				fmt.Fprintln(av.out, "==> earlier attempts (as sent in the prompt) <==")
				printCapped(av.out, []byte(block), len(block) > historyCap)
			}
			break
		}
	}
	b, cut, err := readCapped(filepath.Join(stateDir, engine.FailureNotePath(runID, taskID, a.N)), historyCap)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case errors.Is(err, errNotRegular):
		fmt.Fprintln(av.out, "==> failure note <==")
		fmt.Fprintln(av.out, "(the failure note is not a regular file: not shown)")
	case err != nil:
		fmt.Fprintln(av.out, "==> failure note <==")
		fmt.Fprintf(av.out, "(unavailable: %v)\n", err)
	default:
		fmt.Fprintln(av.out, "==> failure note <==")
		printCapped(av.out, b, cut)
	}
}

var errNotRegular = errors.New("not a regular file")

// readCapped reads at most max bytes of a regular file, never through a
// symbolic link; cut says that there was more.
func readCapped(path string, max int) (b []byte, cut bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, false, errNotRegular
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, false, err
	} else if !fi.Mode().IsRegular() {
		return nil, false, errNotRegular
	}
	b, err = io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, false, err
	}
	if len(b) > max {
		return b[:max], true, nil
	}
	return b, false, nil
}

// printCapped prints text line by line with control characters escaped,
// at most historyCap bytes of it.
func printCapped(w io.Writer, b []byte, cut bool) {
	if len(b) > historyCap {
		b, cut = b[:historyCap], true
	}
	for _, l := range strings.SplitAfter(string(b), "\n") {
		if l == "" {
			continue
		}
		fmt.Fprintln(w, printable(strings.TrimSuffix(l, "\n")))
	}
	if cut {
		fmt.Fprintln(w, "(cut at 64 KiB)")
	}
}
