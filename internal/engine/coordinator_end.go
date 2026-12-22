package engine

import (
	"errors"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// completeJudged completes the attempts a dead orchestrator left judged but
// open, in the order of their judgements, by the commit step and the finish
// of a run.
func (c *coordinator) completeJudged() error {
	return c.eachJudged(c.pctx, c.runID, c.wf, c.info, func(wr workerResult, j rules.Judgement, sum string) {
		task, _ := c.wf.Task(wr.task)
		m := finishMode{sum: sum, judgedAt: j.JudgedAt, recovered: true}
		m.compare = func(m *finishMode) {
			if err := c.compareRecovered(c.pctx, c.run, c.workDir, task, wr, j, m); err != nil {
				c.abort(err)
			}
		}
		c.publishAndFinish(wr, m, j)
	}, func() bool { return c.fatal != nil })
}

// finish stores the end of an attempt and the task's new state, and
// settles the run budget and the lanes for it.
func (c *coordinator) finish(wr workerResult, m finishMode) {
	task, _ := c.wf.Task(wr.task)
	ti := c.info[task.ID]
	c.leaveLanes(task, m)
	end := c.clock.Now()
	// What depends on elapsed time is decided at the judgement's time,
	// so that a completion by resume decides as the run would have; the
	// transition is stored at the clock's time.
	decideAt := end
	if !m.judgedAt.IsZero() {
		decideAt = m.judgedAt
	}
	en := decideEnd(task, ti, wr, m, decideAt, c.cancelled, c.lc.halted(), &c.grants)
	if en.grantReason != "" {
		c.grants.leftUnused(task.ID)
	}
	outRel, errRel := logPaths(c.runID, task.ID, wr.attempt)
	arts := append(c.requests.logArtifacts(outRel, errRel), c.requests.producedArtifacts(task.ID, wr.res.Artifacts)...)
	tr := endTransition(c.runners, c.runID, c.wf, task, ti, wr, en, end, c.clock.Now(), arts, c.replayed)
	to, ready, ok := c.storeEnd(task, wr, m, &tr, en.to, end)
	if !ok {
		return
	}
	c.settleEnd(task, ti, wr, m, tr, to, en.iterate && to == runmodel.RetryWaiting, ready)
}

// attemptEnd is what an attempt's end makes of its task.
type attemptEnd struct {
	to runmodel.TaskState
	// iterate: a new iteration of a loop task starts.
	iterate bool
	// rl is the wait for a rate limit's reset, rlReason why the
	// task fails instead of waiting.
	rl       *rules.RateLimitWait
	rlReason string
	// grantReason is set when the attempt left its retry granted after a
	// done_if probe unused.
	grantReason string
}

// decideEnd decides the state an attempt's end moves its task to, in a run
// that is cancelled or halted as the flags say. It uses up the task's grant
// after a done_if probe, if the attempt may have run.
func decideEnd(task workflow.Task, ti *taskInfo, wr workerResult, m finishMode, decideAt time.Time, cancelled, halted bool, grants *probeGrants) attemptEnd {
	var en attemptEnd
	en.to, en.iterate = decide(task, ti.progress, wr.res, wr.v)
	if m.notJudged {
		// Not retried: nothing says what the attempt did.
		en.to, en.iterate = runmodel.Failed, false
	}
	// A rate-limited attempt with a usable reset waits for it without
	// using an attempt, or fails at once when the wait would exceed
	// max_rate_limit_wait; whether attempts remain does not matter. A
	// finalizer does not wait during a cancellation.
	if len(wr.v.violations) == 0 && wr.res.ErrorClass == executor.ClassRateLimited &&
		(wr.res.Outcome == executor.OutcomeFailed || wr.res.Outcome == executor.OutcomeTimeout) {
		en.rl = rules.PlanRateLimitWait(task, ti.waited, wr.res.ResetAt, decideAt)
	}
	switch {
	case en.rl == nil:
	case en.rl.Beyond:
		en.to, en.iterate, en.rlReason = runmodel.Failed, false, "beyond_max_rate_limit_wait"
	case cancelled && task.AlwaysRun:
		en.to, en.iterate, en.rlReason = runmodel.Failed, false, "cancelling"
	default:
		en.to, en.iterate = runmodel.RetryWaiting, false
	}
	// An attempt that left its retry granted after a done_if probe unused:
	// the task is cancelled, with no retry and without failing,
	// and the next resume probes it again.
	if grants.use(task.ID, wr) {
		en.to, en.iterate, en.rl, en.grantReason = runmodel.Cancelled, false, nil, reasonGrantUnused
	}
	if en.to == runmodel.RetryWaiting && (cancelled || halted) && !task.AlwaysRun {
		// The run was cancelled while this attempt ran and it ended with a
		// retryable failure (its own exit, timeout or a result that raced
		// the cancellation). The cancellation sweep has already run, so a
		// retry would never start: the task is cancelled instead. A
		// finalizer is retried within its own attempts.
		en.to = runmodel.Cancelled
	}
	return en
}

// endTransition builds the transition that stores an attempt's end with
// its evidence (arts, its logs and produced files) and its task's move to
// en.to; a retry is due from now. replayed: the run is a replay.
func endTransition(runners Runners, runID string, wf *workflow.Workflow, task workflow.Task, ti *taskInfo, wr workerResult, en attemptEnd, end, now time.Time, arts []runmodel.ArtifactRecord, replayed bool) runmodel.Transition {
	to, rl := en.to, en.rl
	// Estimated costs from the run's frozen token prices,
	// computed once here and stored; never used by the budget.
	estimateMicros := estimateRun(runners, wf.TokenPrices, task.Config, wr.res.Agent.CostUSD, wr.res.Agent.Usage)
	if r := wr.v.review; r != nil && task.Review != nil {
		r.CostEstimateMicros = estimateRun(runners, wf.TokenPrices, task.Review.Config, r.CostUSD, r.Usage)
	}
	tr := runmodel.Transition{
		RunID: runID, TaskID: task.ID, From: runmodel.Running, To: to, Event: "task." + string(to), At: end,
		FinishAttempt: &runmodel.AttemptFinish{
			N: wr.attempt, Outcome: wr.res.Outcome, ExitCode: wr.res.ExitCode, Error: wr.res.Error,
			Truncated: wr.res.Truncated,
			Artifacts: arts,
			SessionID: wr.res.Agent.SessionID, CostUSD: wr.res.Agent.CostUSD, ErrorClass: wr.res.ErrorClass, Denials: wr.res.Agent.Denials,
			Usage: wr.res.Agent.Usage, CostEstimateMicros: estimateMicros,
			Verdict: wr.v.verdict, VerdictReason: wr.v.reason, Checks: wr.v.checks,
			Violations: wr.v.violations, Review: wr.v.review,
			StallTimeout: wr.res.StallTimeout, Silence: wr.res.Silence,
			ResetAt:    wr.res.ResetAt,
			TreeSHA256: wr.v.tree, CommitSHA: wr.v.commit, CommitNew: wr.v.commitNew,
			PreviousCommitMissing: wr.v.previousMissing,
			Rollback:              wr.v.rollback,
			// Refused at its start, the attempt recorded no process.
			NotStarted: wr.res.NotStarted || wr.grantUnused,
			SpendStop:  wr.res.Agent.SpendStop, LiveMeter: wr.res.Agent.LiveMeter,
		},
	}
	if en.grantReason != "" {
		tr.Detail = map[string]any{"reason": en.grantReason}
		// As for an attempt a crash kept from starting: the attempt
		// that ran nothing does not use up one of the task's attempts
		// (a loop task without an operator limit gets none, since a
		// limit would also end its loop).
		if ti.limit != nil || task.Iterations() == 1 {
			limit := task.MaxAttempts
			if ti.limit != nil {
				limit = *ti.limit
			}
			limit++
			tr.Task.MaxAttempts = &limit
			tr.Detail["max_attempts"] = limit
		}
	}
	if wr.res.ErrorClass == executor.ClassSchemaUnmet {
		tr.FinishAttempt.ResultCheck = wr.v.resultCheck
		tr.FinishAttempt.AssumptionsCheck = wr.v.assumptionsCheck
	}
	if to == runmodel.NeedsHuman {
		tr.FinishAttempt.WaitCause = waitCause(wr.v)
	}
	// What was reported is stored and listed in the event however the
	// attempt ends; only an attempt that waits for them leaves them
	// open.
	tr.FinishAttempt.Assumptions, tr.FinishAttempt.ReviewAssumptions = wr.v.assumptions, wr.v.reviewAssumptions
	if to == runmodel.NeedsHuman && wr.v.waitAssumptions {
		tr.FinishAttempt.AssumptionsState = runmodel.AssumptionOpen
	}
	// The outputs of an attempt that waits for its assumptions are
	// stored with it; they reach dependents once the task succeeds by
	// it.
	if to == runmodel.Succeeded || (to == runmodel.NeedsHuman && wr.v.waitAssumptions) {
		tr.Attempts.Outputs = wr.v.outputs
	}
	switch {
	case to == runmodel.RetryWaiting && rl != nil:
		// Not before the reported reset plus the margin; the attempt is
		// marked as waited, so it is not counted.
		until := rl.Until
		tr.Task.NextRetryAt, tr.FinishAttempt.WaitUntil = &until, &until
		tr.Task.RateLimitWaited = rl.Need
		tr.Detail = map[string]any{"reason": "rate_limit_reset",
			"rate_limit_waited":   (ti.waited + rl.Need).Seconds(),
			"max_rate_limit_wait": task.MaxRateLimitWait.Seconds()}
	case rl != nil && to == runmodel.Failed:
		tr.Detail = map[string]any{"reason": en.rlReason,
			"rate_limit_waited":   ti.waited.Seconds(),
			"rate_limit_wait":     rl.Need.Seconds(),
			"max_rate_limit_wait": task.MaxRateLimitWait.Seconds()}
	case to == runmodel.RetryWaiting && en.iterate:
		// A new iteration starts at once: retry_delay is for rate
		// limits, and a failed check is not one.
		next := now
		tr.Task.NextRetryAt = &next
		tr.Event = "task.iteration"
		tr.Detail = map[string]any{"iteration": ti.iteration + 1, "max_iterations": task.Iterations()}
	case to == runmodel.RetryWaiting:
		next := now.Add(task.RetryDelay)
		tr.Task.NextRetryAt = &next
	}
	if replayed && task.Caps().Replay {
		// No agent ran: the reply and the review are the recording's, and a
		// prompt that drifted is said (D8).
		if tr.Detail == nil {
			tr.Detail = map[string]any{}
		}
		tr.Detail["replayed"] = true
		if d := wr.res.Agent.PromptDrift; d != nil {
			tr.Detail["replay_prompt_drift"] = driftDetail(d)
		}
		if r := wr.v.review; r != nil {
			tr.Detail["review_replayed"] = true
			if d := r.PromptDrift; d != nil {
				tr.Detail["review_replay_prompt_drift"] = driftDetail(d)
			}
		}
	}
	return tr
}

// storeEnd stores an attempt's end. A lane attempt that earned success is
// stored as its lane's readiness instead, and a success on a run tree that
// drifted with the halt. If the end cannot be stored, an infrastructure
// failure is stored in its place, unless the attempt has a judgement. It
// returns the task's new state, the ready lane, if any, and whether the
// orchestration goes on; tr is what was stored.
func (c *coordinator) storeEnd(task workflow.Task, wr workerResult, m finishMode, tr *runmodel.Transition, to runmodel.TaskState, end time.Time) (runmodel.TaskState, *runmodel.LaneRecord, bool) {
	// A lane attempt that earned success makes its lane ready: the task
	// stays Running until its integration.
	var ready *runmodel.LaneRecord
	if c.lc.on && task.Lane() && to == runmodel.Succeeded {
		l := c.lc.lanes[task.ID]
		l.State, l.Attempt, l.LaneTip = runmodel.LaneReady, wr.attempt, wr.v.commit
		ready = &l
		tr.To, tr.Event, tr.Detail = runmodel.Running, runmodel.EventLaneReady, readyDetail(l)
	}
	m.annotate(tr)
	var err error
	switch {
	case ready != nil:
		_, err = c.store.RecordLaneStep(c.pctx, runmodel.LaneStep{RunID: c.runID, At: end, Transition: tr, Lane: ready})
	case m.drift != nil && to == runmodel.Succeeded:
		// The run's tree is not the judged tree any more: the success is
		// stored with the expected tree and the halt, so no state shows
		// the success without the drift.
		_, err = c.store.RecordLaneStep(c.pctx, runmodel.LaneStep{RunID: c.runID, At: end, Transition: tr,
			Tree: &runmodel.ExpectedTree{TreeSHA256: wr.v.tree, Tip: wr.v.commit},
			Halt: &runmodel.Halt{Reason: runmodel.HaltRunTreeChanged, Task: task.ID, Judged: true, Paths: m.drift}})
		if err == nil && c.lc.halt == nil {
			c.lc.halt = &runmodel.Halt{Reason: runmodel.HaltRunTreeChanged, Task: task.ID, At: end, Judged: true, Paths: m.drift}
		}
		if err == nil {
			c.lc.expected = &runmodel.ExpectedTree{TreeSHA256: wr.v.tree, Tip: wr.v.commit}
		}
	default:
		_, err = c.store.Transition(c.pctx, *tr)
	}
	if err == nil && ready != nil {
		c.lc.lanes[task.ID] = *ready
		c.lc.queue = append(c.lc.queue, task.ID)
		c.log.Info("lane ready", "run", c.runID, "task", task.ID, "generation", ready.Generation, "commit", ready.LaneTip)
		return runmodel.Running, ready, true
	}
	if err == nil {
		return to, ready, true
	}
	if m.sum != "" {
		// The judgement is stored: no other result may replace it. The
		// run stops with the attempt open, and the next resume
		// completes it from the judgement.
		c.abort(fmt.Errorf("persist the result of task %q (its judgement is kept for resume): %w", task.ID, err))
		return to, ready, false
	}
	// The result could not be stored, so the task must not be reported
	// as succeeded. Try to record an infrastructure failure instead.
	c.log.Error("persist result failed", "task", task.ID, "error", err)
	*tr = unstoredEnd(*tr, err)
	if _, err2 := c.store.Transition(c.pctx, *tr); err2 != nil {
		c.abort(fmt.Errorf("persist result for task %q: %w", task.ID, errors.Join(err, err2)))
		return to, ready, false
	}
	return runmodel.Failed, ready, true
}

// unstoredEnd is the infrastructure failure stored in place of an
// attempt's end tr that could not be stored for err. It keeps only the
// outcome and plain values: the evidence (artifacts, checks, verdict) may
// be what failed to store, and would fail the same way again.
func unstoredEnd(tr runmodel.Transition, err error) runmodel.Transition {
	tr.To, tr.Event, tr.Task.NextRetryAt, tr.Attempts.Outputs, tr.Task.RateLimitWaited = runmodel.Failed, "task.failed", nil, nil, 0
	fin := *tr.FinishAttempt
	tr.FinishAttempt = &runmodel.AttemptFinish{
		N: fin.N, Outcome: executor.OutcomeInfraError, ExitCode: fin.ExitCode, Truncated: fin.Truncated,
		Error: "failed to persist result: " + err.Error(),
		// Plain values that cannot be what failed: keep what was spent,
		// and the anchor: the run commit exists whatever happens to
		// the record.
		SessionID: fin.SessionID, CostUSD: fin.CostUSD,
		Usage: fin.Usage, CostEstimateMicros: fin.CostEstimateMicros,
		TreeSHA256: fin.TreeSHA256, CommitSHA: fin.CommitSHA, CommitNew: fin.CommitNew,
		// The rollback record is plain values too, and the only
		// record of what the attempt started from.
		Rollback: fin.Rollback,
		// So is whether the program ran at all.
		NotStarted: fin.NotStarted,
		// And what the meter measured: the run's measured excess
		// is derived from the events.
		SpendStop: fin.SpendStop, LiveMeter: fin.LiveMeter,
	}
	if r := fin.Review; r != nil {
		// What the reviewer spent stays counted, without the rest.
		tr.FinishAttempt.Review = &runmodel.ReviewRecord{Runner: r.Runner, Model: r.Model, Outcome: r.Outcome,
			Verdict: r.Verdict, CostUSD: r.CostUSD, Usage: r.Usage, CostEstimateMicros: r.CostEstimateMicros,
			StartedAt: r.StartedAt, TreeSHA256: r.TreeSHA256,
			// The diff base is plain values too.
			BaseAttempt: r.BaseAttempt, BaseTreeSHA256: r.BaseTreeSHA256,
			ChangedPaths: r.ChangedPaths, AttemptChangedPaths: r.AttemptChangedPaths, BetweenChangedPaths: r.BetweenChangedPaths,
			SpendStop: r.SpendStop, LiveMeter: r.LiveMeter}
	}
	return tr
}

// settleEnd applies a stored end tr to the coordinator's state: the task's
// state and progress, the run commit, the run budget and the live spend
// stop. iterate: a new iteration of the task starts.
func (c *coordinator) settleEnd(task workflow.Task, ti *taskInfo, wr workerResult, m finishMode, tr runmodel.Transition, to runmodel.TaskState, iterate bool, ready *runmodel.LaneRecord) {
	ti.state = to
	if to != runmodel.Succeeded && ready == nil {
		// After the end is stored, from the stored record.
		c.hist.writeFailureNote(c.pctx, c.runID, task, wr.attempt)
	}
	if tr.FinishAttempt.CommitSHA != "" && !(c.lc.on && task.Lane()) {
		// A lane's commit reaches the run's branch only with its merge.
		c.lastCommit = tr.FinishAttempt.CommitSHA
	}
	waited := to == runmodel.RetryWaiting && tr.FinishAttempt.WaitUntil != nil
	if waited {
		// Not a counted attempt.
		ti.attempts--
		ti.iterAttempts--
		ti.waited += tr.Task.RateLimitWaited
	}
	// An attempt that ended in its lane's setup started no program: it
	// counts against nothing.
	setupFailed := tr.FinishAttempt.ErrorClass == executor.ClassSetupFailed
	if setupFailed {
		ti.attempts--
		ti.iterAttempts--
	}
	// No agent ran after a failed setup or a refused start: the budget is
	// about agents that started.
	c.spend.endAttempt(task, wr, tr.FinishAttempt, setupFailed || tr.FinishAttempt.NotStarted, waited)
	if iterate {
		ti.iteration++
		ti.iterAttempts = 0
	}
	ti.next = time.Time{}
	if tr.Task.NextRetryAt != nil {
		ti.next = *tr.Task.NextRetryAt
	}
	c.log.Info("task finished", "run", c.runID, "task", task.ID, "attempt", wr.attempt,
		"outcome", wr.res.Outcome, "class", wr.res.ErrorClass, "state", to, "recovered", m.recovered)
	attemptHook("attempt:finished:" + task.ID)
}

// interrupt ends a judged attempt whose prepared commit could not be
// published: the task waits for the operator, with the evidence kept
// and no commit recorded.
func (c *coordinator) interrupt(wr workerResult, m finishMode, pe *gitmodel.PublishError) {
	task, _ := c.wf.Task(wr.task)
	ti := c.info[task.ID]
	c.leaveLanes(task, m)
	class := executor.ClassBranchMoved
	if errors.Is(pe, gitmodel.ErrCommitMissing) {
		class = executor.ClassCommitMissing
	}
	outRel, errRel := logPaths(c.runID, task.ID, wr.attempt)
	end := c.clock.Now()
	fin := &runmodel.AttemptFinish{
		N: wr.attempt, Outcome: executor.OutcomeInfraError, ExitCode: wr.res.ExitCode, ErrorClass: class,
		Error:     "the attempt was judged, but its run commit could not be published: " + pe.Error(),
		Truncated: wr.res.Truncated,
		Artifacts: append(c.requests.logArtifacts(outRel, errRel), c.requests.producedArtifacts(task.ID, wr.res.Artifacts)...),
		SessionID: wr.res.Agent.SessionID, CostUSD: wr.res.Agent.CostUSD, Denials: wr.res.Agent.Denials, Usage: wr.res.Agent.Usage,
		CostEstimateMicros: estimateRun(c.runners, c.wf.TokenPrices, task.Config, wr.res.Agent.CostUSD, wr.res.Agent.Usage),
		Verdict:            wr.v.verdict, VerdictReason: wr.v.reason, Checks: wr.v.checks, Review: wr.v.review,
		TreeSHA256: wr.v.tree, Rollback: wr.v.rollback, SpendStop: wr.res.Agent.SpendStop, LiveMeter: wr.res.Agent.LiveMeter,
	}
	if r := wr.v.review; r != nil && task.Review != nil {
		r.CostEstimateMicros = estimateRun(c.runners, c.wf.TokenPrices, task.Review.Config, r.CostUSD, r.Usage)
	}
	detail := map[string]any{"reason": string(class), "branch": pe.Branch, "head_ref": pe.HEAD,
		"parent": pe.Parent, "commit": pe.Commit, "head": pe.Head}
	tr := runmodel.Transition{RunID: c.runID, TaskID: task.ID, From: runmodel.Running, To: runmodel.Interrupted, Event: "task.interrupted", At: end,
		Detail: detail, FinishAttempt: fin}
	m.annotate(&tr)
	if _, err := c.store.Transition(c.pctx, tr); err != nil {
		c.abort(fmt.Errorf("persist the interruption of task %q (its judgement is kept for resume): %w", task.ID, err))
		return
	}
	ti.state, ti.next = runmodel.Interrupted, time.Time{}
	c.spend.endAttempt(task, wr, fin, false, false)
	c.hist.writeFailureNote(c.pctx, c.runID, task, wr.attempt)
	c.log.Warn("judged attempt interrupted: its run commit could not be published", "run", c.runID, "task", task.ID,
		"attempt", wr.attempt, "reason", class, "error", pe.Error())
}

// publishAndFinish is the commit step of a judged attempt, then its
// finish: the one path of a run and of resume.
func (c *coordinator) publishAndFinish(wr workerResult, m finishMode, j rules.Judgement) {
	if a := j.Anchor; a.Publishes() {
		msg := gitmodel.Message{Run: c.runID, Task: j.Task, Attempt: j.Attempt}.Reflog()
		if err := c.repo.Publish(c.pctx, a.Root, a.Branch, gitmodel.Prepared{Parent: a.Parent, Commit: a.Commit, Unchanged: a.Unchanged}, msg); err != nil {
			var pe *gitmodel.PublishError
			if !errors.As(err, &pe) {
				c.abort(fmt.Errorf("publish the run commit of task %q: %w", j.Task, err))
				return
			}
			c.interrupt(wr, m, pe)
			return
		}
		if m.recovered {
			attemptHook("recover:published:" + j.Task)
		} else {
			attemptHook("attempt:published:" + j.Task)
		}
	}
	if m.compare != nil {
		m.compare(&m)
		if c.fatal != nil {
			return
		}
	}
	c.finish(wr, m)
}

// complete ends an attempt whose worker returned: its judgement is
// stored before anything else of its end.
func (c *coordinator) complete(wr workerResult) {
	j := judgementOf(wr, c.clock.Now())
	record, sum, err := j.Seal()
	if err == nil {
		err = c.store.RecordJudgement(c.pctx, c.runID, wr.task, wr.attempt, record, judgedDetail(j, sum, wr), j.JudgedAt)
	}
	if err != nil {
		// Without a judgement nothing is published: the attempt ends as
		// an infrastructure failure that says so.
		c.log.Error("store the judgement failed", "run", c.runID, "task", wr.task, "error", err)
		wr.res.Outcome, wr.res.ErrorClass = executor.OutcomeInfraError, ""
		wr.res.Error = "the judgement could not be stored, so the attempt's evidence was not used: " + err.Error()
		wr.v.commit, wr.v.commitNew, wr.v.branch = "", false, ""
		c.finish(wr, finishMode{notJudged: true})
		return
	}
	attemptHook("attempt:judged:" + wr.task)
	c.publishAndFinish(wr, finishMode{sum: sum, judgedAt: j.JudgedAt}, j)
}

// leaveLanes counts an attempt's end out of the lanes' running attempts. A
// recovered attempt was not counted as running.
func (c *coordinator) leaveLanes(task workflow.Task, m finishMode) {
	if !c.lc.on || m.recovered {
		return
	}
	if task.Lane() {
		c.lc.laneRunning--
	} else {
		c.lc.treeRunning--
	}
}
