package engine

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// judgementOf is the judgement of wr, made at at.
func judgementOf(wr workerResult, at time.Time) rules.Judgement {
	res := wr.res
	res.Agent.Reply = ""
	v := wr.v
	return rules.Judgement{
		Version: rules.JudgementVersion, Task: wr.task, Attempt: wr.attempt, JudgedAt: at,
		Result: res, GrantUnused: wr.grantUnused,
		Evidence: rules.JudgedEvidence{
			Verdict: v.verdict, Reason: v.reason, Checks: v.checks, Violations: v.violations, Unmet: v.unmet,
			ResultCheck: v.resultCheck, Outputs: v.outputs, Review: v.review, ReviewHuman: v.reviewHuman,
			Rollback: v.rollback, Assumptions: v.assumptions, ReviewAssumptions: v.reviewAssumptions,
			AssumptionsCheck: v.assumptionsCheck, WaitAssumptions: v.waitAssumptions, PreviousMissing: v.previousMissing,
		},
		Anchor: rules.JudgedAnchor{
			Tree: v.tree, Root: v.root, Branch: v.branch, Parent: v.parent, Commit: v.commit,
			Unchanged: v.commit != "" && !v.commitNew, Lane: v.lane, Generation: v.generation,
		},
	}
}

// resultOf rebuilds the result the judgement j was made from, as the
// finish reads it. attemptID is the attempt's stored id.
func resultOf(j rules.Judgement, attemptID int64) workerResult {
	ev, a := j.Evidence, j.Anchor
	return workerResult{
		task: j.Task, attempt: j.Attempt, res: j.Result, grantUnused: j.GrantUnused, attemptID: attemptID,
		v: verification{
			verdict: ev.Verdict, reason: ev.Reason, checks: ev.Checks, violations: ev.Violations, unmet: ev.Unmet,
			resultCheck: ev.ResultCheck, outputs: ev.Outputs, review: ev.Review, reviewHuman: ev.ReviewHuman,
			rollback: ev.Rollback, assumptions: ev.Assumptions, reviewAssumptions: ev.ReviewAssumptions,
			assumptionsCheck: ev.AssumptionsCheck, waitAssumptions: ev.WaitAssumptions, previousMissing: ev.PreviousMissing,
			tree: a.Tree, commit: a.Commit, commitNew: a.Commit != "" && !a.Unchanged,
			root: a.Root, branch: a.Branch, parent: a.Parent, lane: a.Lane, generation: a.Generation,
		},
	}
}

// markProtocol appends run.protocol with judgement 1 to the run's journal
// unless it has one: from there on, every attempt whose worker returns is
// judged, which is how verify tells such attempts from earlier ones.
func (c *coordinator) markProtocol(ctx context.Context, runID string) error {
	if _, ok, err := c.store.LastEvent(ctx, runID, runmodel.EventProtocol); err != nil || ok {
		return err
	}
	return c.store.AppendRunEvent(ctx, runID, runmodel.EventProtocol, map[string]any{"judgement": rules.JudgementVersion}, c.clock.Now())
}

// judgedOutcome is what the judgement says the attempt earned, for the
// task.judged event: the state its evidence makes it, or its outcome.
func judgedOutcome(wr workerResult) string {
	if s := evidenceState(wr.res, wr.v); s != "" {
		return string(s)
	}
	return string(wr.res.Outcome)
}

// judgedDetail is the task.judged event's detail.
func judgedDetail(j rules.Judgement, sum string, wr workerResult) map[string]any {
	d := map[string]any{"attempt": j.Attempt, "judged_outcome": judgedOutcome(wr), "record_sha256": sum}
	if j.Anchor.Tree != "" {
		d["tree_sha256"] = j.Anchor.Tree
	}
	if j.Anchor.Publishes() {
		d["commit"], d["parent"], d["unchanged"] = j.Anchor.Commit, j.Anchor.Parent, j.Anchor.Unchanged
	}
	return d
}

// finishMode is how finish ends an attempt beyond its result.
type finishMode struct {
	// sum is the record_sha256 of the attempt's judgement; "" when it has
	// none. A judged attempt is never finished as anything but its
	// judgement says.
	sum string
	// judgedAt is when the judgement was made: decisions on elapsed time
	// are made at it. Zero: at the clock's time.
	judgedAt time.Time
	// notJudged: the judgement could not be stored.
	notJudged bool
	// recovered: resume completes the attempt from its judgement; the
	// attempt was not counted as running.
	recovered bool
	// treeCheck is the comparison a recovered completion made, for its
	// event; compare makes it after the commit step.
	treeCheck map[string]any
	compare   func(m *finishMode)
	// drift lists the changed paths when the run's tree is not the judged
	// tree of an exclusive success: the success is stored with a halt.
	drift []string
}

// annotate adds the judgement's fields to the event of tr.
func (m finishMode) annotate(tr *runmodel.Transition) {
	if m.sum == "" && !m.notJudged {
		return
	}
	if tr.Detail == nil {
		tr.Detail = map[string]any{}
	}
	if m.notJudged {
		tr.Detail["judgement"] = "not_recorded"
		return
	}
	tr.Detail["record_sha256"] = m.sum
	if m.recovered {
		tr.Detail["recovered"] = true
		for k, v := range m.treeCheck {
			tr.Detail[k] = v
		}
	}
	if m.drift != nil {
		tr.Detail["drift_paths"] = m.drift
	}
}
