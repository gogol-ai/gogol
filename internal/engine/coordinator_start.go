package engine

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// launch starts the next attempt of task: what it starts with is gathered,
// its start is stored and counted, then a worker runs it and sends its
// result on c.results.
func (c *coordinator) launch(task workflow.Task) {
	p, ok := c.planAttempt(task)
	if !ok {
		return
	}
	attemptID, ok := c.storeStart(p)
	if !ok {
		return
	}
	c.countStart(p)
	c.log.Info("task started", "run", c.runID, "task", task.ID, "attempt", p.n, "iteration", c.info[task.ID].iteration)
	if p.inputErr != nil {
		now := c.clock.Now()
		// No program was started for it.
		res := executor.Result{Outcome: executor.OutcomeInfraError, StartedAt: now, FinishedAt: now, NotStarted: true,
			Error: "inputs could not be delivered, so the task did not run: " + p.inputErr.Error()}
		go func() { c.results <- workerResult{task: task.ID, attempt: p.n, res: res} }()
		return
	}
	c.startWorker(p, attemptID)
}

// attemptPlan is what the next attempt of a task starts with, gathered
// before its start is stored.
type attemptPlan struct {
	task           workflow.Task
	n              int
	outRel, errRel string
	// dir is where the attempt runs, anc how its run commit is anchored and
	// prev the run commit it follows ("" in a lane).
	dir  string
	anc  anchoring
	prev string
	ls   laneStart
	// The session the attempt continues, if any (none in a new
	// generation of a lane).
	session, feedback string
	sessionCost       *float64
	hist              *attemptHistory
	decisions         string
	inputs            []executor.Input
	links             []runmodel.InputLink
	// inputErr: an input could not be delivered; the attempt is started
	// and recorded, then fails as an infrastructure error.
	inputErr     error
	rollbackFrom int
	el           Eligibility
	cp           checkpointing
}

// placeAttempt decides where the next attempt of task runs. A lane task
// works in its lane, made for its first attempt and after a failed
// integration; an attempt in the run's tree after lanes ran starts only on
// the expected tree. ok is false when the attempt does not
// start: the task failed at its start (c.relook is set), or the
// orchestration aborted.
func (c *coordinator) placeAttempt(task workflow.Task, ti *taskInfo) (p attemptPlan, ok bool) {
	p = attemptPlan{task: task, n: ti.stored + 1, dir: c.workDir, anc: c.anc, prev: c.lastCommit}
	p.outRel, p.errRel = logPaths(c.runID, task.ID, p.n)
	if c.lc.on && task.Lane() {
		ls, err := c.lc.prepare(c.pctx, task, ti.state)
		if err != nil {
			if errors.Is(err, errHalted) {
				ti.state, ti.next = runmodel.Failed, time.Time{}
				c.relook = true
				return p, false
			}
			c.abort(fmt.Errorf("lane of task %q: %w", task.ID, err))
			return p, false
		}
		p.ls, p.dir, p.prev = ls, ls.workDir, ""
		p.anc = anchoring{on: true, wt: &runmodel.Worktree{Root: ls.lane.Path, Branch: ls.lane.Branch}, lane: gitmodel.LaneName(task.ID, ls.lane.Generation), generation: ls.lane.Generation}
	} else if c.lc.on && !c.lc.dirty {
		tc, err := c.lc.checkTree(c.pctx)
		if err != nil {
			c.abort(fmt.Errorf("check the run's tree before task %q: %w", task.ID, err))
			return p, false
		}
		if tc.changed != nil {
			if err := c.lc.failTreeTask(c.pctx, task.ID, ti.state, tc.changed); err != nil {
				c.abort(err)
				return p, false
			}
			ti.state, ti.next = runmodel.Failed, time.Time{}
			c.relook = true
			return p, false
		}
	}
	return p, true
}

