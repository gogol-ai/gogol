package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Decisions are explicit operator choices for interrupted tasks and for
// tasks waiting for a person (NeedsHuman).
type Decisions struct {
	Retry   []string // interrupted, NeedsHuman or failed tasks to run again
	Fail    []string // interrupted tasks to mark failed
	Approve []string // NeedsHuman tasks to accept as succeeded
	Reject  []string // NeedsHuman tasks to mark failed (class unmet)
	// AcceptChanges names approved tasks whose tree may have changed since
	// their evidence; each must be in Approve, and Reason is
	// required.
	AcceptChanges []string
	// Assumptions are the decisions on the assumptions of NeedsHuman tasks
	// that wait for them, one file per task.
	Assumptions []DecisionsFile
	// Reason is the operator's explanation, recorded with every decision.
	Reason string
	// KillOrphans permits terminating task processes that outlived the
	// previous orchestrator. Without it their existence makes Resume fail.
	KillOrphans bool
	// MaxSpendUSD and MaxAgentRuns replace the run's budget limits from now
	// on; nil leaves a limit as it is.
	MaxSpendUSD  *float64
	MaxAgentRuns *int
	// OnProbe, if set, is called in the resume's goroutine right after the
	// record of a done_if probe is stored (an adoption or a task.probed
	// event), also for a probe skipped because processes of its attempt may
	// still be running: before any task of the run starts.
	OnProbe func(ProbeOutcome)
	// ExpectHead, if set, is the journal head the operator decided on:
	// Resume compares it with the run's stored head right after it takes
	// the run's lock, before it writes anything, and refuses with
	// ErrStaleHead when they differ.
	ExpectHead string
	// OnApplied, if set, is called right after the transaction of an
	// operator decision commits (operator_* transitions,
	// task.assumptions_decided, run.limits): from then on some decision
	// was applied, whatever Resume returns.
	OnApplied func()
	// OnDecided, if set, is called once, when every decision was applied:
	// right after the last decision's transaction committed, before the
	// run is orchestrated, with the sequence number and hash of that
	// decision's event. Without any decision it is called after the
	// reconciliation, with the run's journal head then. err is set when
	// that event cannot be named (it could not be read, or what was read
	// is not this resume's): the decisions were applied all the same, and
	// Resume goes on; only their acknowledgement is not possible.
	OnDecided func(seq int64, head string, err error)
}

// Orphan is a task process group that outlived its orchestrator.
type Orphan struct {
	TaskID   string
	PGID     int
	Verified bool // identity confirmed against the recorded start time

	start, marker string // the recorded identity, to check again before a kill
}

// OrphanError is returned by Resume when task processes from the dead
// orchestrator are still running and resuming would risk running the task
// twice at once. Nothing has been changed when it is returned.
type OrphanError struct {
	Orphans []Orphan
}

func (e *OrphanError) Error() string {
	var parts []string
	unverified := false
	for _, o := range e.Orphans {
		parts = append(parts, fmt.Sprintf("%s (process group %d)", o.TaskID, o.PGID))
		unverified = unverified || !o.Verified
	}
	msg := "task processes from the previous orchestrator are still running: " + strings.Join(parts, ", ") + "; "
	if unverified {
		return msg + "their identity cannot be verified, so gogol will not kill them: stop them manually, then resume again"
	}
	return msg + "stop them, or run resume with --kill-orphans"
}

