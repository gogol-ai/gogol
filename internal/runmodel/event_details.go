package runmodel

import (
	"math"
	"time"
)

// The payloads of the events a store appends with a change it applies. What
// an event says is decided here; the store adds only what it alone knows
// (the number of the attempt it started, an intent's sequence number),
// passed as an argument, and serializes the result. The journal is a hash
// chain over the serialized payloads, so a key, a value's type or its
// rounding is part of the stored format.

// eventTimeLayout is how a payload of a transition writes a time: UTC with
// nine decimals.
const eventTimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func eventTime(t time.Time) string { return t.UTC().Format(eventTimeLayout) }

// RunCreatedDetail is the payload of run.created.
func RunCreatedDetail(r NewRun) map[string]any {
	m := map[string]any{"workflow": r.Name, "sha256": r.SHA256}
	// Where the workflow was read from: gogol verify reads its
	// trusted definitions from that file in the base commit.
	if r.WorkflowFile != "" {
		m["workflow_file"] = r.WorkflowFile
	}
	if r.WorkflowFileSHA256 != "" {
		m["workflow_file_sha256"] = r.WorkflowFileSHA256
	}
	if r.Replay != nil {
		// The same object as the stored marker; a real run's
		// event has no such key.
		m["replay"] = map[string]any{"cassette": r.Replay.Cassette, "source_run": r.Replay.SourceRun,
			"allow_prompt_drift": r.Replay.AllowPromptDrift}
	}
	return m
}

// TransitionDetail is the payload of t's event. started is the number the
// store gave the attempt t starts; it is not used when t starts none. The
// caller's keys (t.Detail) replace the states, and are replaced by what t
// itself records.
func TransitionDetail(t Transition, started int) map[string]any {
	m := map[string]any{"from": string(t.From), "to": string(t.To)}
	for k, v := range t.Detail {
		m[k] = v
	}
	if t.Task.Refusal != nil {
		m["refusal"] = t.Task.Refusal
	}
	if t.StartAttempt != nil {
		addStart(m, started, t.StartAttempt)
	}
	if t.FinishAttempt != nil {
		addFinish(m, t.FinishAttempt)
	}
	if o := t.Attempts.Outputs; o != nil && len(o.Records) > 0 {
		outputs := make([]map[string]any, 0, len(o.Records))
		for _, r := range o.Records {
			outputs = append(outputs, map[string]any{"name": r.Name, "kind": r.Kind, "size": r.Size, "sha256": r.SHA256})
		}
		m["outputs"] = outputs
	}
	if c := t.Attempts.Class; c != nil {
		m["error_class"] = string(c.Class)
	}
	return m
}

// addStart adds what the event says of attempt n's start.
func addStart(m map[string]any, n int, a *AttemptStart) {
	m["attempt"] = n
	if len(a.Inputs) > 0 {
		inputs := map[string]any{}
		for _, in := range a.Inputs {
			inputs[in.Name] = in.ProducerAttemptID
		}
		m["inputs"] = inputs
	}
	if a.Iteration > 1 {
		m["iteration"] = a.Iteration
	}
	if a.ContinuedSession != "" {
		m["continued_session"] = a.ContinuedSession
	}
	if a.RollbackFrom > 0 {
		m["rollback_from"] = a.RollbackFrom
	}
	if a.RollbackEligible {
		m["rollback_eligible"] = true
	}
}

// addFinish adds what the event says of attempt f.N's end.
func addFinish(m map[string]any, f *AttemptFinish) {
	m["attempt"] = f.N
	m["outcome"] = string(f.Outcome)
	if f.ExitCode != nil {
		m["exit_code"] = *f.ExitCode
	}
	if f.ErrorClass != "" {
		m["error_class"] = string(f.ErrorClass)
	}
	if f.ErrorClass == ClassStalled {
		// The supervisor's measurement, in seconds.
		m["stall_timeout"] = f.StallTimeout.Seconds()
		m["silence"] = math.Round(f.Silence.Seconds()*1000) / 1000
	}
	if f.ResetAt != nil {
		m["rate_limit_reset_at"] = eventTime(*f.ResetAt)
	}
	if f.WaitUntil != nil {
		m["wait_until"] = eventTime(*f.WaitUntil)
	}
	addEvidence(m, f)
	addAssumptions(m, f)
	if f.Review != nil {
		addReview(m, f.Review)
	}
	addAnchor(m, f)
	addSpending(m, workSpending, f.CostUSD, f.Usage, f.CostEstimateMicros, f.SpendStop, f.LiveMeter)
}

// addEvidence adds the attempt's verdict and checks, what it broke, and the
// rollback it started with.
func addEvidence(m map[string]any, f *AttemptFinish) {
	if f.Verdict != "" {
		m["verdict"] = string(f.Verdict)
		if f.VerdictReason != "" {
			m["verdict_reason"] = f.VerdictReason
		}
	}
	if len(f.Checks) > 0 {
		checks := make([]map[string]any, 0, len(f.Checks))
		for _, c := range f.Checks {
			d := map[string]any{"name": c.Name, "outcome": string(c.Outcome)}
			if c.ExitCode != nil {
				d["exit_code"] = *c.ExitCode
			}
			checks = append(checks, d)
		}
		m["checks"] = checks
	}
	if f.ResultCheck != nil {
		m["result_violations"] = len(f.ResultCheck.Violations)
	}
	if len(f.Violations) > 0 {
		m["violations"] = len(f.Violations)
	}
	if f.Rollback != nil {
		m["rollback"] = rollbackSummary(f.Rollback)
	}
}

