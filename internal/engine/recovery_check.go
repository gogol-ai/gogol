package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// check checks the decisions against the run before anything changes:
// tasks, judgements, rollbacks, a drift halt, lanes, assumptions,
// approvals, approved outputs and new limits.
func (r *resumer) check() error {
	for _, step := range []func() error{r.checkTasks, r.checkDrift, r.checkLanes, r.checkApprovals, r.checkLimits} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// checkTasks checks the decisions on tasks, judged attempts and rollbacks.
func (r *resumer) checkTasks() error {
	decidable := r.state
	if len(r.lapsed) > 0 || r.driftRetry != "" {
		decidable = make(map[string]*runmodel.TaskRecord, len(r.state))
		for id, rec := range r.state {
			if r.lapsed[id] || id == r.driftRetry {
				c := *rec
				c.State = runmodel.Interrupted
				rec = &c
			}
			decidable[id] = rec
		}
	}
	// Decisions are checked before anything changes. A task still Running
	// counts as interrupted: reconciliation below makes it so.
	if err := checkJudgedDecisions(r.runID, r.d, r.pendingJudged); err != nil {
		return fmt.Errorf("%w: %w", ErrBadDecision, err)
	}
	if err := checkDecisions(r.runID, r.d, decidable, &r.wf); err != nil {
		return fmt.Errorf("%w: %w", ErrBadDecision, err)
	}
	if err := r.rollbacks.checkRollbackDecisions(r.pctx, r.run, r.lc, &r.wf, r.d, r.undecided, r.pendingRB); err != nil {
		return fmt.Errorf("%w: %w", ErrBadDecision, err)
	}
	return nil
}

// checkDrift compares the tree of a run halted by a drift:
// it must be the expected tree again, unless a retry goes on from it.
func (r *resumer) checkDrift() error {
	if r.drift {
		changed, cur, err := r.tree.driftChanged(r.pctx, r.run)
		if err != nil {
			return err
		}
		switch {
		case r.driftRetry != "":
			// The operator goes on from the tree as it is: it becomes the
			// expected tree, with the retry.
			r.driftTree = cur
		case changed != nil:
			return fmt.Errorf("%w: run %s halted because its tree changed after task %q succeeded, and it is still not the tree gogol expects (changed: %s); restore it and resume, or go on from it with --retry of a cancelled task that depends on %q",
				ErrBadDecision, r.runID, r.run.Halt.Task, listPaths(changed), r.run.Halt.Task)
		default:
			r.clearDrift = true
		}
	}
	return nil
}

// checkLanes checks decisions about lanes, an open intent that cannot be
// completed, and a halt to clear.
func (r *resumer) checkLanes() error {
	r.clearHalt = r.driftRetry
	if r.lc != nil && r.lc.on {
		if err := checkLaneDecisions(r.d, r.lc, &r.wf); err != nil {
			return fmt.Errorf("%w: %w", ErrBadDecision, err)
		}
		if err := r.lc.checkIntent(r.pctx); err != nil {
			return err
		}
		if id := r.lc.intentOpen(); id != "" && (len(r.d.Approve) > 0 || len(r.d.AcceptChanges) > 0 || len(r.d.Assumptions) > 0) {
			// These decisions are judged against the run's tree, which the
			// intent's move is about to change: they wait for
			// it.
			l := r.lc.lanes[id]
			return fmt.Errorf("%w: the merge of lane %s (task %q) is not complete; run `gogol resume %s` without decisions first, then approve, accept changes or decide assumptions",
				ErrBadDecision, gitmodel.LaneName(id, l.Generation), id, r.runID)
		}
		if r.lc.halt != nil && slices.Contains(r.d.Retry, r.lc.halt.Task) && !r.drift {
			if r.lc.halt.Reason == runmodel.HaltRunTreeChanged && r.lc.expected != nil {
				r.lc.dirty = false
				c, err := r.lc.checkTree(r.pctx)
				if err != nil {
					return err
				}
				if c.changed != nil {
					return fmt.Errorf("%w: --retry %s: the run's tree is not the tree gogol expects (changed: %s); restore it, gogol does not",
						ErrBadDecision, r.lc.halt.Task, strings.Join(c.changed, ", "))
				}
			}
			r.clearHalt = r.lc.halt.Task
		}
	}
	return nil
}

// checkApprovals checks the decisions on assumptions and the approvals,
// and captures the approved outputs.
func (r *resumer) checkApprovals() error {
	var err error
	// Tasks under assumption approval are never approved, and decisions on
	// assumptions decide exactly what their task waits for.
	r.plans, err = r.assumptions.checkAssumptionDecisions(r.pctx, r.runID, r.d, &r.wf)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadDecision, err)
	}
	// The cheap refusal; the comparison the decisions rest on follows the
	// reconciliation below.
	if err := r.assumptions.compareDecided(r.pctx, r.run, r.plans); err != nil {
		return err
	}
	// An approval accepts the tree its task's evidence was given on: the
	// current tree is compared with that anchor, and a change refuses the
	// resume unless the operator accepts it.
	r.approvals, err = r.anchors.compareApprovals(r.pctx, r.run, r.d)
	if err != nil {
		return err
	}
	// Approving a task with declared outputs captures them from the
	// approved attempt, as a pass would have; one that cannot be captured
	// refuses the resume before anything changes.
	r.approvedOutputs = map[string]*runmodel.AttemptOutputs{}
	for _, id := range r.d.Approve {
		t, _ := r.wf.Task(id)
		if !t.HasOutputs() {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, id)
		if err != nil || len(atts) == 0 {
			return fmt.Errorf("%w: --approve %s: its last attempt cannot be read", ErrBadDecision, id)
		}
		out, reason, err := r.worker.captureApproved(r.runID, r.run.WorkDir, t, atts[len(atts)-1].N)
		if err != nil {
			return fmt.Errorf("--approve %s: %w", id, err)
		}
		if reason != "" {
			return fmt.Errorf("%w: --approve %s: %s", ErrBadDecision, id, reason)
		}
		r.approvedOutputs[id] = out
	}
	return nil
}

