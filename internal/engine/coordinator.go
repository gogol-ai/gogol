package engine

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// coordinator drives one orchestration of a run: it schedules tasks, starts
// their attempts, judges and stores their ends, and integrates lanes, until
// nothing more can run. It lives for one call of orchestrate, and only its
// goroutine, the caller of drive, reads and changes its fields. Workers get
// copies of what they need, and read only the fields set before the first
// of them starts (the contexts, the channels and the run's identity).
type coordinator struct {
	// What the orchestration uses of the engine, and nothing else of it:
	// the store, whose task state it alone writes while it runs, the
	// repository, the frozen runners, and the count of meters it made.
	runParts
	store   coordStore
	repo    coordRepo
	runners Runners
	meters  *atomic.Int64
	// ctx is the caller's context: its cancellation cancels the run.
	ctx context.Context
	// pctx is for persistence, which must work even after ctx is
	// cancelled: cancellation outcomes still have to be recorded.
	pctx    context.Context
	runID   string
	workDir string
	wf      *workflow.Workflow
	run     runmodel.RunRecord
	// grants are the retries this resume granted after a done_if probe
	// and the tasks an unused one left for the next resume.
	grants probeGrants
	// treeHeld: the task whose interrupted attempt's rollback is pending in
	// the run's tree. Until it is rolled back or abandoned,
	// nothing may change that tree, or the rollback, decided later, would
	// take another task's changes for the attempt's and undo them: no task
	// starts and no lane is integrated, and the orchestration ends once
	// nothing runs.
	treeHeld string

	info map[string]*taskInfo
	// lastCommit is the run commit recorded last, for
	// previous_commit_missing.
	lastCommit string
	// spend is the run budget, the live spend stop and the reservations of
	// the lanes in their setup.
	spend runSpend
	// replayed: a replayed run computes every wait as recorded but sleeps
	// none of them, and marks its agents' completion events
	// (D13).
	replayed bool
	anc      anchoring
	// refFormat is the repository's ref store, for the eligibility of the
	// attempts created here.
	refFormat string
	// lc holds the lanes: their records, the expected tree, the
	// halt and the order of the ready lanes.
	lc *laneCoord

	cancelled bool

	// Attempts run under runCtx, which the first cancellation stops, except
	// those of always_run tasks (finalizers): they run under
	// finCtx, which only a fatal error stops, so that a cleanup is not cut
	// short by the cancellation it cleans up after. Each attempt keeps its
	// task's timeout; a second signal ends gogol itself.
	runCtx, finCtx          context.Context
	stopRun, stopFinalizers context.CancelFunc
	results                 chan workerResult
	// prepared receives the word of a worker past its lane's setup
	// (runSpend.settingUp).
	prepared chan setupDone
	// integrated receives the result of the integration worker; at most
	// one integration runs at a time.
	integrated chan integrationResult
	// relook: a task changed state at its start without starting (a lane
	// whose making halted the run); the loop looks at the tasks again.
	relook bool
	// stuck: an intent's move failed in this orchestration, or in the
	// resume that started it; it is left for a resume.
	stuck   bool
	running int
	// guardedRunning: a guarded or reviewed attempt is running, and
	// nothing else may start until its comparison (and review) is done.
	guardedRunning bool
	// fatal ends the orchestration once nothing runs; the run is left
	// running for resume.
	fatal error
}

// setupDone says that the worker of an attempt is past its lane's setup.
type setupDone struct {
	task    string
	attempt int
}

// orchestrate drives the run. The caller must hold the run lock. granted
// names the tasks whose retry this resume granted after their done_if probe
// answered not_done; nil for a new run. Only this goroutine, the
// coordinator, reads and changes it.
func (e *Engine) orchestrate(ctx context.Context, runID, workDir string, wf *workflow.Workflow, granted map[string]bool, intentStuck bool, treeHeld string) (Result, error) {
	c, err := e.newCoordinator(ctx, runID, workDir, wf, granted, intentStuck, treeHeld)
	if err != nil {
		return Result{}, err
	}
	defer c.stopWorkers()
	return c.drive()
}