// planAttempt gathers what the next attempt of task starts with: where it
// runs, the session it continues, what it is told of earlier attempts,
// decisions and inputs, its rollback and whether it is rollback-eligible.
func (c *coordinator) planAttempt(task workflow.Task) (attemptPlan, bool) {
	ti := c.info[task.ID]
	p, ok := c.placeAttempt(task, ti)
	if !ok {
		return p, false
	}
	var err error
	p.session, p.feedback, p.sessionCost, err = c.requests.continuation(c.pctx, c.runID, task, ti.iteration)
	if err != nil {
		c.abort(fmt.Errorf("load the session task %q continues: %w", task.ID, err))
		return p, false
	}
	if p.ls.created && p.ls.lane.Generation > 1 {
		// A new generation starts a new session.
		p.session, p.feedback, p.sessionCost = "", "", nil
	}
	// An agent attempt that starts a new session after earlier attempts
	// of its task is told about them: collected here, rendered
	// by the worker after its rollback, if any.
	if task.Caps().Session && p.session == "" && ti.stored > 0 {
		if p.hist, err = c.hist.collect(c.pctx, c.runID, task); err != nil {
			c.abort(fmt.Errorf("load the earlier attempts of task %q: %w", task.ID, err))
			return p, false
		}
	}
	// The operator's decisions on the task's assumptions go to every
	// later attempt, whole.
	if task.UnderAssumptionApproval() && ti.stored > 0 {
		rows, err := c.store.Assumptions(c.pctx, c.runID, task.ID)
		if err != nil {
			c.abort(fmt.Errorf("load the assumptions of task %q: %w", task.ID, err))
			return p, false
		}
		p.decisions = decisionsBlock(rows)
	}
	// The outputs of earlier tasks this attempt receives. One that
	// cannot be delivered ends the attempt without running it: the
	// attempt is started and recorded, then fails as an infrastructure
	// error, so the cause is stored and no input is ever silently empty.
	if len(task.Inputs) > 0 {
		if p.inputs, p.links, p.inputErr = c.requests.resolveInputs(c.pctx, c.runID, c.wf, task); p.inputErr != nil {
			p.inputs, p.links = nil, nil
		}
	}
	// An attempt gogol starts on its own after a failed one of a task
	// that rolls back starts with a rollback; the attempt it
	// rolls back is stored with the start, the marker recovery uses.
	if p.inputErr == nil {
		if p.rollbackFrom, err = c.rollbacks.rollbackFrom(c.pctx, c.runID, task, ti.state, ti.limit != nil, ti.stored); err != nil {
			c.abort(fmt.Errorf("load the attempts of task %q: %w", task.ID, err))
			return p, false
		}
	}
	// Whether the attempt is rollback-eligible, decided now and stored
	// with it; an eligible attempt takes a git checkpoint
	// in its worktree, the lane's for a lane task (D4).
	p.el = rollbackEligible(c.run, c.wf, task, runnerOf(c.runners, task), c.refFormat)
	if p.el.Eligible {
		p.cp = checkpointing{on: true, wt: c.run.Worktree}
		if c.lc.on && task.Lane() {
			p.cp.wt = &runmodel.Worktree{Root: p.ls.lane.Path, Branch: p.ls.lane.Branch}
		}
	}
	return p, true
}

