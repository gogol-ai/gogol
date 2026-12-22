package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// stopOrphans makes sure processes of dead attempts do not overlap with a
// new attempt (step 0).
func (r *resumer) stopOrphans() error {
	var err error
	// 0. Processes of dead attempts must not overlap with a new attempt.
	// Verified orphans of a judged attempt or of an undecided eligible one
	// are killed without --kill-orphans, before the intent.
	killable := map[string]bool{}
	for id := range r.pendingJudged {
		killable[id] = true
	}
	for id := range r.undecided {
		killable[id] = true
	}
	// A setup the dead orchestrator left unfinished (execution.setup): a
	// process of it that cannot be verified refuses the resume before
	// anything changes; verified ones are stopped below, since a setup is
	// repeated from the start whatever they still do.
	// A setup the dead orchestrator left unfinished (execution.setup): a
	// process of it that cannot be verified refuses the resume before
	// anything changes; verified ones are stopped below, since a setup is
	// repeated from the start whatever they still do.
	var unfinishedSetups []SetupRecord
	if r.wf.Setup != nil {
		if unfinishedSetups, err = r.setups.openSetups(r.pctx, r.runID); err != nil {
			return err
		}
		if err := r.setups.checkSetupOrphans(unfinishedSetups); err != nil {
			return err
		}
	}
	r.killed, r.leftRunning, r.unprobed, err = r.orphans.handleOrphans(r.pctx, r.runID, &r.wf, r.state, r.d, r.lapsed, killable)
	if err != nil {
		return err
	}
	if err := r.setups.closeSetups(r.pctx, r.runID, unfinishedSetups); err != nil {
		return err
	}
	attemptHook("recover:orphans-killed")
	return nil
}

// completeIntent completes an open merge intent before anything else
// touches the run's tree (step 0a).
func (r *resumer) completeIntent() error {
	// 0a. An open merge intent is completed before anything else touches
	// the run's tree, its processes gone. If its move fails
	// again the intent stays open: no probe runs in the run's tree, and
	// the orchestration starts nothing and tries no other move.
	r.intentStuck = false
	if r.lc != nil && r.lc.on {
		if id := r.lc.intentOpen(); id != "" {
			ir := r.lc.complete(r.pctx, id)
			if ir.err != nil {
				return ir.err
			}
			r.lc.lanes[id], r.lc.expected = ir.lane, ir.expected
			if rec := r.state[id]; rec != nil {
				rec.State = ir.to
			}
			r.intentStuck = ir.lane.IntentOpen()
		}
	}
	return nil
}

// storeLimits stores the operator's new limits, if any.
func (r *resumer) storeLimits() error {
	// The operator's limits are stored before the decisions that rely on
	// them (--retry of a refused task). One transaction of their own: each
	// decision below has its own as well.
	if r.d.MaxSpendUSD != nil || r.d.MaxAgentRuns != nil {
		old := EffectiveLimits(r.run, &r.wf)
		detail := map[string]any{}
		if r.d.MaxSpendUSD != nil {
			detail["max_spend_usd"] = map[string]any{"old": nullIfZero(old.SpendUSD), "new": *r.d.MaxSpendUSD}
		}
		if r.d.MaxAgentRuns != nil {
			detail["max_agent_runs"] = map[string]any{"old": nullIfZero(float64(old.AgentRuns)), "new": *r.d.MaxAgentRuns}
		}
		if r.d.Reason != "" {
			detail["operator_reason"] = r.d.Reason
		}
		if err := r.store.SetRunLimits(r.pctx, r.runID, r.d.MaxSpendUSD, r.d.MaxAgentRuns, detail, r.clock.Now()); err != nil {
			return fmt.Errorf("store run limits: %w", err)
		}
		r.applied("run.limits", "")
	}
	return nil
}