// newCoordinator loads what an orchestration of the run starts from: the
// tasks' states and progress, the run budget, the lanes, the live spend
// stop; and marks that from here on attempts are judged.
func (e *Engine) newCoordinator(ctx context.Context, runID, workDir string, wf *workflow.Workflow, granted map[string]bool, intentStuck bool, treeHeld string) (*coordinator, error) {
	c := &coordinator{
		runParts: e.runParts(), store: e.store, repo: e.repo, runners: e.runners, meters: &e.metersMade,
		ctx: ctx, pctx: context.WithoutCancel(ctx),
		runID: runID, workDir: workDir, wf: wf, treeHeld: treeHeld,
		stuck:  intentStuck,
		grants: probeGrants{granted: granted, awaitsProbe: map[string]bool{}},
		spend:  runSpend{settingUp: map[string]int{}},
	}
	if err := c.markProtocol(c.pctx, runID); err != nil {
		return nil, fmt.Errorf("record the judgement protocol: %w", err)
	}
	recs, err := e.store.TaskRuns(c.pctx, runID)
	if err != nil {
		return nil, fmt.Errorf("load tasks: %w", err)
	}
	c.info = make(map[string]*taskInfo, len(recs))
	var lastCommitID int64
	for _, r := range recs {
		t, _ := wf.Task(r.TaskID)
		var atts []runmodel.AttemptRecord
		if r.Attempts > 0 {
			if atts, err = e.store.Attempts(c.pctx, runID, r.TaskID); err != nil {
				return nil, fmt.Errorf("load attempts of task %q: %w", r.TaskID, err)
			}
		}
		if !t.Lane() {
			// A lane's run commit is on its own branch; the run's branch
			// gets it with the lane's merge (below).
			c.lastCommit, lastCommitID = lastRunCommit(atts, c.lastCommit, lastCommitID)
		}
		ti := &taskInfo{state: r.State, progress: progressFrom(t, atts, r.MaxAttempts), stored: r.Attempts, waited: r.RateLimitWaited}
		if r.NextRetryAt != nil {
			ti.next = *r.NextRetryAt
		}
		c.info[r.TaskID] = ti
	}

	if c.run, err = e.store.GetRun(c.pctx, runID); err != nil {
		return nil, fmt.Errorf("load run: %w", err)
	}
	c.spend.limits = EffectiveLimits(c.run, wf)
	c.replayed = c.run.Replay != nil
	c.anc = c.anchors.anchoringFor(c.pctx, c.run, workDir)
	c.refFormat = refFormatOf(c.pctx, c.repo, c.run)
	if c.lc, err = e.laneDeps().load(c.pctx, c.run, wf, workDir); err != nil {
		return nil, err
	}
	if err := c.lc.recordAdopted(c.pctx); err != nil {
		return nil, err
	}
	c.lc.gate = make(chan chan struct{})
	c.lastCommit = c.lc.latestCommit(c.pctx, c.lastCommit)
	if c.spend.budget, err = LoadBudget(c.pctx, e.store, runID, wf); err != nil {
		return nil, err
	}
	if wf.LiveSpendStop {
		evs, err := e.store.Events(c.pctx, runID)
		if err != nil {
			return nil, fmt.Errorf("load the journal for the measured excess: %w", err)
		}
		c.spend.live = newLiveSpend(c.runners, wf.TokenPrices, c.spend.limits, c.spend.budget, measuredExcess(evs))
	}

	c.runCtx, c.stopRun = context.WithCancel(ctx)
	c.finCtx, c.stopFinalizers = context.WithCancel(context.WithoutCancel(ctx))
	c.results = make(chan workerResult, len(wf.Tasks))
	c.prepared = make(chan setupDone, len(wf.Tasks))
	c.integrated = make(chan integrationResult, 1)
	return c, nil
}

// drive completes the attempts a dead orchestrator left judged, then runs
// rounds until nothing more can run, and stores the run's status.
func (c *coordinator) drive() (Result, error) {
	if err := c.completeJudged(); err != nil {
		return Result{RunID: c.runID}, err
	}
	for {
		c.relook = false
		c.sweep()
		heldBack, refused := c.schedule()
		if refused || c.relook {
			// A refused task may block others, and nothing else changes
			// before they are looked at.
			continue
		}
		c.startIntegration()
		if c.over() {
			break
		}
		c.wait(heldBack)
	}
	return c.end()
}

// abort records a fatal error and stops every worker.
func (c *coordinator) abort(err error) {
	c.fatal = err
	c.stopWorkers()
}