// Resume continues an unfinished run after a restart.
//
// Reconciliation: while the run lock is held, any task still Running has an
// orchestrator that no longer exists. Results are stored in the same
// transaction as the state change, so such a task has no persisted outcome.
// Whether its command had side effects is unknowable, so it becomes
// Interrupted with attempt outcome "unknown". It is retried automatically
// only if the task is marked retry_safe (and has attempts left); otherwise it
// waits for an explicit operator decision. Succeeded tasks are never run again.
//
// A task that declares done_if is asked first whether its effect
// is already there (step 1b): its probe runs once per resume, after the
// reconciliation and before anything of the run starts. "done" adopts the
// task as Succeeded without another attempt; it is retried automatically
// only after the probe answered "not_done" in this resume, and that grant
// does not outlive the resume (step 1a takes an unstarted one back).
func (e *Engine) Resume(ctx context.Context, runID string, d Decisions) (Result, error) {
	if !validRunID(runID) {
		return Result{}, fmt.Errorf("invalid run id %q", runID)
	}
	parts := e.runParts()
	r := &resumer{runParts: parts, resumeParts: e.resumeParts(parts), store: e.store, repo: e.repo, lanes: e.laneDeps(),
		ctx: ctx, pctx: context.WithoutCancel(ctx), runID: runID, d: d}
	if rr, err := e.store.GetRun(r.pctx, runID); err != nil {
		return Result{}, err
	} else if m := rr.Replay; m != nil {
		// Without its cassette a resume would start real agents inside a
		// replayed run: refused whatever the decision.
		return Result{}, fmt.Errorf("%w: run %s was replayed from cassette %s (recorded run %s); resuming it would start real agents in a replayed run: replay the cassette again, or start a real run",
			ErrBadDecision, runID, m.Short(), m.SourceRun)
	}

	release, err := rundir.Lock(e.stateDir, runID)
	if err != nil {
		return Result{}, err
	}
	defer release()
	if err := r.checkHead(); err != nil {
		return Result{}, err
	}
	e.ownership(ctx, runID, false)
	defer e.ownership(ctx, runID, true) // before the lock is released

	if err := r.load(); err != nil {
		return Result{}, err
	}
	// Where the run runs must still allow it, whoever resumes it: the
	// preflight's conditions, held under the lock (checkResume).
	if err := e.checkResume(r.pctx, r.run, &r.wf); err != nil {
		return Result{}, err
	}
	// Lock files of git that a gogol of this run left, killed while it held
	// them, are removed first, whatever the decisions.
	e.rollbacks().removeStaleLocks(r.pctx, r.run, r.lc)
	// From here on the resume may change the run: its notifications start,
	// and catch up with what an earlier command journaled but did not
	// notify (execution.notify).
	defer e.startNotifier(runID, r.run.WorkDir, &r.wf)()

	// Nothing is changed before every check passed.
	for _, step := range []func() error{r.survey, r.check, r.stopOrphans, r.completeIntent} {
		if err := step(); err != nil {
			return Result{}, err
		}
	}
	// Approved exclusive tasks of a run that makes run commits are committed
	// before any approval is stored: a failure changes nothing in the state.
	// Repeating an approve whose commit was made but not stored
	// records that commit again. With decisions on assumptions in the same
	// resume these commits wait for the comparison the decisions rest on
	// (2a): a refusal there must leave no commit behind.
	if len(r.plans) == 0 {
		if err := r.commitApprovals(); err != nil {
			return Result{}, err
		}
	}
	if err := r.storeLimits(); err != nil {
		return Result{}, err
	}
	// Apart from the limits just stored, nothing has changed. The run is
	// marked running before the first change: if this resume dies part-way
	// (a crash, a second Ctrl-C, a storage error), the run stays resumable
	// without new decisions instead of keeping a status, such as failed,
	// that no longer matches its tasks.
	if err := e.store.SetRunStatus(r.pctx, runID, runmodel.RunRunning, e.clock.Now()); err != nil {
		return Result{}, err
	}
	if err := r.reconcile(); err != nil {
		return Result{}, err
	}
	if err := r.continueRollbacks(); err != nil {
		return Result{}, err
	}
	if err := r.decide(); err != nil {
		r.restoreStatus()
		return Result{}, err
	}
	for _, step := range []func() error{r.lapseGrants, r.probe, r.checkRetries, r.applyDecisions} {
		if err := step(); err != nil {
			return Result{}, err
		}
	}
	r.acknowledge()
	for _, step := range []func() error{r.rerunCancelled, r.unblock, r.autoRetry} {
		if err := step(); err != nil {
			return Result{}, err
		}
	}

	// The run's worktree is prepared before any task: a setup that never
	// succeeded there runs again, on a worktree that still is as it was
	// made, or is refused (execution.setup).
	if sres, err := e.setups().prepareRun(ctx, r.run, &r.wf, r.run.WorkDir); err != nil {
		return Result{RunID: runID}, err
	} else if sres != nil {
		sres.Probes, sres.PendingRollbacks = r.probes, r.pendingRollbacks
		return *sres, nil
	}
	res, err := e.orchestrate(ctx, runID, r.run.WorkDir, &r.wf, r.granted, r.intentStuck, r.treeHeld)
	res.Probes = r.probes
	res.PendingRollbacks = r.pendingRollbacks
	return res, err
}