// storeStart stores the start of the planned attempt with the task's move
// to Running, and the lane it made, if any, in one transaction. ok is false
// when it could not be stored and the orchestration aborted.
func (c *coordinator) storeStart(p attemptPlan) (attemptID int64, ok bool) {
	task, ti := p.task, c.info[p.task.ID]
	var detail map[string]any
	if task.Rule() == workflow.TriggerAllDone && len(task.DependsOn) > 0 {
		// What the task started on, for status: stored with
		// the start, in the same transaction.
		deps := make(map[string]any, len(task.DependsOn))
		for _, d := range task.DependsOn {
			deps[d] = string(c.info[d].state)
		}
		detail = map[string]any{"trigger_rule": task.Rule(), "dependencies": deps, "cancelling": c.cancelled}
	}
	start := runmodel.Transition{
		RunID: c.runID, TaskID: task.ID, From: ti.state, To: runmodel.Running, Event: "task.running", At: c.clock.Now(),
		Detail: detail,
		StartAttempt: &runmodel.AttemptStart{StdoutPath: p.outRel, StderrPath: p.errRel, Iteration: ti.iteration,
			ContinuedSession: p.session, Inputs: p.links, RollbackFrom: p.rollbackFrom, RollbackEligible: p.cp.on},
	}
	var err error
	if p.ls.created {
		// lane.created is recorded with the attempt's start.
		l := p.ls.lane
		ev := map[string]any{"generation": l.Generation, "base": l.Base, "branch": l.Branch, "path": l.Path, "attempt": p.n}
		if l.Leftover != "" {
			ev["leftover"] = l.Leftover
		}
		attemptID, err = c.store.RecordLaneStep(c.pctx, runmodel.LaneStep{RunID: c.runID, At: start.At, Transition: &start, Lane: &l,
			Events: []runmodel.StepEvent{{TaskID: task.ID, Type: runmodel.EventLaneCreated, Detail: ev}}})
	} else {
		attemptID, err = c.store.Transition(c.pctx, start)
	}
	if err != nil {
		c.abort(fmt.Errorf("persist task.running for task %q: %w", task.ID, err))
		return 0, false
	}
	return attemptID, true
}

// countStart applies a stored start to the coordinator's state: the task's
// progress, the run budget, the running counts and the lanes.
func (c *coordinator) countStart(p attemptPlan) {
	task, ti := p.task, c.info[p.task.ID]
	ti.state, ti.stored = runmodel.Running, p.n
	ti.attempts++
	ti.iterAttempts++
	c.spend.startAttempt(task)
	c.running++
	if c.lc.on {
		if task.Lane() {
			c.lc.lanes[task.ID] = p.ls.lane
			c.lc.laneRunning++
		} else {
			c.lc.treeRunning++
			c.lc.dirty = true
		}
	}
	// A lane is guarded, but works in its own tree: lanes run beside
	// each other.
	c.guardedRunning = task.Exclusive() && !task.Lane()
}

// attemptRequest builds the request of a stored attempt. grantUnused is set
// by the worker when the attempt, on a retry granted after a done_if probe,
// is refused at its start.
func (c *coordinator) attemptRequest(p attemptPlan, attemptID int64, spend *attemptSpend) (req executor.Request, grantUnused *atomic.Bool) {
	task := p.task
	req = c.requests.attemptRequest(c.runID, p.dir, task, p.n, c.info[task.ID].iteration, p.outRel, p.errRel)
	if task.Lane() && c.lc.on {
		req.LaneBase = p.ls.lane.Base
	}
	req.AttemptID = attemptID
	req.Inputs = p.inputs
	if agentPart(task) {
		if spend != nil {
			req.Agent.Spend = spend.workMeter()
		}
		req.Agent.ContinueSession, req.Agent.Feedback, req.Agent.SessionCostUSD = p.session, p.feedback, p.sessionCost
		req.Agent.Decisions = p.decisions
		// The attempt's notes say when its rollback eligibility rests on
		// the runner's own confinement.
		req.Agent.TrustedOwnSandbox = p.el.Trusted
	}
	// An attempt on a retry granted after a done_if probe: the
	// worker is told so here, once; it never reads the set itself.
	onGrant := c.grants.onGrant(task.ID)
	grantUnused = new(atomic.Bool)
	ctx, pctx, stateDir, store := c.ctx, c.pctx, c.stateDir, c.store
	// Called from the worker goroutine before the command starts. It only
	// writes the attempt's process fields (never task state), so the
	// coordinator remains the single writer of task state. If recording
	// fails the command is not run: a process we could not record would be
	// undetectable as an orphan.
	// The answer that granted a retry holds only within its resume, and
	// a finalizer's own context does not see the resume's cancellation.
	// So an attempt on a grant asks the resume's context itself, twice:
	// before its process is recorded (then none is), and again just
	// before the program is released, since the resume may be cancelled
	// while the process is being recorded. After the release the grant
	// is used.
	refuseGrant := func() error {
		if onGrant && ctx.Err() != nil {
			grantUnused.Store(true)
			return errors.New("the resume was cancelled before the retry granted after the done_if probe started")
		}
		return nil
	}
	req.BeforeRelease = refuseGrant
	req.Started = func(pr executor.Process) error {
		if err := refuseGrant(); err != nil {
			return err
		}
		marker := ""
		if pr.Marker != "" {
			if rel, err := filepath.Rel(stateDir, pr.Marker); err == nil {
				marker = rel
			}
		}
		return store.SetAttemptProcess(pctx, attemptID, pr.PGID, pr.StartTime, marker)
	}
	if c.wf.Sandbox && task.Caps().Sandboxed {
		req.Sandbox = &executor.Sandbox{StateDir: c.stateDir, Write: c.wf.SandboxWrite, DenyRead: c.wf.DeniedRead()}
	}
	return req, grantUnused
}