// reconcile ends the attempts left Running (step 1).
func (r *resumer) reconcile() error {
	// 1. Reconcile tasks left Running. An attempt whose process was never
	// recorded never ran its program (the start gate holds it back until
	// then), so it has no side effects and its task simply runs again,
	// unless the operator decided otherwise.
	open, err := r.store.OpenAttempts(r.pctx, r.runID)
	if err != nil {
		return fmt.Errorf("load open attempts: %w", err)
	}
	r.notStarted = map[string]bool{}
	for _, a := range open {
		if a.PGID == 0 {
			r.notStarted[a.TaskID] = true
		}
	}
	// An attempt in a lane that is not prepared never got past its setup,
	// whether the orchestrator ended before, in or after it: it ends with
	// the setup's class, and so counts against no limit and no budget.
	// An attempt in a lane that is not prepared never got past its setup,
	// whether the orchestrator ended before, in or after it: it ends with
	// the setup's class, and so counts against no limit and no budget.
	if r.wf.Setup != nil && r.lc != nil && r.lc.on && len(r.notStarted) > 0 {
		evs, err := r.store.Events(r.pctx, r.runID)
		if err != nil {
			return fmt.Errorf("load the journal for the setups: %w", err)
		}
		r.setupsSoFar = Setups(evs)
	}

	r.decided = map[string]bool{}
	for _, ids := range [][]string{r.d.Retry, r.d.Fail, r.d.Approve, r.d.Reject} {
		for _, id := range ids {
			r.decided[id] = true
		}
	}
	// Tasks interrupted here: a group of theirs killed now is recorded with
	// the interruption; one killed for another task (left running by an
	// earlier --fail), with the transition that runs it again.
	r.interruptedNow = map[string]bool{}
	for _, t := range r.wf.Tasks {
		if err := r.reconcileTask(t); err != nil {
			return err
		}
	}
	// Each attempt ended here did not succeed: its failure note, from the
	// record just stored.
	for _, t := range r.wf.Tasks {
		if r.interruptedNow[t.ID] && r.state[t.ID] != nil && r.state[t.ID].Attempts > 0 {
			r.hist.writeFailureNote(r.pctx, r.runID, t, r.state[t.ID].Attempts)
		}
	}
	return nil
}

// reconcileTask ends the attempt of t a dead orchestrator left Running,
// unless the orchestration completes it.
func (r *resumer) reconcileTask(t workflow.Task) error {
	rec := r.state[t.ID]
	if rec == nil || rec.State != runmodel.Running || r.pendingJudged[t.ID] {
		// A judged attempt is completed by the orchestration, from its
		// judgement.
		return nil
	}
	// A lane that is ready or holds an open intent stays Running: its
	// attempt finished, and its integration is completed by the
	// orchestration.
	dir, runFor := r.run.WorkDir, r.run
	if r.lc != nil && r.lc.on && t.Lane() {
		if l, ok := r.lc.lanes[t.ID]; ok {
			if l.State == runmodel.LaneReady || l.State == runmodel.LaneIntended {
				return nil
			}
			if l.State == runmodel.LaneActive {
				// The attempt worked in its lane: its write boundary,
				// review and run commit are the lane's.
				dir = r.lc.laneWorkDir(l)
				runFor.Worktree = &runmodel.Worktree{Root: l.Path, Branch: l.Branch}
			}
		}
	}
	r.interruptedNow[t.ID] = true
	// An attempt that started with a rollback whose event is missing
	// was interrupted during it: the rollback is completed from the
	// same task-start snapshot before anything else, its processes
	// being gone. A task whose processes are left running
	// is not touched.
	var rolled *runmodel.RollbackRecord
	if _, left := r.leftRunning[t.ID]; !left {
		rb, msg, err := r.rollbacks.recoverRollback(r.pctx, r.runID, dir, t, rec.Attempts)
		if err != nil {
			return err
		}
		if msg != "" {
			fin := &runmodel.AttemptFinish{N: rec.Attempts, Outcome: executor.OutcomeInfraError, ErrorClass: executor.ClassRollbackFailed,
				Error: "rollback: " + msg + "; the attempt was interrupted during its rollback and its work did not run", Rollback: rb}
			if err := r.move(rec, runmodel.Failed, "task.failed", map[string]any{"reason": "interrupted"}, fin); err != nil {
				return err
			}
			r.log.Error("recovery of an interrupted rollback failed", "run", r.runID, "task", t.ID, "error", msg)
			return nil
		}
		rolled = rb
	}
	if r.notStarted[t.ID] {
		return r.endNotStarted(t, rec, rolled)
	}
	return r.interruptStarted(t, rec, dir, runFor, rolled)
}