func (c *coordinator) stopWorkers() {
	c.stopRun()
	c.stopFinalizers()
}

// states is the tasks' states as their dependents see them.
func (c *coordinator) states() map[string]runmodel.TaskState {
	m := make(map[string]runmodel.TaskState, len(c.info))
	for id, ti := range c.info {
		m[id] = c.grants.seenAs(id, ti.state, c.cancelled)
	}
	return m
}

// sweeping reports whether only finalizers may start, as during a
// cancellation.
func (c *coordinator) sweeping() bool { return c.cancelled || c.lc.halted() }

// sweep makes the moves of a round that start nothing: what a halt or the
// cancellation cancels, and the tasks a failure blocks.
func (c *coordinator) sweep() {
	if c.fatal == nil && c.lc.halted() {
		// A halt cancels what has not started; finalizers
		// follow the rules of a cancellation, except that under a changed
		// run tree none runs on it.
		for _, t := range c.wf.Tasks {
			s := c.info[t.ID].state
			if (s != runmodel.Pending && s != runmodel.RetryWaiting) || c.fatal != nil {
				continue
			}
			if !t.AlwaysRun || c.lc.halt.Reason == runmodel.HaltRunTreeChanged {
				c.move(t, runmodel.Cancelled, "task.cancelled", map[string]any{"reason": "halted: " + c.lc.halt.Reason, "halt_task": c.lc.halt.Task})
			}
		}
	}
	if c.ctx.Err() != nil && !c.cancelled {
		c.cancelled = true
		// Pending and retry-waiting tasks are cancelled, except the
		// finalizers (always_run), which run once their dependencies
		// have settled.
		// A task whose retry was granted after its done_if probe does
		// not start on that grant once the resume is cancelled, finalizer
		// or not: the next resume probes it again.
		for _, t := range c.wf.Tasks {
			s := c.info[t.ID].state
			if (s != runmodel.Pending && s != runmodel.RetryWaiting) || c.fatal != nil {
				continue
			}
			switch {
			case c.grants.onGrant(t.ID):
				c.move(t, runmodel.Cancelled, "task.cancelled", map[string]any{"reason": reasonGrantUnused})
			case !t.AlwaysRun:
				c.move(t, runmodel.Cancelled, "task.cancelled", nil)
			}
		}
	}
	sweeping := c.sweeping()
	if c.fatal == nil && sweeping {
		// A finalizer whose dependency waits for an operator could only
		// run after the run has ended: it is cancelled now.
		for _, t := range c.wf.Tasks {
			if s := c.info[t.ID].state; t.AlwaysRun && (s == runmodel.Pending || s == runmodel.RetryWaiting) && c.fatal == nil &&
				rules.DependencyStatus(t, c.states(), true) == rules.DepsNever {
				c.move(t, runmodel.Cancelled, "task.cancelled", map[string]any{"reason": "dependency_awaits_operator"})
			}
		}
	}
	if c.fatal == nil && !sweeping {
		for changed := true; changed && c.fatal == nil; {
			changed = false
			for _, t := range c.wf.Tasks {
				if c.info[t.ID].state == runmodel.Pending && rules.DependencyStatus(t, c.states(), false) == rules.DepsBlocked {
					c.move(t, runmodel.Blocked, "task.blocked", nil)
					changed = true
				}
			}
		}
	}
}