// checkLimits checks that new limits fit what the run has used (a running
// attempt counts at its cap, as it will once reconciled).
func (r *resumer) checkLimits() error {
	if r.d.MaxSpendUSD != nil || r.d.MaxAgentRuns != nil {
		used, err := LoadBudget(r.pctx, r.store, r.runID, &r.wf)
		if err != nil {
			return err
		}
		if msg := CheckLimits(&r.wf, used, r.d.MaxSpendUSD, r.d.MaxAgentRuns); msg != "" {
			return fmt.Errorf("%w: %s", ErrBadDecision, msg)
		}
	}
	return nil
}

// checkDecisions validates operator decisions against the stored task states
// before anything changes: every named task must exist, be named by only
// one decision and be in a state the decision applies to. Retry and fail
// apply to interrupted tasks (including tasks left Running, which
// reconciliation interrupts); retry, approve and reject to NeedsHuman tasks;
// retry also to failed tasks, fail also to cancelled ones (which a resume
// would otherwise run again).
func checkDecisions(runID string, d Decisions, state map[string]*runmodel.TaskRecord, wf *workflow.Workflow) error {
	var files []string
	for _, f := range d.Assumptions {
		files = append(files, f.Task)
	}
	decided := map[string]string{}
	for _, c := range []struct {
		verb    string
		ids     []string
		allowed []runmodel.TaskState
	}{
		{"retry", d.Retry, []runmodel.TaskState{runmodel.Interrupted, runmodel.Running, runmodel.NeedsHuman, runmodel.Failed}},
		{"fail", d.Fail, []runmodel.TaskState{runmodel.Interrupted, runmodel.Running, runmodel.Cancelled}},
		{"approve", d.Approve, []runmodel.TaskState{runmodel.NeedsHuman}},
		{"reject", d.Reject, []runmodel.TaskState{runmodel.NeedsHuman}},
		{"assumption-decisions", files, []runmodel.TaskState{runmodel.NeedsHuman}},
	} {
		for _, id := range c.ids {
			rec := state[id]
			if rec == nil {
				return fmt.Errorf("--%s %s: no such task in run %s", c.verb, id, runID)
			}
			if prev, ok := decided[id]; ok && prev == c.verb {
				return fmt.Errorf("task %s given to --%s twice", id, prev)
			} else if ok {
				return fmt.Errorf("task %s given more than one decision (--%s and --%s)", id, prev, c.verb)
			}
			decided[id] = c.verb
			ok := false
			for _, s := range c.allowed {
				ok = ok || rec.State == s
			}
			if !ok {
				want := "interrupted"
				switch c.verb {
				case "retry":
					want = "interrupted, needs_human or failed"
				case "fail":
					want = "interrupted or cancelled"
				case "approve", "reject", "assumption-decisions":
					want = "needs_human"
				}
				hint := ""
				if rec.State == runmodel.Blocked && c.verb == "retry" {
					if up := failedUpstream(wf, state, id, map[string]bool{}); up != "" {
						hint = fmt.Sprintf("; retry the task it is blocked by (--retry %s), and it runs after it", up)
					}
				}
				return fmt.Errorf("--%s %s: task is %s, not %s%s", c.verb, id, rec.State, want, hint)
			}
		}
	}
	// A new limit is a decision too: run.limits records its reason.
	if d.Reason != "" && len(decided) == 0 && d.MaxSpendUSD == nil && d.MaxAgentRuns == nil {
		return fmt.Errorf("--reason given without a decision or a new limit")
	}
	seen := map[string]bool{}
	for _, id := range d.AcceptChanges {
		switch {
		case seen[id]:
			return fmt.Errorf("task %s given to --accept-changes twice", id)
		case decided[id] != "approve":
			return fmt.Errorf("--accept-changes %s: the task must also be named by --approve", id)
		case d.Reason == "":
			return fmt.Errorf("--accept-changes %s needs --reason: the journal records why the changes were accepted", id)
		}
		seen[id] = true
	}
	return nil
}

// checkLaneDecisions refuses decisions about a lane task whose lane is
// ready or holds an open intent, and an approval of a lane task.
func checkLaneDecisions(d Decisions, lc *laneCoord, wf *workflow.Workflow) error {
	for _, c := range []struct {
		verb string
		ids  []string
	}{{"retry", d.Retry}, {"fail", d.Fail}, {"approve", d.Approve}, {"reject", d.Reject}} {
		for _, id := range c.ids {
			t, ok := wf.Task(id)
			if !ok || !t.Lane() {
				continue
			}
			if l, ok := lc.lanes[id]; ok && (l.State == runmodel.LaneReady || l.State == runmodel.LaneIntended) {
				return fmt.Errorf("--%s %s: its lane %s is %s: its agent has finished and its integration decides the task",
					c.verb, id, gitmodel.LaneName(id, l.Generation), l.State)
			}
			if c.verb == "approve" {
				return fmt.Errorf("--approve %s: an approval of a task with isolation: worktree is not supported (its tree would still have to be merged under evidence); run it again with --retry %s, or reject it with --reject %s",
					id, id, id)
			}
		}
	}
	return nil
}