// resumer is one call of Resume: the run, the operator's decisions and
// what the resume found and decided, shared by its steps. It lives for that
// call and only its goroutine uses it.
type resumer struct {
	// What the resume uses of the engine, and nothing else of it: the
	// store, the repository, what the lanes are loaded with, and the
	// parts that answer its questions about the run.
	runParts
	resumeParts
	store resumeStore
	repo  resumeRepo
	lanes laneDeps
	// ctx is the caller's: cancelling it stops the probes and the
	// orchestration. pctx is for persistence, which must work after it.
	ctx   context.Context
	pctx  context.Context
	runID string
	d     Decisions

	// floor is the run's last event before this resume wrote anything: a
	// decision's event is newer. Read only to acknowledge decisions.
	floor int64
	// unnamed is why the decisions' event cannot be named, for OnDecided.
	unnamed error
	// lastDecision is the event of the last operator decision applied, for
	// OnDecided.
	lastDecision *runmodel.EventRecord

	run runmodel.RunRecord
	wf  workflow.Workflow
	// lc holds the run's lanes; nil for a run without a worktree.
	lc *laneCoord

	// state is the tasks' records, kept up to date as the resume moves them.
	state map[string]*runmodel.TaskRecord
	// pendingJudged: tasks whose open attempt has a judgement; the
	// orchestration completes them, and no decision may overtake that.
	pendingJudged map[string]bool
	// undecided are the rollback-eligible attempts left Running whose
	// rollback a plain resume decides, pendingRB the interrupted ones whose
	// rollback is pending.
	undecided map[string]runmodel.AttemptRecord
	pendingRB map[string]runmodel.AttemptRecord
	// drift: the run failed by a drift halt; driftRetry is the
	// retried cancelled task that goes on from the tree as it is, driftTree
	// the tree that becomes the expected one with it, and clearDrift says
	// the tree is the expected one again.
	drift      bool
	driftRetry string
	driftTree  *runmodel.ExpectedTree
	clearDrift bool
	// clearHalt is the task whose retry clears the run's halt.
	clearHalt string
	// lapsed: tasks whose retry granted after a done_if probe never started;
	// they count as interrupted already.
	lapsed map[string]bool

	// plans are the checked decisions on assumptions, approvals
	// the anchors approvals were compared with, approvedOutputs
	// the outputs captured from approved attempts.
	plans           []*decided
	approvals       map[string]*approval
	approvedOutputs map[string]*runmodel.AttemptOutputs

	// What the orphan check did: the groups it killed and left running, and
	// the tasks whose probe it skipped.
	killed      map[string]int
	leftRunning map[string]int
	unprobed    map[string]bool
	// intentStuck: an open intent's move failed again.
	intentStuck bool

	// What the reconciliation used and did: attempts that never started
	// their program, tasks with an operator decision, the setups so far, and
	// the tasks it interrupted.
	notStarted     map[string]bool
	decided        map[string]bool
	setupsSoFar    []SetupRecord
	interruptedNow map[string]bool

	// pendingRollbacks and treeHeld: rollbacks of interrupted attempts left
	// pending, and the task whose pending rollback holds the run's tree.
	pendingRollbacks []PendingRollback
	treeHeld         string
	// probes are this resume's done_if probes; notDone those that answered
	// not_done; granted the tasks retried on such an answer.
	probes  []ProbeOutcome
	notDone map[string]*runmodel.AttemptProbe
	granted map[string]bool
}

// checkHead compares the run's journal head with the one the operator
// decided on, before anything is written, reconciliation included: a
// decision applies only to the state it was taken on.
func (r *resumer) checkHead() error {
	d := r.d
	if d.ExpectHead == "" && d.OnDecided == nil {
		return nil
	}
	seq, head, err := r.store.JournalHead(r.pctx, r.runID)
	if err != nil && d.ExpectHead != "" {
		return err
	}
	r.floor = seq
	if err != nil {
		r.unnamed = fmt.Errorf("read the journal head: %w", err)
	}
	if d.ExpectHead != "" && head != d.ExpectHead {
		return fmt.Errorf("%w: run %s changed since journal head %s (its head is now %s); nothing was changed: look at the run again and decide on what it shows",
			ErrStaleHead, r.runID, d.ExpectHead, head)
	}
	return nil
}