// rollbackSummary is what the finishing event of an attempt says about the
// rollback it started with; the full record is stored with the
// attempt.
func rollbackSummary(r *RollbackRecord) map[string]any {
	m := map[string]any{"rolled_back_attempt": r.RolledBackAttempt, "base_attempt": r.BaseAttempt,
		"tree_before": r.TreeBefore, "tree_after": r.TreeAfter, "restored": r.Restored, "removed": r.Removed}
	if len(r.Errors) > 0 {
		m["errors"] = len(r.Errors)
	}
	return m
}

// addAssumptions adds the cause of the attempt's wait, the finding of the
// worker's list, and the reported assumptions by identifier and hash.
func addAssumptions(m map[string]any, f *AttemptFinish) {
	if f.WaitCause != "" {
		m["cause"] = f.WaitCause
	}
	if f.AssumptionsCheck != nil {
		m["assumptions_check"] = f.AssumptionsCheck.Kind
	}
	for _, r := range []struct {
		key, source string
		report      *AssumptionReport
	}{
		{"assumptions", AssumptionWorker, f.Assumptions},
		{"review_assumptions", AssumptionReviewer, f.ReviewAssumptions},
	} {
		if r.report == nil {
			continue
		}
		listed := []map[string]any{} // an empty report is an empty list, not a missing key
		for _, a := range r.report.Assumptions(r.source, f.N) {
			listed = append(listed, map[string]any{"id": a.ID, "sha256": a.SHA256})
		}
		m[r.key] = listed
	}
}

// addReview adds the summary of the attempt's review.
func addReview(m map[string]any, r *ReviewRecord) {
	if r.Verdict != "" {
		m["review_verdict"] = string(r.Verdict)
	} else {
		m["review_outcome"] = string(r.Outcome)
	}
	m["tree_sha256"] = r.TreeSHA256
	if r.BaseAttempt > 0 {
		m["review_base_attempt"] = r.BaseAttempt
		m["review_base_tree_sha256"] = r.BaseTreeSHA256
	}
	if len(r.Violations) > 0 {
		m["review_violations"] = len(r.Violations)
	}
	addSpending(m, reviewSpending, r.CostUSD, r.Usage, r.CostEstimateMicros, r.SpendStop, r.LiveMeter)
}

// addAnchor adds the attempt's evidence anchor. It comes after
// the review, whose tree it replaces; for a reviewed pass they are equal.
func addAnchor(m map[string]any, f *AttemptFinish) {
	if f.TreeSHA256 != "" {
		m["tree_sha256"] = f.TreeSHA256
	}
	if f.CommitSHA != "" {
		if f.UnrecordedCommit {
			m["unrecorded_commit"] = f.CommitSHA
		} else {
			m["commit"] = f.CommitSHA
			m["commit_new"] = f.CommitNew
		}
	}
	if f.PreviousCommitMissing != "" {
		m["previous_commit_missing"] = f.PreviousCommitMissing
	}
}

// spendingKeys are the keys of one agent run's spending. Usage and the
// estimate have keys of their own, never the cost's, which keeps meaning
// "reported".
type spendingKeys struct{ cost, usage, estimate, stop, meter string }

var (
	workSpending   = spendingKeys{"cost_usd", "usage", "cost_estimate_usd", EventSpendStop, EventLiveMeter}
	reviewSpending = spendingKeys{"review_cost_usd", "review_usage", "review_cost_estimate_usd", EventReviewSpendStop, EventReviewLiveMeter}
)

// addSpending adds what an agent run cost and used. The live spend stop (a
// stop, the meter's notes and excess) is only in the event: the run's
// measured excess is derived from the events.
func addSpending(m map[string]any, k spendingKeys, cost *float64, u *Usage, estimate *int64, stop *SpendStop, meter *LiveMeter) {
	if cost != nil {
		m[k.cost] = *cost
	}
	if u != nil {
		m[k.usage] = usageDetail(*u)
	}
	if estimate != nil {
		m[k.estimate] = usdOf(*estimate)
	}
	if d := NewSpendStopDetail(stop); d != nil {
		m[k.stop] = d
	}
	if d := NewLiveMeterDetail(meter); d != nil {
		m[k.meter] = d
	}
}

// usageDetail is the usage in an event's payload: the known counts only.
func usageDetail(u Usage) map[string]any {
	m := map[string]any{}
	for k, v := range map[string]*int64{"input": u.Input, "cache_read": u.CacheRead, "cache_write": u.CacheWrite,
		"output": u.Output, "reasoning": u.Reasoning} {
		if v != nil {
			m[k] = *v
		}
	}
	return m
}

// RollbackOutcomeDetail is the payload of the event that ends an
// interrupted attempt's rollback: o's keys, the attempt, the
// cause, and the sequence number of the rollback's intent, 0 without one.
func RollbackOutcomeDetail(o RollbackOutcome, intentSeq int64) map[string]any {
	m := map[string]any{}
	for k, v := range o.Detail {
		m[k] = v
	}
	m["attempt"], m["intent_seq"], m["cause"] = o.N, intentSeq, RollbackCauseInterrupted
	return m
}

// TreeExpectedDetail is the payload of run.tree_expected.
func TreeExpectedDetail(e ExpectedTree) map[string]any {
	return map[string]any{"tree_sha256": e.TreeSHA256, "tip": e.Tip}
}

// HaltDetail is the payload of run.halted and run.halt_cleared.
func HaltDetail(h Halt) map[string]any {
	return map[string]any{"reason": h.Reason, "task": h.Task}
}