// endNotStarted ends an attempt of t whose program never started: it is
// stored as not started, so that it is never taken for the attempt a
// done_if probe is about, and the task runs again unless the
// operator decided otherwise.
func (r *resumer) endNotStarted(t workflow.Task, rec *runmodel.TaskRecord, rolled *runmodel.RollbackRecord) error {
	fin := &runmodel.AttemptFinish{N: rec.Attempts, Outcome: executor.OutcomeInfraError, NotStarted: true,
		Error: "orchestrator terminated before the program started; nothing ran", Rollback: rolled}
	inSetup := r.endedInSetup(t)
	if inSetup {
		fin.ErrorClass = executor.ClassSetupFailed
		fin.Error = "orchestrator terminated before the lane's setup succeeded; the program did not start"
	}
	if r.decided[t.ID] {
		// The operator's decision applies to it as to an interrupted
		// task, but the record says that nothing ran.
		return r.move(rec, runmodel.Interrupted, "task.interrupted", map[string]any{"not_started": true}, fin)
	}
	// One transition, so no crash can leave it waiting for a
	// decision; and the attempt that never ran does not use up one
	// of the task's attempts. A loop task without an operator limit
	// gets none, since a limit would also end its loop: there the
	// attempt counts toward its iteration's max_attempts.
	tr := runmodel.Transition{To: runmodel.Pending, Event: "task.pending", FinishAttempt: fin,
		Detail: map[string]any{"reason": "not_started"}}
	if inSetup {
		// Not counted at all, so no limit has to make room for it.
	} else if rec.MaxAttempts != nil || t.Iterations() == 1 {
		limit := t.MaxAttempts
		if rec.MaxAttempts != nil {
			limit = *rec.MaxAttempts
		}
		limit++
		tr.Task.MaxAttempts = &limit
		tr.Detail["max_attempts"] = limit
	}
	return r.transition(rec, tr)
}