// restoreStatus gives the run back the status of tasks that wait, after
// decisions on assumptions were refused.
func (r *resumer) restoreStatus() {
	status := runmodel.RunNeedsHuman
	for _, rec := range r.state {
		if rec.State == runmodel.Interrupted {
			status = runmodel.RunInterrupted
		}
	}
	if serr := r.store.SetRunStatus(r.pctx, r.runID, status, r.clock.Now()); serr != nil {
		r.log.Error("restore the run status after refused decisions failed", "run", r.runID, "error", serr)
	}
}

// load reads the run under its lock and refuses a resume the run cannot
// take: one pruned, in a state that cannot be resumed, with a changed
// snapshot or a worktree that is gone.
func (r *resumer) load() error {
	var err error
	// before the lock is released
	// The status is read under the lock: a resume that held it until just
	// now may have finished the run.
	r.run, err = r.store.GetRun(r.pctx, r.runID)
	if err != nil {
		return err
	}
	// A pruned run lacks the task-start copies a retry, review or rollback
	// needs. Checked under the lock prune --apply also holds,
	// so a prune and a resume of one run never interleave.
	if ev, ok, err := r.store.LastEvent(r.pctx, r.runID, runmodel.EventPruned); err != nil {
		return err
	} else if ok {
		return PrunedResumeError(r.runID, ev.At)
	}
	// The run's lanes: an open intent lets a failed run resume
	// without --retry, to complete it.
	// The run's lanes: an open intent lets a failed run resume
	// without --retry, to complete it.
	if wt := r.run.Worktree; wt != nil {
		var wf0 workflow.Workflow
		if err := json.Unmarshal(r.run.Snapshot, &wf0); err == nil {
			if r.lc, err = r.lanes.load(r.pctx, r.run, &wf0, r.run.WorkDir); err != nil {
				return err
			}
		}
	}
	if r.lc != nil && r.lc.on {
		if err := r.repo.GitVersionAtLeast(r.pctx, gitmodel.MinGitMajor, gitmodel.MinGitMinor); err != nil {
			return fmt.Errorf("%w: run %s has tasks with isolation: worktree: %w", ErrBadDecision, r.runID, err)
		}
	}
	intentOpen := r.lc != nil && r.lc.on && r.lc.intentOpen() != ""
	// A run whose own worktree was never prepared (execution.setup failed,
	// was refused or was interrupted) resumes without decisions: its setup
	// runs again before any task.
	setupPending := false
	if r.run.Worktree != nil {
		var wf0 workflow.Workflow
		if err := json.Unmarshal(r.run.Snapshot, &wf0); err == nil && wf0.Setup != nil {
			evs, err := r.store.Events(r.pctx, r.runID)
			if err != nil {
				return fmt.Errorf("load the journal for the setup: %w", err)
			}
			setupPending = runSetupPending(r.run, &wf0, evs)
		}
	}
	switch r.run.Status {
	case runmodel.RunRunning, runmodel.RunInterrupted, runmodel.RunNeedsHuman:
	case runmodel.RunCancelled:
		// A cancelled run is continued on request: its cancelled tasks run
		// again. Cancelling a resume (e.g. a --retry of a failed run) must
		// not take away the operator's way to finish the run.
	case runmodel.RunFailed:
		drift := isDriftHalt(r.run.Halt)
		// A run failed by a drift halt resumes without decisions: its
		// tree is compared again below.
		if len(r.d.Retry) == 0 && !intentOpen && !drift && !setupPending {
			return fmt.Errorf("%w: run %s is failed; name the failed tasks to run again with --retry", ErrBadDecision, r.runID)
		}
	default:
		return fmt.Errorf("%w: run %s is %s; only running, interrupted, needs_human, cancelled or failed runs can be resumed", ErrBadDecision, r.runID, r.run.Status)
	}
	// The snapshot is what the run executes: it must be the one stored when
	// the run started, and still a valid workflow (validated as this build
	// does, so a check added since applies too).
	if sum := sha256.Sum256(r.run.Snapshot); hex.EncodeToString(sum[:]) != r.run.SHA256 {
		return fmt.Errorf("run %s: workflow snapshot does not match its hash; the state database was changed outside gogol", r.runID)
	}
	if err := json.Unmarshal(r.run.Snapshot, &r.wf); err != nil {
		return fmt.Errorf("decode workflow snapshot: %w", err)
	}
	if problems := workflow.Validate(&r.wf); len(problems) > 0 {
		return fmt.Errorf("run %s: stored workflow is not valid: %s", r.runID, strings.Join(problems, "; "))
	}
	// A run in a worktree resumes in it, or not at all: its tasks would
	// otherwise fail in a directory that is gone, with state changed.
	if wt := r.run.Worktree; wt != nil {
		if fi, err := os.Stat(wt.Root); err != nil || !fi.IsDir() {
			return fmt.Errorf("run %s: its worktree %s (branch %s) no longer exists", r.runID, wt.Root, wt.Branch)
		}
	}
	return nil
}