// startWorker starts the worker of a stored attempt. The worker gets copies
// of what it needs and touches no field of the coordinator but its
// channels.
func (c *coordinator) startWorker(p attemptPlan, attemptID int64) {
	task, n := p.task, p.n
	// The meters of the live spend stop: the work's in the request, the
	// attempt's handle in the worker's context for its review.
	spend := c.spend.meter(attemptID, task)
	if spend != nil {
		c.meters.Add(1)
	}
	req, grantUnused := c.attemptRequest(p, attemptID, spend)
	wctx := c.runCtx
	if task.AlwaysRun {
		wctx = c.finCtx
	}
	wctx = withAttemptSpend(wctx, spend)
	// A lane is prepared before its attempt's program: in
	// the worker, so that other lanes go on meanwhile.
	laneSetup := c.lc.on && task.Lane() && c.wf.Setup != nil
	if laneSetup {
		c.spend.holdSetup(task.ID, n)
	}
	w, anchors, setups, runID, setup, results, prepared := c.worker, c.anchors, c.setups, c.runID, c.wf.Setup, c.results, c.prepared
	go func() {
		if laneSetup {
			if res, failed := setups.prepareLane(wctx, runID, setup, task, p.ls); failed {
				results <- workerResult{task: task.ID, attempt: n, res: res, attemptID: attemptID}
				return
			}
			prepared <- setupDone{task.ID, n}
		}
		res, v := w.work(wctx, task, req, p.rollbackFrom, p.hist, p.cp)
		// The anchor is the last step, still in the worker: an exclusive
		// task's exclusive window lasts until its result is received.
		anchors.anchor(wctx, p.anc, task, req, p.prev, &res, &v)
		// Still in the exclusive window: the tree as this attempt left
		// it, from which a later attempt's review tells what changed
		// between the task's attempts.
		w.recordEnd(wctx, task, req, v.ended)
		results <- workerResult{task: task.ID, attempt: n, res: res, v: v, grantUnused: grantUnused.Load(), attemptID: attemptID}
	}()
}

// refuse fails a task whose next agent attempt does not fit the run
// budget, without starting it. Dependents are blocked by the loop.
func (c *coordinator) refuse(task workflow.Task, r *runmodel.Refusal) {
	ti := c.info[task.ID]
	_, err := c.store.Transition(c.pctx, runmodel.Transition{
		RunID: c.runID, TaskID: task.ID, From: ti.state, To: runmodel.Failed, Event: "task.failed", At: c.clock.Now(),
		Detail: map[string]any{"error_class": string(executor.ClassBudget), "reason": r.String()},
		Task:   runmodel.TaskChanges{Refusal: r},
	})
	if err != nil {
		c.abort(fmt.Errorf("persist budget refusal for task %q: %w", task.ID, err))
		return
	}
	ti.state, ti.next = runmodel.Failed, time.Time{}
	c.log.Warn("agent attempt refused by the run budget", "run", c.runID, "task", task.ID, "reason", r.String())
}