// schedule starts the attempts of the ready tasks that may start now.
// heldBack: a ready task waits for running ones; refused: a task was
// refused by the run budget.
func (c *coordinator) schedule() (heldBack, refused bool) {
	sweeping := c.sweeping()
	// During a cancellation only finalizers start, and only once every
	// other attempt has stopped.
	// While an intent is open nothing is scheduled.
	if c.fatal != nil || c.treeHeld != "" || (sweeping && c.stopping()) || c.lc.intentOpen() != "" || c.lc.intentHeld {
		return false, false
	}
	for _, t := range c.wf.Tasks {
		if c.fatal != nil || c.relook || c.running >= c.wf.MaxParallel || c.guardedRunning {
			break
		}
		if sweeping && !t.AlwaysRun {
			continue
		}
		ti := c.info[t.ID]
		ready := (ti.state == runmodel.Pending || ti.state == runmodel.RetryWaiting) && rules.DependencyStatus(t, c.states(), sweeping) == rules.DepsReady
		if ready && ti.state == runmodel.RetryWaiting && !c.replayed && c.clock.Now().Before(ti.next) {
			ready = false
		}
		if ready && c.lc.on {
			// Lanes and attempts in the run's tree never overlap, and a
			// lane is made, or the run's tree changed, only while no
			// integration runs.
			switch {
			case t.Lane() && c.lc.treeRunning > 0, t.Lane() && c.lc.newGeneration(t.ID) && c.lc.integrating != "",
				!t.Lane() && (c.lc.laneRunning > 0 || c.lc.integrating != ""):
				heldBack = true
			}
			if heldBack {
				break
			}
		}
		if ready && t.Exclusive() && !t.Lane() && c.running > 0 {
			// A guarded or reviewed attempt runs alone, or its changes
			// (and a reviewer's) could not be attributed to it. Nothing
			// after it starts either, so that a stream of other tasks
			// cannot hold it back for ever.
			heldBack = true
			break
		}
		if ready && t.Caps().Metered {
			r, wait := c.spend.admit(t)
			if wait {
				heldBack = true
				continue
			}
			if r != nil {
				c.refuse(t, r)
				refused = true
				continue
			}
		}
		if ready {
			c.launch(t)
		}
	}
	return heldBack, refused
}

// startIntegration starts the next integration of a lane, if one may run:
// one integration at a time, never beside an attempt in the run's tree. An
// open intent is completed first; ready lanes follow in
// the order they became ready, also under a halt for a conflict, not under
// one for a changed tree.
func (c *coordinator) startIntegration() {
	lc := c.lc
	if c.fatal != nil || !lc.on || c.cancelled || c.stuck || c.treeHeld != "" || lc.integrating != "" || lc.treeRunning != 0 {
		return
	}
	if id := lc.intentOpen(); id != "" {
		lc.integrating = id
		finCtx, integrated := c.finCtx, c.integrated
		go func() { integrated <- lc.complete(finCtx, id) }()
	} else if len(lc.queue) > 0 && (lc.halt == nil || lc.halt.Reason == runmodel.HaltMergeConflict) {
		id := lc.queue[0]
		lc.queue = lc.queue[1:]
		t, _ := c.wf.Task(id)
		l, exp, dirty := lc.lanes[id], lc.expected, lc.dirty
		lc.integrating = id
		finCtx, integrated := c.finCtx, c.integrated
		go func() { integrated <- lc.integrate(finCtx, t, l, exp, dirty) }()
	}
}

// over reports whether the orchestration ends: nothing runs, and nothing
// will start.
func (c *coordinator) over() bool {
	if c.running != 0 || c.lc.integrating != "" {
		return false
	}
	if c.fatal != nil {
		return true
	}
	if c.stuck || c.treeHeld != "" {
		// An intent whose move failed stays open, and a
		// pending rollback holds the run's tree: nothing
		// may start until a resume completes it, so this orchestration
		// ends here, also with retries or finalizers waiting.
		return true
	}
	if !c.cancelled {
		return !anyIn(c.info, runmodel.RetryWaiting)
	}
	if !anyIn(c.info, runmodel.RetryWaiting) {
		// Nothing runs and no retry is due, so a finalizer that did
		// not start now never will (its dependencies are among
		// finalizers that cannot start either): it is cancelled
		// rather than left for ever.
		for _, t := range c.wf.Tasks {
			if t.AlwaysRun && c.info[t.ID].state == runmodel.Pending && c.fatal == nil {
				c.move(t, runmodel.Cancelled, "task.cancelled", nil)
			}
		}
	}
	return c.fatal != nil || !c.finalizersOpen()
}