// survey reads what the decisions and the reconciliation rest on: the
// tasks' records, judged and rollback-eligible attempts, a drift halt's
// retry and the lapsed grants.
func (r *resumer) survey() error {
	recs, err := r.store.TaskRuns(r.pctx, r.runID)
	if err != nil {
		return fmt.Errorf("load tasks: %w", err)
	}
	r.state = map[string]*runmodel.TaskRecord{}
	for i := range recs {
		r.state[recs[i].TaskID] = &recs[i]
	}
	// Tasks whose open attempt has a judgement: the orchestration completes
	// them, and no decision may overtake that.
	r.pendingJudged = map[string]bool{}
	for _, rec := range recs {
		if rec.State != runmodel.Running || rec.Attempts == 0 {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, rec.TaskID)
		if err != nil {
			return fmt.Errorf("task %q: load attempts: %w", rec.TaskID, err)
		}
		if a := atts[len(atts)-1]; a.Outcome == "" && a.Judgement != "" {
			r.pendingJudged[rec.TaskID] = true
		}
	}
	// Rollback-eligible attempts: those left Running whose
	// rollback a plain resume decides, and the interrupted ones whose
	// rollback is pending.
	r.undecided = map[string]runmodel.AttemptRecord{}
	r.pendingRB = map[string]runmodel.AttemptRecord{}
	for _, rec := range recs {
		if (rec.State != runmodel.Running && rec.State != runmodel.Interrupted) || rec.Attempts == 0 {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, rec.TaskID)
		if err != nil {
			return fmt.Errorf("task %q: load attempts: %w", rec.TaskID, err)
		}
		a := atts[len(atts)-1]
		switch {
		case rec.State == runmodel.Running && undecidedRollback(a):
			r.undecided[rec.TaskID] = a
		case rec.State == runmodel.Interrupted && rollbackPending(a):
			r.pendingRB[rec.TaskID] = a
		}
	}
	// A drift halt: the retry of a cancelled task that depends
	// on the halt's task goes on from the tree as it is; without one the
	// tree must be the expected tree again.
	r.drift = isDriftHalt(r.run.Halt)
	r.driftRetry = ""
	if r.drift {
		for _, id := range r.d.Retry {
			if rec := r.state[id]; rec != nil && rec.State == runmodel.Cancelled && dependsOn(&r.wf, id, r.run.Halt.Task) {
				r.driftRetry = id
				break
			}
		}
	}
	// A task whose retry was granted after its done_if probe and never
	// started goes back to Interrupted below (step 1a) and counts as
	// interrupted already: for the decisions and for the orphan check.
	r.lapsed = map[string]bool{}
	for _, t := range r.wf.Tasks {
		rec := r.state[t.ID]
		if t.DoneIf == nil || rec == nil || rec.Attempts == 0 {
			continue
		}
		atts, err := r.store.Attempts(r.pctx, r.runID, t.ID)
		if err != nil {
			return fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		st := rec.State
		if n := len(atts); n > 0 && st == runmodel.Running && atts[n-1].Outcome == "" && atts[n-1].PGID == 0 {
			// Its attempt never started: the reconciliation below makes
			// the task Pending again.
			st = runmodel.Pending
		}
		if lapsedGrant(t, st, atts) != nil {
			r.lapsed[t.ID] = true
		}
	}
	return nil
}
