package engine

import (
	"fmt"
	"slices"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// transition applies tr to the task of rec, which it keeps up to date. The
// retry of the task that halted the run clears the halt, in one
// transaction.
func (r *resumer) transition(rec *runmodel.TaskRecord, tr runmodel.Transition) error {
	tr.RunID, tr.TaskID, tr.From, tr.At = r.runID, rec.TaskID, rec.State, r.clock.Now()
	var err error
	if r.clearHalt != "" && rec.TaskID == r.clearHalt && tr.To == runmodel.Pending {
		// The retry of the task that halted the run clears the halt,
		// in one transaction.
		_, err = r.store.RecordLaneStep(r.pctx, runmodel.LaneStep{RunID: r.runID, At: tr.At, Transition: &tr, ClearHalt: true, Tree: r.driftTree})
		if err == nil {
			r.clearHalt, r.drift = "", false
			if r.lc != nil {
				r.lc.halt = nil
			}
		}
	} else {
		_, err = r.store.Transition(r.pctx, tr)
	}
	if err != nil {
		return fmt.Errorf("task %q: %w", rec.TaskID, err)
	}
	rec.State = tr.To
	if tr.Task.MaxAttempts != nil {
		rec.MaxAttempts = tr.Task.MaxAttempts
	}
	return nil
}

func (r *resumer) moveClassified(rec *runmodel.TaskRecord, to runmodel.TaskState, event string, detail map[string]any, fin *runmodel.AttemptFinish, class *runmodel.AttemptClass) error {
	return r.transition(rec, runmodel.Transition{To: to, Event: event, Detail: detail, FinishAttempt: fin, Attempts: runmodel.AttemptChanges{Class: class}})
}

func (r *resumer) move(rec *runmodel.TaskRecord, to runmodel.TaskState, event string, detail map[string]any, fin *runmodel.AttemptFinish) error {
	return r.moveClassified(rec, to, event, detail, fin, nil)
}

// applied notes that the transaction of an operator decision committed.
// The decision's event is read right after it, under the run's lock, so
// the latest event of its type is that decision's. Only to acknowledge: a
// failure to read or to recognise it never stops the resume, whose
// decision is committed; it only rules the acknowledgement out.
func (r *resumer) applied(event, taskID string) {
	if r.d.OnApplied != nil {
		r.d.OnApplied()
	}
	if r.d.OnDecided == nil || r.unnamed != nil {
		return
	}
	after := r.floor
	if r.lastDecision != nil {
		after = r.lastDecision.Seq
	}
	ev, ok, err := r.store.LastEvent(r.pctx, r.runID, event)
	switch {
	case err != nil:
		r.unnamed = fmt.Errorf("read the decision's %s event: %w", event, err)
	case !ok || ev.TaskID != taskID || ev.Seq <= after:
		r.unnamed = fmt.Errorf("no %s event of task %q after journal event %d, which the decision committed", event, taskID, after)
	default:
		r.lastDecision = &ev
	}
}

// commitApprovals makes the run commits of the approved tasks.
func (r *resumer) commitApprovals() error {
	for _, id := range r.d.Approve {
		t, _ := r.wf.Task(id)
		if err := r.anchors.commitApproval(r.pctx, r.run, t, r.approvals[id]); err != nil {
			return err
		}
	}
	return nil
}

// endedInSetup reports whether an attempt of t that never started its
// program ended in its lane's setup: a lane that is not prepared never got
// past it, whether the orchestrator ended before, in or after it.
func (r *resumer) endedInSetup(t workflow.Task) bool {
	if r.wf.Setup == nil || r.lc == nil || !r.lc.on || !t.Lane() {
		return false
	}
	return !lanePrepared(r.setupsSoFar, t.ID, r.lc.lanes[t.ID].Generation)
}

// decide applies the decisions on assumptions, as one batch (step 2a). A
// refusal here (a process still running, a tree changed since the first
// comparison) leaves the tasks waiting; what was reconciled stays. No
// commit, of an approval or of an acceptance, is made before that
// comparison passed.
func (r *resumer) decide() error {
	if len(r.plans) == 0 {
		return nil
	}
	if err := r.assumptions.checkDecided(r.pctx, r.run, &r.wf, r.plans, r.leftRunning); err != nil {
		return err
	}
	if err := r.commitApprovals(); err != nil {
		return err
	}
	if err := r.assumptions.applyDecided(r.pctx, r.run, r.d, r.plans, r.state); err != nil {
		return err
	}
	// One transaction for every task; its last event is the transition
	// of the last task decided.
	last := r.plans[len(r.plans)-1]
	event := "task.pending"
	if last.allAccepted() {
		event = "task.assumptions_accepted"
	}
	r.applied(event, last.task.ID)
	return nil
}

// operatorDecided reports whether the operator retries or fails task id.
func (r *resumer) operatorDecided(id string) bool {
	return slices.Contains(r.d.Retry, id) || slices.Contains(r.d.Fail, id)
}

// decision is the detail of an operator decision on task id. A decision
// about a task waiting for a person records the verdict it overrides.
func (r *resumer) decision(id, kind string) (map[string]any, error) {
	detail := map[string]any{"reason": kind}
	if r.d.Reason != "" {
		detail["operator_reason"] = r.d.Reason
	}
	if r.state[id].State == runmodel.NeedsHuman {
		atts, err := r.store.Attempts(r.pctx, r.runID, id)
		if err != nil {
			return nil, fmt.Errorf("task %q: load attempts: %w", id, err)
		}
		if len(atts) > 0 {
			last := atts[len(atts)-1]
			if last.TreeSHA256 != "" {
				// The anchor this decision overrides.
				detail["tree_sha256"] = last.TreeSHA256
			}
			detail["overrides_verdict"] = string(last.Verdict)
			if last.VerdictReason != "" {
				detail["verdict_reason"] = last.VerdictReason
			}
		}
	}
	return detail, nil
}

// apply applies one kind of operator decision to tasks ids.
func (r *resumer) apply(ids []string, kind string, to runmodel.TaskState, event string, class bool) error {
	for _, id := range ids {
		if kind == "operator_fail" && r.state[id].State == runmodel.Failed {
			// An interrupted guarded attempt that broke the write rules
			// was already failed by reconciliation; --fail agrees.
			continue
		}
		detail, err := r.decision(id, kind)
		if err != nil {
			return err
		}
		tr := runmodel.Transition{To: to, Event: event, Detail: detail}
		if kind == "operator_retry" || kind == "operator_reject" {
			// A wait for assumptions that ends this way ends without
			// decisions on them.
			tr.Task.UndecideAssumptions = true
		}
		if t, _ := r.wf.Task(id); t.DoneIf != nil && (kind == "operator_retry" || kind == "operator_fail") {
			// What the operator ordered is never taken back: a grant
			// left on the probed attempt's record is cleared with the
			// decision.
			atts, err := r.store.Attempts(r.pctx, r.runID, id)
			if err != nil {
				return fmt.Errorf("task %q: load attempts: %w", id, err)
			}
			if a := runmodel.ProbedAttempt(atts); a != nil && a.Probe != nil && a.Probe.RetryGranted {
				tr.Attempts.Probe = withGrant(a, false)
			}
		}
		if kind == "operator_fail" {
			// A pending rollback is abandoned, in the same transaction:
			// tree, index, branch and evidence stay as found.
			if a, ok := r.pendingRB[id]; ok {
				t, _ := r.wf.Task(id)
				tr.Attempts.RollbackOutcome = r.rollbacks.abandonment(r.pctx, r.runID, t, a, attemptTree(r.run, r.lc, t))
			}
		}
		if kind == "operator_approve" {
			tr.Attempts.Outputs = r.approvedOutputs[id]
			if ap := r.approvals[id]; ap != nil {
				tr.Attempts.Anchor = approvalDetail(ap, detail)
			}
		}
		if class {
			tr.Attempts.Class = &runmodel.AttemptClass{N: r.state[id].Attempts, Class: executor.ClassUnmet}
		}
		if pgid, ok := r.killed[id]; ok && !r.interruptedNow[id] {
			// A group left running by an earlier --fail, killed now.
			detail["orphan_killed_pgid"] = pgid
		}
		if kind == "operator_retry" {
			// One attempt, whatever max_attempts says: if it fails, the
			// task fails again rather than retrying on its own. Stored
			// with the decision, so it holds if this resume is cut short.
			// Counted from the counted attempts, so an attempt that
			// waits for a rate-limit reset does not use it; and the
			// task may wait its whole max_rate_limit_wait again.
			atts, err := r.store.Attempts(r.pctx, r.runID, id)
			if err != nil {
				return fmt.Errorf("task %q: load attempts: %w", id, err)
			}
			limit := countedAttempts(atts) + 1
			tr.Task.MaxAttempts = &limit
			tr.Task.ResetRateLimitWait = true
			detail["max_attempts"] = limit
		}
		if err := r.transition(r.state[id], tr); err != nil {
			return err
		}
		r.applied(event, id)
	}
	return nil
}

// lapseGrants takes back retries granted after a done_if probe that never
// started (step 1a).
func (r *resumer) lapseGrants() error {
	// 1a. A retry granted after a done_if probe that never started lapses:
	// the answer that granted it holds only within the resume
	// that asked. The task goes back to Interrupted, with the grant cleared
	// in the same transaction, and is probed again below; an operator's
	// decision for it then applies to an interrupted task. This covers a
	// crash after the grant was stored, a cancellation before the retry's
	// program was released, and a task that waited for a dependency until
	// the run ended.
	for _, t := range r.wf.Tasks {
		rec := r.state[t.ID]
		if t.DoneIf == nil || rec == nil || rec.Attempts == 0 {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, t.ID)
		if err != nil {
			return fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		a := lapsedGrant(t, rec.State, atts)
		if a == nil {
			continue
		}
		if err := r.transition(rec, runmodel.Transition{To: runmodel.Interrupted, Event: "task.interrupted", Attempts: runmodel.AttemptChanges{Probe: withGrant(a, false)},
			Detail: map[string]any{"reason": reasonGrantLapsed, "probed_attempt": a.N}}); err != nil {
			return err
		}
		r.log.Warn("granted retry did not start; the task is probed again", "run", r.runID, "task", t.ID)
	}
	return nil
}

// probe runs the done_if probes (step 1b).
func (r *resumer) probe() error {
	// 1b. The probes, one at a time, in workflow order, before anything of
	// the run starts: nothing else of the run is running, and the orphan
	// check has shown the processes of each probed attempt to be gone.
	// Cancelling the resume stops the probe that runs and starts no other.
	// 1b. The probes, one at a time, in workflow order, before anything of
	// the run starts: nothing else of the run is running, and the orphan
	// check has shown the processes of each probed attempt to be gone.
	// Cancelling the resume stops the probe that runs and starts no other.
	r.notDone = map[string]*runmodel.AttemptProbe{}
	// answered not_done in this resume
	for _, t := range r.wf.Tasks {
		rec := r.state[t.ID]
		if r.intentStuck {
			// A probe runs in the run's tree, which an open intent holds:
			// the task is probed by the resume that completes the intent.
			break
		}
		if rec == nil || t.DoneIf == nil || rec.State != runmodel.Interrupted || r.operatorDecided(t.ID) {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, t.ID)
		if err != nil {
			return fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		a := probeCandidate(t, rec.State, atts)
		if a == nil {
			continue
		}
		if r.ctx.Err() != nil {
			break
		}
		var pr runmodel.ProbeRecord
		if r.unprobed[t.ID] {
			id, err := newProbeID()
			if err != nil {
				return fmt.Errorf("task %q: create the probe's identifier: %w", t.ID, err)
			}
			pr = skippedProbe(t, id, r.clock.Now())
		} else {
			pr = r.prober.runProbe(r.ctx, r.runID, r.run.WorkDir, &r.wf, t, a)
		}
		detail := probeDetail(a.N, pr)
		if pgid, ok := r.killed[t.ID]; ok && !r.interruptedNow[t.ID] {
			// A group left running by an earlier --fail, killed now.
			detail["orphan_killed_pgid"] = pgid
		}
		stored := &runmodel.AttemptProbe{N: a.N, Record: pr}
		if pr.Result == runmodel.ProbeDone {
			// Adopted: Succeeded without another attempt. The attempt keeps
			// its outcome, and gets no anchor: the probe says something
			// about the effect outside, nothing about the tree.
			detail["reason"] = "done_if"
			if err := r.transition(rec, runmodel.Transition{To: runmodel.Succeeded, Event: runmodel.EventAdopted, Detail: detail, Attempts: runmodel.AttemptChanges{Probe: stored}}); err != nil {
				return err
			}
			r.log.Info("task adopted by its done_if probe", "run", r.runID, "task", t.ID, "attempt", a.N)
		} else {
			if err := r.store.RecordProbe(r.pctx, r.runID, t.ID, *stored, detail, r.clock.Now()); err != nil {
				return fmt.Errorf("task %q: store the probe: %w", t.ID, err)
			}
			if pr.Result == runmodel.ProbeNotDone {
				r.notDone[t.ID] = stored
			}
			r.log.Info("done_if probe", "run", r.runID, "task", t.ID, "attempt", a.N, "result", pr.Result, "reason", pr.Error)
		}
		out := outcomeOf(t.ID, a.N, pr)
		r.probes = append(r.probes, out)
		if r.d.OnProbe != nil {
			r.d.OnProbe(out)
		}
	}
	return nil
}

// checkRetries checks the retries against the reconciled state.
func (r *resumer) checkRetries() error {
	// The decisions were checked against the state before reconciliation;
	// against the reconciled state, no retry may start a task whose
	// rollback is pending. A mismatch is a bug, not an
	// operator's way.
	for _, id := range r.d.Retry {
		if atts, err := r.store.Attempts(r.pctx, r.runID, id); err != nil {
			return fmt.Errorf("task %q: load attempts: %w", id, err)
		} else if n := len(atts); n > 0 && rollbackPending(atts[n-1]) {
			return fmt.Errorf("--retry %s: the rollback of its interrupted attempt %d is pending after reconciliation; the decision was not applied", id, atts[n-1].N)
		}
	}
	return nil
}

// applyDecisions applies the operator's decisions (step 2).
func (r *resumer) applyDecisions() error {
	for _, step := range []struct {
		ids          []string
		kind         string
		to           runmodel.TaskState
		event        string
		classAsUnmet bool
	}{
		{r.d.Retry, "operator_retry", runmodel.Pending, "task.pending", false},
		{r.d.Fail, "operator_fail", runmodel.Failed, "task.failed", false},
		{r.d.Approve, "operator_approve", runmodel.Succeeded, "task.approved", false},
		{r.d.Reject, "operator_reject", runmodel.Failed, "task.rejected", true},
	} {
		if err := r.apply(step.ids, step.kind, step.to, step.event, step.classAsUnmet); err != nil {
			return err
		}
	}
	return nil
}

// acknowledge reports the event of the last decision applied.
func (r *resumer) acknowledge() {
	// Every decision is applied: acknowledged before the run goes on.
	if r.d.OnDecided != nil {
		switch {
		case r.unnamed != nil:
			r.d.OnDecided(0, "", r.unnamed)
		case r.lastDecision != nil:
			r.d.OnDecided(r.lastDecision.Seq, r.lastDecision.Hash, nil)
		default:
			seq, head, err := r.store.JournalHead(r.pctx, r.runID)
			if err != nil {
				err = fmt.Errorf("read the journal head: %w", err)
			}
			r.d.OnDecided(seq, head, err)
		}
	}
}

// rerunCancelled runs cancelled tasks again, unless a halt stays.
func (r *resumer) rerunCancelled() error {
	// Cancelled tasks run again: resuming continues the run, whether it was
	// cancelled, its cancellation did not finish (gogol was killed
	// while stopping, e.g. by a second Ctrl-C) or it ended waiting for a
	// decision.
	if r.clearDrift {
		// The tree is the expected tree again: the halt is cleared and the
		// run goes on.
		if _, err := r.store.RecordLaneStep(r.pctx, runmodel.LaneStep{RunID: r.runID, At: r.clock.Now(), ClearHalt: true}); err != nil {
			return fmt.Errorf("clear the halt: %w", err)
		}
		r.drift = false
		if r.lc != nil {
			r.lc.halt = nil
		}
	}
	for _, t := range r.wf.Tasks {
		if (r.lc != nil && r.lc.halt != nil) || r.drift {
			// A halt that stays keeps them cancelled.
			break
		}
		if rec := r.state[t.ID]; rec != nil && rec.State == runmodel.Cancelled {
			if err := r.move(rec, runmodel.Pending, "task.pending", map[string]any{"reason": "resumed_after_cancel"}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// unblock makes tasks blocked by a task that will now run again wait
// for it again.
func (r *resumer) unblock() error {
	// Tasks blocked by a task that will now run again wait for it again.
	// A task with trigger rule all_done is never blocked by its
	// dependencies, so this never concerns it; if it has not finished, it
	// waits for the tasks run again here to settle, and if it has, it keeps
	// its state.
	for changed := true; changed; {
		changed = false
		states := map[string]runmodel.TaskState{}
		for id, rec := range r.state {
			states[id] = rec.State
		}
		for _, t := range r.wf.Tasks {
			rec := r.state[t.ID]
			if rec != nil && rec.State == runmodel.Blocked && rules.DependencyStatus(t, states, false) != rules.DepsBlocked {
				if err := r.move(rec, runmodel.Pending, "task.pending", map[string]any{"reason": "dependency_retried"}, nil); err != nil {
					return err
				}
				changed = true
			}
		}
	}
	return nil
}

// autoRetry retries interrupted tasks marked retry_safe (step 3).
func (r *resumer) autoRetry() error {
	// 3. Automatic retry of tasks explicitly marked safe. Attempt limits set
	// by operator decisions, in this resume or an earlier one, replace the
	// workflow's (progress.limit); orchestrate loads them the same way.
	//
	// For a task with done_if this is an allow-list: it is retried
	// only when its probe answered not_done in this resume, and never by a
	// resume that was cancelled. A probe that gave no answer, or did not
	// run, permits nothing. The grant is marked on the probe's record in the
	// same transaction, so that the next resume can tell a retry that never
	// started.
	r.granted = map[string]bool{}
	for _, t := range r.wf.Tasks {
		rec := r.state[t.ID]
		if rec == nil || rec.State != runmodel.Interrupted {
			continue
		}
		var answer *runmodel.AttemptProbe
		if t.DoneIf != nil {
			if answer = r.notDone[t.ID]; answer == nil || r.ctx.Err() != nil {
				continue
			}
		}
		p, err := r.taskProgress(r.pctx, r.runID, t, rec)
		if err != nil {
			return err
		}
		if canAutoRetryInterrupted(t, p) {
			detail := map[string]any{"reason": "retry_safe"}
			if pgid, ok := r.killed[t.ID]; ok && !r.interruptedNow[t.ID] {
				detail["orphan_killed_pgid"] = pgid
			}
			tr := runmodel.Transition{To: runmodel.Pending, Event: "task.pending", Detail: detail}
			if answer != nil {
				detail["after_probe"] = answer.Record.ID
				grant := *answer
				grant.Record.RetryGranted = true
				tr.Attempts.Probe = &grant
			}
			if err := r.transition(rec, tr); err != nil {
				return err
			}
			if answer != nil {
				r.granted[t.ID] = true
			}
		}
	}
	return nil
}