// wait blocks until something the coordinator acts on happens: a worker's
// result, a lane past its setup, an integration's intent or result, the
// cancellation, or a retry falling due.
func (c *coordinator) wait(heldBack bool) {
	lc := c.lc
	var timer <-chan time.Time
	var tm Timer
	done := c.ctx.Done()
	if c.cancelled {
		done = nil
	}
	if c.fatal != nil {
		done = nil
	} else if next, ok := earliestRetry(c.info); ok && c.running < c.wf.MaxParallel && !c.guardedRunning && !heldBack &&
		!(lc.on && (lc.intentOpen() != "" || lc.intentHeld)) {
		// (While an intent is open no retry can start: the integration's
		// result, not a timer, wakes the loop.)
		// With every slot taken, a due retry cannot start before a result
		// frees one, and a timer in the past would spin this loop. A long
		// wait is cut into steps of at most maxTimerWait, after each of
		// which the wall clock is read again.
		tm = c.clock.NewTimer(min(next.Sub(c.clock.Now()), maxTimerWait))
		timer = tm.C()
	}
	select {
	case wr := <-c.results:
		c.running--
		c.guardedRunning = false
		if c.fatal == nil {
			c.complete(wr)
		}
		// If it ended in its setup, whatever ended it, it is taken
		// out only now, after its reservation was settled.
		c.spend.setupDone(wr.task, wr.attempt)
	case d := <-c.prepared:
		// A lane is past its setup: tasks that waited for its
		// reservation are looked at again.
		c.spend.setupDone(d.task, d.attempt)
	case ack := <-lc.gate:
		// An integration is about to record its intent.
		lc.intentHeld = true
		close(ack)
	case ir := <-c.integrated:
		c.integratedLane(ir)
	case <-done:
	case <-timer:
	}
	if tm != nil {
		tm.Stop()
	}
}

// integratedLane takes in the result of a lane's integration.
func (c *coordinator) integratedLane(ir integrationResult) {
	lc := c.lc
	lc.integrating, lc.intentHeld = "", false
	if ir.err != nil {
		if c.fatal == nil {
			c.abort(ir.err)
		}
		return
	}
	c.info[ir.task].state = ir.to
	lc.lanes[ir.task] = ir.lane
	lc.expected, lc.dirty = ir.expected, false
	if ir.lane.State == runmodel.LaneMerged && ir.lane.Candidate != "" {
		// The merge is the run commit recorded last on the
		// run's branch.
		c.lastCommit = ir.lane.Candidate
	}
	if ir.halt != nil && lc.halt == nil {
		lc.halt = ir.halt
	}
	if ir.lane.IntentOpen() {
		c.stuck = true
	}
}

// end stores the run's final status, unless the orchestration ended on a
// fatal error.
func (c *coordinator) end() (Result, error) {
	if c.fatal != nil {
		// Leave the run "running": tasks still Running are reconciled by resume.
		return Result{RunID: c.runID}, c.fatal
	}
	status, awaiting, waiting := finalStatus(c.wf, c.info)
	if c.lc.halted() && !c.cancelled && (status != runmodel.RunSucceeded || isDriftHalt(c.lc.halt)) {
		// A drift halt fails the run also when every task succeeded: its
		// tree is not the tree its last success was judged on.
		// A halted run not cancelled by a signal fails, although the halt
		// cancelled tasks.
		status = runmodel.RunFailed
	}
	if err := c.store.SetRunStatus(c.pctx, c.runID, status, c.clock.Now()); err != nil {
		return Result{RunID: c.runID}, fmt.Errorf("persist run status: %w", err)
	}
	return Result{RunID: c.runID, Status: status, Awaiting: awaiting, Waiting: waiting}, nil
}

// move applies a transition for a task that is not running an attempt.
func (c *coordinator) move(task workflow.Task, to runmodel.TaskState, event string, detail map[string]any) {
	ti := c.info[task.ID]
	_, err := c.store.Transition(c.pctx, runmodel.Transition{
		RunID: c.runID, TaskID: task.ID, From: ti.state, To: to, Event: event, Detail: detail, At: c.clock.Now(),
	})
	if err != nil {
		c.abort(fmt.Errorf("persist %s for task %q: %w", event, task.ID, err))
		return
	}
	ti.state = to
}

// finalizersOpen reports whether an always_run task may still start.
func (c *coordinator) finalizersOpen() bool {
	for _, t := range c.wf.Tasks {
		if s := c.info[t.ID].state; t.AlwaysRun && (s == runmodel.Pending || s == runmodel.RetryWaiting) {
			return true
		}
	}
	return false
}

// stopping reports whether an attempt of a task other than a finalizer
// is still running, i.e. still being stopped by the cancellation.
func (c *coordinator) stopping() bool {
	for _, t := range c.wf.Tasks {
		if !t.AlwaysRun && c.info[t.ID].state == runmodel.Running {
			return true
		}
	}
	return false
}