// interruptStarted ends an attempt of t whose program started: its side
// effects are unknown, so the task is interrupted, unless its review or its
// write boundary shows a violation; a rollback-eligible attempt is
// interrupted with its rollback's intent. dir and runFor are where the
// attempt worked.
func (r *resumer) interruptStarted(t workflow.Task, rec *runmodel.TaskRecord, dir string, runFor runmodel.RunRecord, rolled *runmodel.RollbackRecord) error {
	fin := &runmodel.AttemptFinish{N: rec.Attempts, Outcome: executor.OutcomeUnknown,
		Error: "orchestrator terminated before the attempt finished; side effects are unknown", Rollback: rolled}
	_, left := r.leftRunning[t.ID]
	if a, ok := r.undecided[t.ID]; ok && !left {
		// A rollback-eligible attempt: interrupted with its rollback's
		// intent, or with branch_moved or checkpoint_missing; rolled
		// back below.
		if err := r.rollbacks.interruption(r.pctx, r.runID, t, a, attemptTree(r.run, r.lc, t), fin); err != nil {
			return err
		}
		var detail map[string]any
		if pgid, ok := r.killed[t.ID]; ok {
			detail = map[string]any{"orphan_killed_pgid": pgid}
		}
		if err := r.move(rec, runmodel.Interrupted, "task.interrupted", detail, fin); err != nil {
			return err
		}
		if fin.InterruptedRollback != nil {
			attemptHook("rollback:intent:" + t.ID)
		}
		r.log.Warn("task interrupted", "run", r.runID, "task", t.ID, "class", fin.ErrorClass)
		return nil
	}
	reviewed := false
	if t.Review != nil && !left {
		// An attempt that got as far as its review is compared with the
		// tree its reviewer was given: anything changed since is the
		// reviewer's, and is restored.
		rv, found, err := r.salvage.recoverReview(r.pctx, r.runID, dir, t, rec.Attempts)
		if err != nil {
			return fmt.Errorf("task %q: %w", t.ID, err)
		}
		reviewed = found
		if rv != nil {
			fin.ErrorClass, fin.Review = executor.ClassViolation, rv
			fin.Error = describeReviewViolations(rv.Violations) + "; the attempt was interrupted during its review"
			if err := r.failInterrupted(t, rec, fin); err != nil {
				return err
			}
			r.log.Warn("reviewer of an interrupted attempt changed the tree", "run", r.runID, "task", t.ID, "paths", len(rv.Violations))
			return nil
		}
	}
	if t.Guarded() && !left && !reviewed {
		// Its processes are gone (handleOrphans ran first), so comparing
		// and restoring cannot race the agent. A violation outranks
		// retry_safe: the task fails and waits for the operator.
		vs, err := r.salvage.recoverGuard(r.pctx, r.runID, dir, t, rec.Attempts)
		if err != nil {
			return fmt.Errorf("task %q: %w", t.ID, err)
		}
		if len(vs) > 0 {
			fin.ErrorClass, fin.Violations = executor.ClassViolation, vs
			fin.Error = snapshot.Describe(vs) + "; the attempt was interrupted, so its side effects are otherwise unknown"
			if err := r.failInterrupted(t, rec, fin); err != nil {
				return err
			}
			r.log.Warn("interrupted attempt broke the write rules", "run", r.runID, "task", t.ID, "paths", len(vs))
			return nil
		}
	}
	var detail map[string]any
	if pgid, ok := r.killed[t.ID]; ok {
		detail = map[string]any{"orphan_killed_pgid": pgid}
	}
	if sha := r.anchors.unrecordedCommit(r.pctx, runFor, t, rec.Attempts); sha != "" {
		// Noted, never adopted: the evidence that justified the commit
		// was not stored.
		fin.CommitSHA, fin.CommitNew, fin.UnrecordedCommit = sha, true, true
		fin.Error += "; a run commit was made (" + sha + ") but its evidence was not stored, so it is not adopted"
		r.log.Warn("unrecorded run commit of an interrupted attempt", "run", r.runID, "task", t.ID, "commit", sha)
	}
	if pgid, ok := r.leftRunning[t.ID]; ok {
		// Stored with the interruption, so that the task's processes are
		// checked again before it runs again, even if this resume is cut
		// short before --fail is applied.
		fin.LeftRunning = true
		detail = map[string]any{"orphan_left_running_pgid": pgid}
	}
	if err := r.move(rec, runmodel.Interrupted, "task.interrupted", detail, fin); err != nil {
		return err
	}
	r.log.Warn("task interrupted", "run", r.runID, "task", t.ID)
	return nil
}

// failInterrupted fails an interrupted attempt whose evidence shows a
// violation, with the group killed for it, if any.
func (r *resumer) failInterrupted(t workflow.Task, rec *runmodel.TaskRecord, fin *runmodel.AttemptFinish) error {
	detail := map[string]any{"reason": "interrupted"}
	if pgid, ok := r.killed[t.ID]; ok {
		detail["orphan_killed_pgid"] = pgid
	}
	return r.move(rec, runmodel.Failed, "task.failed", detail, fin)
}

