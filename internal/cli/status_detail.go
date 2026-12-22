//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// rateLimitDetail explains a task's rate-limit wait or failure from its last
// attempt: the wait it is in, or the reset it failed for and
// whether that was beyond its max_rate_limit_wait. Empty otherwise.
func rateLimitDetail(t runmodel.TaskRecord, def workflow.Task, last *runmodel.AttemptRecord) string {
	if last == nil || last.ErrorClass != executor.ClassRateLimited {
		return ""
	}
	switch {
	case t.State == runmodel.RetryWaiting && last.WaitUntil != nil:
		return fmt.Sprintf("waiting for rate limit reset until %s (waited %s of %s)",
			fmtWhen(*last.WaitUntil), fmtWait(t.RateLimitWaited), fmtWait(def.MaxRateLimitWait))
	case t.State == runmodel.Failed && last.ResetAt != nil:
		d := "limit resets " + fmtWhen(*last.ResetAt)
		if last.FinishedAt != nil && def.MaxRateLimitWait > 0 &&
			t.RateLimitWaited+last.ResetAt.Add(30*time.Second).Sub(*last.FinishedAt) > def.MaxRateLimitWait {
			d += "; beyond max_rate_limit_wait " + fmtWait(def.MaxRateLimitWait)
		}
		return d
	}
	return ""
}

// budgetLine describes the run budget, e.g.
// "≥ 12.40 spent + 2.00 reserved of 20.00 · agent runs 8/30". It is empty
// for a run without limits. "≥" marks a spent figure that counts an
// attempt without a reported cost at its cap.
func budgetLine(l engine.BudgetLimits, b engine.Budget) string {
	var parts []string
	if l.SpendUSD > 0 {
		lower := ""
		if b.Unknown() {
			lower = "≥ "
		}
		parts = append(parts, fmt.Sprintf("%s%s spent + %s reserved of %s", lower, money(b.Spent()), money(b.Reserved()), money(l.SpendUSD)))
	}
	if l.AgentRuns > 0 {
		parts = append(parts, fmt.Sprintf("agent runs %d/%d", b.AgentRuns(), l.AgentRuns))
	}
	return strings.Join(parts, " · ")
}

// resumeHint is the command that continues a task the run budget refused.
func resumeHint(runID string, t runmodel.TaskRecord) string {
	r := t.Refusal
	if r.Kind == runmodel.RefusedAgentRuns {
		return fmt.Sprintf("gogol resume %s --max-agent-runs <at least %d> --retry %s", runID, r.Used+1, t.TaskID)
	}
	// A measured excess of the live spend stop counts as well.
	need := math.Ceil((r.SpentUSD+r.ReservedUSD+r.ExcessUSD+r.NeededUSD)*100-1e-6) / 100
	return fmt.Sprintf("gogol resume %s --max-spend-usd <at least %s> --retry %s", runID, money(need), t.TaskID)
}

// reviewDetail is the review of a reviewed task's latest finished attempt:
// its verdict, or how the reviewer ended, or "not run" when no
// reviewer ran (the work did not reach it), with the reviewer's runner and model.
func reviewDetail(def workflow.Task, a *runmodel.AttemptRecord) string {
	if def.Review == nil || a == nil {
		return ""
	}
	who, model, what := def.Review.Config[workflow.ConfigRunner], def.Review.Config[workflow.ConfigModel], "not run"
	if r := a.Review; r != nil {
		who, model = r.Runner, r.Model
		switch {
		case len(r.Violations) > 0:
			what = "violation"
		case r.Verdict != "":
			what = string(r.Verdict)
		default:
			what = string(r.Outcome)
		}
	}
	if model != "" {
		who += " " + model
	}
	out := fmt.Sprintf("review %s (%s)", what, who)
	if r := a.Review; r != nil && r.BaseAttempt > 0 && r.ChangedPaths == 0 {
		out += ", empty diff" // the task changed nothing since it started
	}
	return out
}

// reviewDiffDetail is what the review diff of attempt n holds and what it
// is against: since the start of the task, or, for a review
// recorded before bases were stored, since the start of its attempt.
func reviewDiffDetail(n int, r runmodel.ReviewRecord) string {
	if r.BaseAttempt == 0 {
		return fmt.Sprintf("%d paths, %d bytes, since the start of attempt %d", r.ChangedPaths, r.DiffBytes, n)
	}
	tree := r.BaseTreeSHA256
	if len(tree) > 12 {
		tree = tree[:12]
	}
	s := fmt.Sprintf("%d paths, %d bytes, since task start (attempt %d, tree %s); this attempt changed %d",
		r.ChangedPaths, r.DiffBytes, r.BaseAttempt, tree, r.AttemptChangedPaths)
	switch b := r.BetweenChangedPaths; {
	case b == nil:
		s += "; changed between attempts: unknown"
	case *b > 0:
		s += fmt.Sprintf("; changed between attempts, not by it: %d", *b)
	}
	if r.ChangedPaths == 0 {
		s += "; empty diff"
	}
	return s
}