// continueRollbacks goes on with the pending rollbacks of interrupted
// attempts (step 1r).
func (r *resumer) continueRollbacks() error {
	// 1r. Pending rollbacks of interrupted attempts go on:
	// with the branch where the checkpoint left it, the intent if missing,
	// then the restore. A task the operator fails is left as found.
	// 1r. Pending rollbacks of interrupted attempts go on:
	// with the branch where the checkpoint left it, the intent if missing,
	// then the restore. A task the operator fails is left as found.
	r.treeHeld = ""
	// a pending rollback in the run's tree holds it
	for _, t := range r.wf.Tasks {
		rec := r.state[t.ID]
		if rec == nil || rec.State != runmodel.Interrupted || rec.Attempts == 0 || slices.Contains(r.d.Fail, t.ID) {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, t.ID)
		if err != nil {
			return fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		a := atts[len(atts)-1]
		if !rollbackPending(a) {
			continue
		}
		reason, err := r.rollbacks.continueRollback(r.pctx, r.runID, t, rec, a, attemptTree(r.run, r.lc, t), r.transition)
		if err != nil {
			return err
		}
		if reason != "" {
			r.log.Warn("rollback of an interrupted attempt is pending", "run", r.runID, "task", t.ID, "attempt", a.N, "reason", reason)
			r.pendingRollbacks = append(r.pendingRollbacks, PendingRollback{Task: t.ID, Attempt: a.N, Reason: reason, HoldsRun: !t.Lane()})
			if !t.Lane() && r.treeHeld == "" {
				r.treeHeld = t.ID
			}
		}
	}
	return nil
}

// taskProgress derives a task's progress from its stored attempts.
func (r *resumer) taskProgress(ctx context.Context, runID string, t workflow.Task, rec *runmodel.TaskRecord) (progress, error) {
	atts, err := r.store.Attempts(ctx, runID, t.ID)
	if err != nil {
		return progress{}, fmt.Errorf("task %q: load attempts: %w", t.ID, err)
	}
	return progressFrom(t, atts, rec.MaxAttempts), nil
}

// handleOrphans looks for live process groups of attempts that may still
// run: the open attempts of tasks left Running, and attempts whose
// processes an earlier resume left running (for --fail) when their task is
// to run again now (--retry, or retry_safe) or when assumptions are decided
// in this resume. It changes no state: it
// either returns an OrphanError, or returns the verified groups it
// terminated (with kill) and those of --fail tasks it left running, by
// task. Unverified groups are never signalled. Attempts without a recorded
// process cannot be checked (the orchestrator died before recording it).
//
// A task that declares done_if and would be probed in this resume (it is
// interrupted, or its granted retry lapsed, and the operator did not decide
// about it) has the attempt its probe is about checked as well, whether or
// not it would run again: the stored flag says that its processes
// were left running once, not that they still are. A group that is gone
// lets the probe run; a verified one is killed with --kill-orphans like
// that of a task that runs again. One that is still there and may not be
// killed refuses the resume only if the task would run again; otherwise
// the task is returned in unprobed and is left without a probe.
func (oc *orphanCheck) handleOrphans(ctx context.Context, runID string, wf *workflow.Workflow, state map[string]*runmodel.TaskRecord, d Decisions, lapsed, judged map[string]bool) (killed, left map[string]int, unprobed map[string]bool, err error) {
	kill := d.KillOrphans
	open, err := oc.store.OpenAttempts(ctx, runID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load open attempts: %w", err)
	}
	var check []runmodel.AttemptRecord
	// probeOnly: checked only because the task would be probed; a group
	// still there keeps it from being probed and refuses nothing.
	probeOnly := map[string]bool{}
	for _, a := range open {
		if rec := state[a.TaskID]; rec != nil && rec.State == runmodel.Running && a.PGID != 0 {
			check = append(check, a)
		}
	}
	for _, t := range wf.Tasks {
		rec := state[t.ID]
		if rec == nil || rec.State == runmodel.Running {
			continue // a Running task's open attempt is checked above
		}
		atts, err := oc.store.Attempts(ctx, runID, t.ID)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		runsAgain := slices.Contains(d.Retry, t.ID) ||
			(rec.State == runmodel.Interrupted && !slices.Contains(d.Fail, t.ID) &&
				canAutoRetryInterrupted(t, progressFrom(t, atts, rec.MaxAttempts)))
		// The attempt whose processes matter: the last one, and for a task
		// with done_if the one its probe is about, since an attempt that
		// never started may follow it.
		var a *runmodel.AttemptRecord
		if n := len(atts); n > 0 {
			a = &atts[n-1]
		}
		probed := false
		if t.DoneIf != nil {
			a = runmodel.ProbedAttempt(atts)
			st := rec.State
			if lapsed[t.ID] {
				st = runmodel.Interrupted
			}
			probed = probeCandidate(t, st, atts) != nil && !slices.Contains(d.Retry, t.ID) && !slices.Contains(d.Fail, t.ID)
		}
		// Decisions on assumptions refer to a tree no process of the run
		// may still change, so they check every such attempt.
		if !runsAgain && !probed && len(d.Assumptions) == 0 {
			continue
		}
		if a != nil && a.LeftRunning && a.PGID != 0 {
			check = append(check, *a)
			if probed && !runsAgain && len(d.Assumptions) == 0 {
				probeOnly[t.ID] = true
			}
		}
	}
	left = map[string]int{}
	unprobed = map[string]bool{}
	var found []Orphan
	for _, a := range check {
		marker := ""
		if a.ProcMarker != "" {
			marker = filepath.Join(oc.stateDir, a.ProcMarker)
		}
		status := oc.procs.Classify(a.PGID, a.ProcStart, marker)
		if status != ProcessGone && slices.Contains(d.Fail, a.TaskID) && !(status == ProcessOurs && kill) {
			// The task will not run again, so nothing can overlap with it
			// (it is checked again before it does); its processes are left
			// alone unless --kill-orphans asks for verified ones to be killed.
			oc.log.Warn("processes of a failed task may still be running; left alone",
				"run", runID, "task", a.TaskID, "pgid", a.PGID, "verified", status == ProcessOurs)
			left[a.TaskID] = a.PGID
			continue
		}
		if status != ProcessGone && probeOnly[a.TaskID] && !(status == ProcessOurs && kill) {
			oc.log.Warn("processes of an interrupted task may still be running; its done_if probe is not run",
				"run", runID, "task", a.TaskID, "pgid", a.PGID, "verified", status == ProcessOurs)
			unprobed[a.TaskID] = true
			continue
		}
		switch status {
		case ProcessOurs:
			found = append(found, Orphan{TaskID: a.TaskID, PGID: a.PGID, Verified: true, start: a.ProcStart, marker: marker})
		case ProcessUnverified:
			found = append(found, Orphan{TaskID: a.TaskID, PGID: a.PGID})
		}
	}
	if len(found) == 0 {
		return nil, left, unprobed, nil
	}
	// Verified processes of a judged attempt are killed without
	// --kill-orphans: the attempt is decided by its judgement, and nothing
	// it does now can count. An unverified group still
	// refuses the resume.
	permitted := true
	for _, o := range found {
		permitted = permitted && o.Verified && (kill || judged[o.TaskID])
	}
	if !permitted {
		return nil, nil, nil, &OrphanError{Orphans: found}
	}
	killed = map[string]int{}
	for _, o := range found {
		// Classify again right before killing: the groups were classified
		// one after another, and one may have ended (and its id been reused)
		// since. Only a group still verified is killed.
		switch oc.procs.Classify(o.PGID, o.start, o.marker) {
		case ProcessGone:
			continue
		case ProcessUnverified:
			if slices.Contains(d.Fail, o.TaskID) {
				// No longer verified, so not killed; but the task does not
				// run again, as when it was unverified to begin with.
				oc.log.Warn("processes of a failed task may still be running; left alone",
					"run", runID, "task", o.TaskID, "pgid", o.PGID, "verified", false)
				left[o.TaskID] = o.PGID
				continue
			}
			if probeOnly[o.TaskID] {
				// No longer verified, so not killed, and not probed.
				unprobed[o.TaskID] = true
				continue
			}
			o.Verified = false
			return nil, nil, nil, &OrphanError{Orphans: []Orphan{o}}
		}
		oc.log.Warn("killing orphaned task processes", "run", runID, "task", o.TaskID, "pgid", o.PGID)
		if err := oc.procs.KillGroup(o.PGID, 10*time.Second); err != nil {
			return nil, nil, nil, fmt.Errorf("kill orphan of task %q (process group %d): %w", o.TaskID, o.PGID, err)
		}
		killed[o.TaskID] = o.PGID
	}
	return killed, left, unprobed, nil
}

// failedUpstream finds the task whose failure blocks task id: a failed or
// cancelled dependency, directly or through blocked ones.
func failedUpstream(wf *workflow.Workflow, state map[string]*runmodel.TaskRecord, id string, seen map[string]bool) string {
	t, ok := wf.Task(id)
	if !ok || seen[id] {
		return ""
	}
	seen[id] = true
	for _, d := range t.DependsOn {
		rec := state[d]
		if rec == nil {
			continue
		}
		switch rec.State {
		case runmodel.Failed, runmodel.Cancelled:
			return d
		case runmodel.Blocked:
			if up := failedUpstream(wf, state, d, seen); up != "" {
				return up
			}
		}
	}
	return ""
}

// nullIfZero is nil for "no limit" (zero), else the limit itself.
func nullIfZero(v float64) any {
	if v == 0 {
		return nil
	}
	return v
}