// waitingTask is a task that waits for a person, as the report states it.
type waitingTask struct {
	task, line string
	// under: the task is under assumption approval, so it is not approved.
	under bool
	// open are the assumptions it waits for a decision on, if that is what
	// it waits for.
	open []runmodel.Assumption
}

// openAssumptions are the assumptions of the attempt that wait for a
// decision.
func openAssumptions(rows []runmodel.Assumption, attempt int) []runmodel.Assumption {
	var out []runmodel.Assumption
	for _, r := range rows {
		if r.Attempt == attempt && r.State == runmodel.AssumptionOpen {
			out = append(out, r)
		}
	}
	return out
}

// acceptedIn counts the accepted assumptions of the attempt, or 0 when one
// of its assumptions was not accepted.
func acceptedIn(rows []runmodel.Assumption, attempt int) int {
	n := 0
	for _, r := range rows {
		if r.Attempt != attempt || r.State == runmodel.AssumptionRecord {
			continue
		}
		if r.State != runmodel.AssumptionAccepted {
			return 0
		}
		n++
	}
	return n
}

// assumptionCounts says how the assumptions of a task were decided:
// "assumptions: 2 accepted, 1 rejected, 1 not decided". Those of the last
// attempt of a succeeded task are left to its evidence, and those that
// still wait to the list under the table; it is empty when nothing is left
// to say.
func assumptionCounts(rows []runmodel.Assumption, state runmodel.TaskState, last int) string {
	var accepted, rejected, undecided int
	for _, r := range rows {
		if state == runmodel.Succeeded && r.Attempt == last && acceptedIn(rows, last) > 0 {
			continue
		}
		switch r.State {
		case runmodel.AssumptionAccepted:
			accepted++
		case runmodel.AssumptionRejected:
			rejected++
		case runmodel.AssumptionUndecided:
			undecided++
		}
	}
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{accepted, "accepted"}, {rejected, "rejected"}, {undecided, "not decided"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "assumptions: " + strings.Join(parts, ", ")
}

// reviewWaits reports whether an attempt waits for a person because of its
// review rather than its work's verdict.
func reviewWaits(a runmodel.AttemptRecord) bool {
	return a.Review != nil && a.Review.Verdict != runmodel.VerdictPass && a.Verdict == runmodel.VerdictPass &&
		a.ErrorClass == "" && a.Error != ""
}

// waitingReason says why a task waits for a person.
func waitingReason(a runmodel.AttemptRecord) string {
	if reviewWaits(a) {
		return a.Error // "review: ...", "review gave no verdict", ...
	}
	switch a.Verdict {
	case runmodel.VerdictHuman:
		if a.VerdictReason != "" {
			return "agent asks for a person: " + a.VerdictReason
		}
		return "agent asks for a person"
	case runmodel.VerdictInvalid:
		return "the reply's last line is not a valid verdict"
	}
	return "no verdict on the last line of the reply"
}

// probeText is the result of a done_if probe for a person: "done",
// "not done", or "no answer" with the reason (how the probe ended, or why
// it did not run). The reason may hold text a program produced; the caller
// escapes it.
func probeText(p runmodel.ProbeRecord) string {
	switch p.Result {
	case runmodel.ProbeDone:
		return "done"
	case runmodel.ProbeNotDone:
		return "not done"
	}
	if p.Error == "" {
		return "no answer"
	}
	return "no answer (" + p.Error + ")"
}

// adoptedAttempt is the attempt a Succeeded task was adopted from by its
// done_if probe, nil when the task succeeded in the ordinary way: the
// attempt its probe is about, still of unknown outcome, with a probe that
// answered done.
func adoptedAttempt(def workflow.Task, state runmodel.TaskState, atts []runmodel.AttemptRecord) *runmodel.AttemptRecord {
	if def.DoneIf == nil || state != runmodel.Succeeded {
		return nil
	}
	a := runmodel.ProbedAttempt(atts)
	if !probeAdopted(a) {
		return nil
	}
	return a
}

func probeAdopted(a *runmodel.AttemptRecord) bool {
	return a != nil && a.Outcome == executor.OutcomeUnknown && a.Probe != nil && a.Probe.Result == runmodel.ProbeDone
}

// evidence summarizes why a task succeeded: its verdict and its checks, or
// the operator's approval of a verdict that was not a pass.
func evidence(a runmodel.AttemptRecord, checks []runmodel.CheckRecord, hasChecks bool) string {
	if a.Verdict == "" {
		return ""
	}
	if reviewWaits(a) {
		return "approved by operator (" + a.Error + ")"
	}
	if a.Verdict != runmodel.VerdictPass {
		d := "approved by operator (verdict: " + string(a.Verdict) + ")"
		if hasChecks && len(checks) == 0 {
			d += "; checks not run" // they run only after a pass verdict
		}
		return d
	}
	d := "verdict pass"
	if a.VerdictReason != "" {
		d += " (" + a.VerdictReason + ")"
	}
	if n := len(checks); n > 0 {
		names := make([]string, n)
		for i, c := range checks {
			names[i] = c.Name
		}
		d += fmt.Sprintf("; checks %d/%d passed: %s", n, n, strings.Join(names, ", "))
	}
	return d
}

// failureDetail explains a failed or cancelled task from its last attempt.
func failureDetail(a runmodel.AttemptRecord, def workflow.Task) string {
	if a.ErrorClass == executor.ClassViolation {
		return violationLabel(a)
	}
	if a.Outcome == executor.OutcomeSucceeded {
		// The work ran; the evidence failed it (verdict, check or operator).
		switch {
		case a.AssumptionsCheck != nil:
			// From the record, never from the error text.
			return string(a.ErrorClass) + ": assumptions: " + a.AssumptionsCheck.Reason()
		case a.Error != "":
			return string(a.ErrorClass) + ": " + a.Error
		case a.Verdict != runmodel.VerdictPass && a.Verdict != "":
			return string(a.ErrorClass) + ": rejected by operator (verdict: " + string(a.Verdict) + ")"
		}
		return string(a.ErrorClass)
	}
	if a.Outcome == executor.OutcomeCancelled {
		return "cancelled while running" // the error is only the Go context's
	}
	if a.Outcome == executor.OutcomeTimeout && a.ErrorClass == executor.ClassStalled {
		// From the class and the snapshot, never from the error text.
		if def.StallTimeout > 0 {
			return "stalled: no output for " + def.StallTimeout.String() + " (stall_timeout)"
		}
		return "stalled (stall_timeout)"
	}
	if a.Outcome == executor.OutcomeTimeout && (a.Error == "" || a.Error == context.DeadlineExceeded.Error()) {
		// Stored by earlier versions as the Go context's error.
		if def.Timeout > 0 {
			return "timed out after " + def.Timeout.String()
		}
		return "timed out"
	}
	detail := string(a.Outcome)
	if a.ErrorClass != "" {
		detail += " (" + string(a.ErrorClass) + ")"
	}
	if a.ExitCode != nil {
		detail += fmt.Sprintf(", exit code %d", *a.ExitCode)
	}
	// A shell exit code speaks for itself; an agent's own error message is
	// worth showing even with an exit code.
	if a.Error != "" && (a.ExitCode == nil || def.Caps().Runner) {
		detail += ": " + a.Error
	}
	return detail
}

// taskAttemptsCell shows a task's attempts: against max_attempts, or, for a
// loop task, whose max_attempts applies within each iteration, as a count.
func taskAttemptsCell(n int, def workflow.Task) string {
	if def.Iterations() > 1 {
		return fmt.Sprint(n)
	}
	return attemptsCell(n, def.MaxAttempts)
}

// endedIteration reports whether a finished attempt of a loop task ended
// its iteration (class unmet or schema_unmet), so that the next attempt
// starts a new one.
func endedIteration(def workflow.Task, a *runmodel.AttemptRecord) bool {
	return def.Iterations() > 1 && a != nil && a.ErrorClass.EndsIteration()
}

// loopDetail shows where a loop task stands: "iteration k/N" for the
// current (or next) iteration, or, once its iterations ran out, how many
// it used, marked "continued" when the latest attempt continued the
// previous iteration's agent session, and saying when the last iteration
// ended on a result that failed its check. Empty for tasks that do not
// loop.
func loopDetail(def workflow.Task, state runmodel.TaskState, atts []runmodel.AttemptRecord) string {
	n := def.Iterations()
	if n <= 1 {
		return ""
	}
	if len(atts) == 0 {
		return fmt.Sprintf("iteration 1/%d", n)
	}
	last := atts[len(atts)-1]
	k := max(last.Iteration, 1)
	continued := ""
	if last.ContinuedSession != "" {
		continued = ", continued"
	}
	if last.RollbackFrom > 0 {
		// The latest attempt started from the task start.
		continued += ", rolled back"
	}
	if state == runmodel.Failed && last.ErrorClass.EndsIteration() {
		why := ""
		if last.ErrorClass == executor.ClassSchemaUnmet {
			why = ", " + resultFailure(last.ResultCheck)
			if last.AssumptionsCheck != nil {
				why = ", assumptions list missing or invalid"
			}
		}
		return fmt.Sprintf("failed after %d of %d iterations%s%s", k, n, continued, why)
	}
	if (state == runmodel.Pending || state == runmodel.RetryWaiting) && last.Outcome != "" && last.ErrorClass.EndsIteration() {
		return fmt.Sprintf("iteration %d/%d", k+1, n) // the next attempt starts the next iteration
	}
	return fmt.Sprintf("iteration %d/%d%s", k, n, continued)
}

// resultFailure names how a result failed its check, from the attempt's
// record; an attempt without one reads as a mismatch.
func resultFailure(rc *runmodel.ResultCheck) string {
	if rc != nil {
		switch rc.Kind {
		case runmodel.ResultMissing:
			return "result missing"
		case runmodel.ResultTooLarge:
			return "result too large"
		case runmodel.ResultInvalidJSON:
			return "result not valid JSON"
		}
	}
	return "result did not match its schema"
}

// attemptsCell shows attempts used against max_attempts. Operator retries
// (resume --retry) may go beyond the maximum; that is shown as such rather
// than as an impossible "2/1".
// rateLimitHint is a task failed for a rate limit and when its limit resets.
type rateLimitHint struct {
	task  string
	reset time.Time
}

// agentAttemptsCell is taskAttemptsCell for an agent task: attempts after
// which gogol waited for a rate-limit reset are not counted against
// max_attempts and are shown apart, e.g. "1/1 +1 waited"; so
// are attempts that ended in their lane's setup, "0/1 +1 setup failed".
func agentAttemptsCell(atts []runmodel.AttemptRecord, def workflow.Task) string {
	waited, unprepared := 0, 0
	for _, a := range atts {
		switch {
		case a.Waited():
			waited++
		case a.Uncounted():
			unprepared++
		}
	}
	cell := taskAttemptsCell(len(atts)-waited-unprepared, def)
	if waited > 0 {
		cell += fmt.Sprintf(" +%d waited", waited)
	}
	if unprepared > 0 {
		cell += fmt.Sprintf(" +%d setup failed", unprepared)
	}
	return cell
}

func attemptsCell(n, max int) string {
	if n <= max {
		return fmt.Sprintf("%d/%d", n, max)
	}
	return fmt.Sprintf("%d (max %d)", n, max)
}

// deniedSummary names the refused actions of an attempt, briefly: the
// full list is in gogol logs.
func deniedSummary(denials []string) string {
	const shown = 2
	first := denials
	if len(first) > shown {
		first = first[:shown]
	}
	parts := make([]string, len(first))
	for i, d := range first {
		parts[i] = clipText(d, 40)
	}
	total := len(denials)
	var more int
	// Only gogol's own marker, which ends a full list, counts: an
	// entry of the agent's could read the same.
	if _, err := fmt.Sscanf(denials[len(denials)-1], "... and %d more", &more); err == nil && len(denials) == runner.MaxDenials {
		total += more - 1 // the last entry stands for the rest
	}
	s := fmt.Sprintf("%d denied: %s", total, strings.Join(parts, "; "))
	if len(denials) > shown {
		s += "; ..."
	}
	return s
}

// awaitedUpstream finds a task the given dependencies wait on, directly or
// through their own dependencies, that needs a person's decision: a task
// that needs a person, or one interrupted with its outcome unknown.
func awaitedUpstream(wf *workflow.Workflow, state map[string]runmodel.TaskState, deps []string, seen map[string]bool) (string, string) {
	for _, d := range deps {
		if seen[d] {
			continue
		}
		seen[d] = true
		switch state[d] {
		case runmodel.NeedsHuman:
			return d, "needs a person"
		case runmodel.Interrupted:
			return d, "interrupted, needs a decision"
		case runmodel.Pending:
			if def, ok := wf.Task(d); ok {
				if u, st := awaitedUpstream(wf, state, def.DependsOn, seen); u != "" {
					return u, st
				}
			}
		}
	}
	return "", ""
}

// triggerStart is the trigger-rule detail of a task.running event: the
// dependency states the attempt started on and whether the run was being
// cancelled.
type triggerStart struct {
	Rule       string            `json:"trigger_rule"`
	Deps       map[string]string `json:"dependencies"`
	Cancelling bool              `json:"cancelling"`
}

// triggerStarts returns the trigger-rule detail of each task's latest
// task.running event that has one.
func triggerStarts(evs []runmodel.EventRecord) map[string]triggerStart {
	out := map[string]triggerStart{}
	for _, ev := range evs {
		if ev.Type != "task.running" || ev.TaskID == "" {
			continue
		}
		var ts triggerStart
		if json.Unmarshal([]byte(ev.Payload), &ts) != nil || ts.Rule == "" {
			delete(out, ev.TaskID)
			continue
		}
		out[ev.TaskID] = ts
	}
	return out
}

// triggerDetail marks a task with trigger rule all_done or always_run and,
// once it ran, says what it ran after: the dependencies that had not
// succeeded, and whether the run was being cancelled. Empty for a task
// with the default rule.
func triggerDetail(def workflow.Task, start triggerStart, ran bool) string {
	if def.Rule() != workflow.TriggerAllDone {
		return ""
	}
	label := workflow.TriggerAllDone
	if def.AlwaysRun {
		label = "always_run"
	}
	if !ran || start.Rule == "" {
		return label
	}
	var after []string
	for _, d := range def.DependsOn {
		if st, ok := start.Deps[d]; ok && st != string(runmodel.Succeeded) {
			after = append(after, d+" "+st)
		}
	}
	switch {
	case start.Cancelling && len(after) > 0:
		return label + ": ran during the cancellation, after " + strings.Join(after, ", ")
	case start.Cancelling:
		return label + ": ran during the cancellation"
	case len(after) > 0:
		return label + ": ran after " + strings.Join(after, ", ")
	}
	return label
}

// anchorState is what status needs to show evidence anchors:
// the current tree hash, computed once and only for a NeedsHuman task with
// an anchor.
type anchorState struct {
	stateDir string
	scanned  bool
	current  string
}

// currentTree is the hash of the run's working directory now, "" when it
// cannot be computed.
func (a *anchorState) currentTree(ctx context.Context, workDir string) string {
	if !a.scanned {
		a.scanned = true
		if guard.CheckWorkTree(ctx, workDir) == nil {
			if snap, err := guard.Scan(ctx, workDir, a.stateDir); err == nil {
				a.current = snap.Hash()
			}
		}
	}
	return a.current
}

// anchorDetail is the evidence anchor of a task's latest attempt for
// status: where a Succeeded task was verified (its run commit, or its tree
// hash, and the tree an operator accepted with changes), and the tree a
// NeedsHuman task was judged on, with "tree changed" when the working
// directory no longer holds it.
func anchorDetail(ctx context.Context, st *anchorState, run runmodel.RunRecord, state runmodel.TaskState, a *runmodel.AttemptRecord) string {
	if a == nil {
		return ""
	}
	switch state {
	case runmodel.Succeeded:
		detail := ""
		switch {
		case a.CommitSHA != "":
			detail = "verified at " + short12(a.CommitSHA)
			if wt := run.Worktree; run.RunCommits && wt != nil {
				if _, err := os.Stat(wt.Root); err == nil {
					if in, err := worktree.IsAncestor(ctx, wt.Root, a.CommitSHA, "refs/heads/"+wt.Branch); err == nil && !in {
						detail += " (not on branch " + wt.Branch + ")"
					}
				}
			}
		case a.TreeSHA256 != "":
			detail = "verified at tree " + short12(a.TreeSHA256)
		}
		if a.ApprovedTreeSHA256 != "" {
			detail = joinDetail(detail, "accepted tree "+short12(a.ApprovedTreeSHA256))
		}
		return detail
	case runmodel.NeedsHuman:
		if a.TreeSHA256 == "" {
			return ""
		}
		detail := "judged at tree " + short12(a.TreeSHA256)
		if cur := st.currentTree(ctx, run.WorkDir); cur != "" && cur != a.TreeSHA256 {
			detail += ", tree changed"
		}
		return detail
	}
	return ""
}
