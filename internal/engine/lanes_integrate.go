package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// integrationResult is what the integration worker reports.
type integrationResult struct {
	task     string
	to       runmodel.TaskState // Running while the intent stays open
	lane     runmodel.LaneRecord
	expected *runmodel.ExpectedTree
	halt     *runmodel.Halt
	err      error // fatal to the orchestration
}

// integrate integrates the ready lane of task: candidate,
// candidate checks, intent, move, merged. It runs in a worker of its own;
// every step is recorded before the next one changes git.
func (lc *laneCoord) integrate(ctx context.Context, task workflow.Task, l runmodel.LaneRecord, expected *runmodel.ExpectedTree, dirty bool) (r integrationResult) {
	r = integrationResult{task: task.ID, to: runmodel.Running, lane: l, expected: expected}
	name := gitmodel.LaneName(task.ID, l.Generation)
	sub := &laneCoord{laneDeps: lc.laneDeps, runID: lc.runID, wf: lc.wf, on: true, wt: lc.wt, prefix: lc.prefix, expected: expected, dirty: dirty, lanes: map[string]runmodel.LaneRecord{}}
	fail := func(lane runmodel.LaneRecord, reason string, detail map[string]any) {
		lane.State = runmodel.LaneConflict
		if err := sub.failHalt(ctx, task.ID, runmodel.Running, l.Attempt, lane, reason, detail); err != nil {
			r.err = err
			return
		}
		r.to, r.lane, r.halt = runmodel.Failed, lane, sub.halt
	}
	c, err := sub.checkTree(ctx)
	if err != nil {
		r.err = err
		return
	}
	if c.changed != nil {
		ab := l
		ab.Abandoned = reasonRunTreeChanged
		fail(ab, runmodel.HaltRunTreeChanged, map[string]any{"generation": l.Generation, "reason": reasonRunTreeChanged, "paths": c.changed})
		return
	}
	exp, err := sub.commitLeftovers(ctx, c, name)
	if err != nil {
		r.err = err
		return
	}
	r.expected = exp
	runTip := exp.Tip
	cand, err := lc.repo.MakeLaneCandidate(ctx, lc.wt.Root, runTip, l.Base, l.LaneTip, gitmodel.LaneMergeMessage{Run: lc.runID, Lane: name}, lc.clock.Now())
	if err != nil {
		r.err = fmt.Errorf("lane %s: candidate: %w", name, err)
		return
	}
	if len(cand.Conflicts) > 0 {
		who, err := lc.repo.AttributeConflicts(ctx, lc.wt.Root, l.Base, runTip, lc.runID, cand.Conflicts)
		if err != nil {
			r.err = err
			return
		}
		var paths []map[string]any
		var tasks []string
		for _, p := range cand.Conflicts {
			paths = append(paths, map[string]any{"path": p, "tasks": who[p]})
			l.Conflicts = append(l.Conflicts, runmodel.ConflictPath{Path: p, Tasks: who[p]})
			for _, t := range who[p] {
				if !slices.Contains(tasks, t) {
					tasks = append(tasks, t)
				}
			}
		}
		l.MergeInto = runTip
		fail(l, runmodel.HaltMergeConflict, map[string]any{"generation": l.Generation, "reason": reasonConflict, "paths": paths, "tasks": tasks, "merge_into": runTip})
		return
	}
	checked, err := lc.checkCandidate(ctx, task, l, runTip, cand)
	if err != nil {
		r.err = err
		return
	}
	l.MergeInto, l.Candidate, l.TreeSHA256, l.Checks = runTip, checked.commit, checked.tree, checked.checks
	if !checked.passed {
		l.State = runmodel.LaneUnverified
		now := lc.clock.Now()
		detail := map[string]any{"error_class": string(executor.ClassMergeUnverified), "reason": "candidate checks did not pass"}
		if len(checked.changed) > 0 {
			detail["reason"] = "the candidate checks changed the candidate's tree: " + strings.Join(checked.changed, ", ")
			detail["changed"] = checked.changed
		}
		unverified := runmodel.IntentDetail(l)
		if checked.setup != "" {
			// No check ran: the candidate's checkout was not prepared.
			l.Abandoned = reasonCandidateSetup
			detail["reason"] = "the candidate's " + checked.setup
			unverified["setup"] = checked.setup
		}
		tr := &runmodel.Transition{RunID: lc.runID, TaskID: task.ID, From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: now,
			Detail:   detail,
			Attempts: runmodel.AttemptChanges{Class: &runmodel.AttemptClass{N: l.Attempt, Class: executor.ClassMergeUnverified}}}
		if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: now, Transition: tr, Lane: &l,
			Events: []runmodel.StepEvent{{TaskID: task.ID, Type: runmodel.EventLaneUnverified, Detail: unverified}}}); err != nil {
			r.err = fmt.Errorf("record lane.unverified of task %q: %w", task.ID, err)
			return
		}
		r.to, r.lane = runmodel.Failed, l
		return
	}
	// Nothing may start once the intent is recorded: the coordinator stops
	// launching before it is.
	if err := lc.holdLaunches(ctx); err != nil {
		r.err = fmt.Errorf("lane of task %q: %w", task.ID, err)
		return
	}
	l.State = runmodel.LaneIntended
	if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: lc.clock.Now(), Lane: &l,
		Events: []runmodel.StepEvent{{TaskID: task.ID, Type: runmodel.EventLaneIntent, Detail: runmodel.IntentDetail(l)}}}); err != nil {
		r.err = fmt.Errorf("record lane.merge_intent of task %q: %w", task.ID, err)
		return
	}
	r.lane = l
	return lc.move(ctx, task.ID, l, exp, r)
}

// holdLaunches asks the coordinator to start no attempt until this
// integration's result arrives, and waits until it has agreed.
func (lc *laneCoord) holdLaunches(ctx context.Context) error {
	if lc.gate == nil {
		return nil
	}
	ack := make(chan struct{})
	select {
	case lc.gate <- ack:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// move completes an open intent: the pre-move
// invariant, one fast-forward, the after-check, then lane.merged with the
// task's success and the new expected tree.
func (lc *laneCoord) move(ctx context.Context, task string, l runmodel.LaneRecord, exp *runmodel.ExpectedTree, r integrationResult) integrationResult {
	sub := &laneCoord{laneDeps: lc.laneDeps, runID: lc.runID, wf: lc.wf, on: true, wt: lc.wt, prefix: lc.prefix, expected: exp, lanes: map[string]runmodel.LaneRecord{}}
	name := gitmodel.LaneName(task, l.Generation)
	c, err := sub.checkTree(ctx)
	if err != nil {
		r.err = err
		return r
	}
	abandon := func(paths []string) integrationResult {
		ab := l
		ab.State, ab.Abandoned = runmodel.LaneConflict, reasonRunTreeChanged
		if err := sub.failHalt(ctx, task, runmodel.Running, l.Attempt, ab, runmodel.HaltRunTreeChanged,
			map[string]any{"generation": l.Generation, "reason": reasonRunTreeChanged, "paths": paths, "intent": "abandoned"}); err != nil {
			r.err = err
			return r
		}
		r.to, r.lane, r.halt = runmodel.Failed, ab, sub.halt
		return r
	}
	if c.changed != nil {
		return abandon(c.changed)
	}
	err = lc.repo.MoveRun(ctx, lc.wt.Root, lc.wt.Branch, exp.Tip, l.Candidate, "gogol merge lane "+name)
	var me *gitmodel.MoveError
	switch {
	case errors.Is(err, gitmodel.ErrNotMovable):
		return abandon([]string{err.Error()})
	case errors.As(err, &me):
		return lc.moveFailed(ctx, task, l, me.State, me.Error(), r)
	case err != nil:
		st, _ := lc.repo.ObserveRun(ctx, lc.wt.Root, lc.wt.Branch)
		return lc.moveFailed(ctx, task, l, st, err.Error(), r)
	}
	snap, err := lc.repo.Scan(ctx, lc.runWorkDir(), lc.stateDir)
	if err != nil || snap.Hash() != l.TreeSHA256 {
		st, _ := lc.repo.ObserveRun(ctx, lc.wt.Root, lc.wt.Branch)
		why := "the run's tree after the move is not the candidate's"
		if err != nil {
			why = err.Error()
		}
		return lc.moveFailed(ctx, task, l, st, why, r)
	}
	return lc.merged(ctx, task, l, snap, r)
}

// merged records lane.merged, the task's success and the new expected
// tree in one transaction.
func (lc *laneCoord) merged(ctx context.Context, task string, l runmodel.LaneRecord, snap *snapshot.Snapshot, r integrationResult) integrationResult {
	l.State, l.MoveFailed = runmodel.LaneMerged, nil
	exp := &runmodel.ExpectedTree{TreeSHA256: l.TreeSHA256, Tip: l.Candidate}
	now := lc.clock.Now()
	tr := &runmodel.Transition{RunID: lc.runID, TaskID: task, From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded", At: now}
	if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: now, Transition: tr, Lane: &l, Tree: exp,
		Events: []runmodel.StepEvent{{TaskID: task, Type: runmodel.EventLaneMerged, Detail: map[string]any{
			"generation": l.Generation, "candidate": l.Candidate, "tree_sha256": l.TreeSHA256}}}}); err != nil {
		r.err = fmt.Errorf("record lane.merged of task %q: %w", task, err)
		return r
	}
	if snap != nil {
		lc.saveExpected(snap)
	}
	lc.log.Info("lane merged", "run", lc.runID, "task", task, "generation", l.Generation, "commit", l.Candidate)
	r.to, r.lane, r.expected = runmodel.Succeeded, l, exp
	return r
}

// moveFailed keeps the intent open and records what was seen.
func (lc *laneCoord) moveFailed(ctx context.Context, task string, l runmodel.LaneRecord, st gitmodel.RunState, why string, r integrationResult) integrationResult {
	l.MoveFailed = &runmodel.LaneMoveFailure{Branch: st.BranchTip, Head: st.Head, Changed: st.Changed, Error: why}
	if _, err := lc.store.RecordLaneStep(ctx, runmodel.LaneStep{RunID: lc.runID, At: lc.clock.Now(), Lane: &l,
		Events: []runmodel.StepEvent{{TaskID: task, Type: runmodel.EventLaneMoveFailed, Detail: map[string]any{
			"generation": l.Generation, "branch": st.BranchTip, "head": st.Head, "changed": st.Changed, "error": why}}}}); err != nil {
		r.err = fmt.Errorf("record lane.move_failed of task %q: %w", task, err)
		return r
	}
	lc.log.Error("the move of a lane failed; its intent stays open", "run", lc.runID, "task", task, "error", why)
	r.to, r.lane = runmodel.Running, l
	return r
}

// candidateCheck is a candidate checked out and its checks' results.
type candidateCheck struct {
	commit, tree string
	checks       []runmodel.LaneCheck
	passed       bool
	// changed names the paths the checks changed in the candidate's tree:
	// they passed on another tree, so the candidate is not verified.
	changed []string
	// setup says how the candidate's setup failed; no check ran then.
	setup string
}

// checkCandidate makes the candidate commit when needed, checks it out in
// a detached worktree, hashes it and re-runs the task's checks there with
// GOGOL_LANE_BASE set to the run's tip.
func (lc *laneCoord) checkCandidate(ctx context.Context, task workflow.Task, l runmodel.LaneRecord, runTip string, cand gitmodel.LaneCandidate) (candidateCheck, error) {
	var out candidateCheck
	name := gitmodel.LaneName(task.ID, l.Generation)
	dir := filepath.Join(filepath.Dir(lc.wt.Root), lc.runID+".lanes", "candidate")
	_ = lc.repo.RemoveDetached(ctx, lc.wt.Root, dir)
	first := cand.Commit
	if err := lc.repo.AddDetached(ctx, lc.wt.Root, dir, first); err != nil {
		return out, fmt.Errorf("lane %s: check out the candidate: %w", name, err)
	}
	if err := lc.repo.CheckoutClean(ctx, dir, first); err != nil {
		return out, fmt.Errorf("lane %s: check out the candidate: %w", name, err)
	}
	defer func() {
		if err := lc.repo.RemoveDetached(context.WithoutCancel(ctx), lc.wt.Root, dir); err != nil {
			lc.log.Error("remove the candidate's worktree failed", "run", lc.runID, "error", err)
		}
	}()
	work := filepath.Join(dir, filepath.FromSlash(lc.prefix))
	snap, err := lc.repo.Scan(ctx, work, lc.stateDir)
	if err != nil {
		return out, fmt.Errorf("lane %s: hash the candidate: %w", name, err)
	}
	out.commit, out.tree = first, snap.Hash()
	if !cand.Fast {
		// The candidate's message names its tree's hash: the commit with it
		// has the same tree and parents.
		parents, err := lc.repo.Parents(ctx, lc.wt.Root, first)
		if err != nil {
			return out, err
		}
		gitTree, err := lc.repo.TreeOf(ctx, lc.wt.Root, first)
		if err != nil {
			return out, err
		}
		sha, err := lc.repo.CommitTreeCandidate(ctx, lc.wt.Root, gitTree, parents,
			gitmodel.LaneMergeMessage{Run: lc.runID, Lane: name, TreeSHA256: out.tree}, lc.clock.Now())
		if err != nil {
			return out, fmt.Errorf("lane %s: candidate: %w", name, err)
		}
		if err := lc.repo.CheckoutClean(ctx, dir, sha); err != nil {
			return out, fmt.Errorf("lane %s: check out the candidate: %w", name, err)
		}
		out.commit = sha
	}
	if lc.wf.Setup != nil {
		// The candidate is a clean checkout: prepared as the lane was,
		// before the checks that need it.
		so, err := lc.setups.prepareCheckout(ctx, lc.runID, lc.wf.Setup, setupTarget{
			kind: workflow.SetupForCandidate, task: task.ID, generation: l.Generation, candidate: out.commit,
			checkout: SetupCheckout{Root: dir, Dir: work, StateDir: lc.stateDir}, commit: out.commit})
		if err != nil {
			return out, fmt.Errorf("lane %s: %w", name, err)
		}
		if !so.ok() {
			out.setup = so.message(lc.stateDir)
			return out, nil
		}
	}
	req, err := lc.candidateRequest(ctx, task, l, work)
	if err != nil {
		return out, err
	}
	req.LaneBase = runTip
	logs := func(c workflow.Check) (string, string) {
		base := filepath.Join("runs", lc.runID, "lanes", fmt.Sprintf("%s.%d.candidate.check-%s", task.ID, l.Generation, c.Name))
		return base + ".stdout.log", base + ".stderr.log"
	}
	out.passed = true
	// Each check judges the tree it ran on, so the candidate's tree is
	// hashed again after every one, as verify does: a check that changed
	// it fails the integration, even when a later check would put it back,
	// and no later check runs on the changed tree.
	for i, c := range task.Checks {
		recs := rules.CheckLoop(ctx, lc.checks, []workflow.Check{c}, req, logs, lc.stateDir, lc.clock.Now, false)
		for _, r := range recs {
			r.N = i + 1
			out.checks = append(out.checks, runmodel.LaneCheck{Name: r.Name, Outcome: string(r.Outcome), ExitCode: r.ExitCode})
			if !r.Passed() {
				out.passed = false
			}
		}
		after, err := lc.repo.Scan(ctx, work, lc.stateDir)
		if err != nil {
			return out, fmt.Errorf("lane %s: hash the candidate after check %s: %w", name, c.Name, err)
		}
		if after.Hash() != out.tree {
			for _, ch := range snapshot.Changes(snap, after) {
				out.changed = append(out.changed, ch.Path)
			}
			if len(out.changed) == 0 {
				out.changed = []string{"(the tree's hash differs)"}
			}
			out.passed = false
			break
		}
	}
	return out, nil
}

// candidateRequest is the request the checks of the lane's integrated
// attempt ran with, but for its working directory: the same attempt and
// iteration, environment, artifact and notes directories and inputs, so
// that a check judges the candidate as it judged the lane. (A lane task is
// never under assumption approval: it has no decisions.)
func (lc *laneCoord) candidateRequest(ctx context.Context, task workflow.Task, l runmodel.LaneRecord, work string) (executor.Request, error) {
	iteration := 1
	atts, err := lc.store.Attempts(ctx, lc.runID, task.ID)
	if err != nil {
		return executor.Request{}, fmt.Errorf("load the attempts of task %q: %w", task.ID, err)
	}
	for _, a := range atts {
		if a.N == l.Attempt {
			iteration = max(a.Iteration, 1)
		}
	}
	req := lc.requests.attemptRequest(lc.runID, work, task, l.Attempt, iteration, "", "")
	if len(task.Inputs) > 0 {
		// What it depends on has succeeded: its outputs are what the
		// attempt received.
		if req.Inputs, _, err = lc.requests.resolveInputs(ctx, lc.runID, lc.wf, task); err != nil {
			return executor.Request{}, fmt.Errorf("inputs of task %q: %w", task.ID, err)
		}
	}
	return req, nil
}

// restoreCommands are the commands that put the run's worktree back at
// the expected tip without detaching HEAD.
func restoreCommands(root, expected string, paths []string) []string {
	cmds := []string{fmt.Sprintf("git -C %s reset --hard %s", shellQuote(root), expected)}
	var untracked []string
	for _, p := range paths {
		if !strings.HasPrefix(p, "(") {
			untracked = append(untracked, shellQuote(p))
		}
	}
	if len(untracked) > 0 {
		cmds = append(cmds, fmt.Sprintf("git -C %s clean -f -- %s", shellQuote(root), strings.Join(untracked, " ")))
	}
	return cmds
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '/' || r == '.' || r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// complete completes the open intent of task: the move when
// the run's worktree is still at the expected tip, its record when the
// move was made. No check runs again.
func (lc *laneCoord) complete(ctx context.Context, task string) integrationResult {
	l := lc.lanes[task]
	r := integrationResult{task: task, to: runmodel.Running, lane: l, expected: lc.expected}
	s, st, err := lc.observeIntent(ctx, l)
	if err != nil {
		r.err = err
		return r
	}
	switch s {
	case intentBefore:
		exp := &runmodel.ExpectedTree{TreeSHA256: lc.expected.TreeSHA256, Tip: l.MergeInto}
		if lc.expected.Tip != l.MergeInto {
			r.err = fmt.Errorf("lane %s: the expected tip %s is not the intent's %s", gitmodel.LaneName(task, l.Generation), short(lc.expected.Tip), short(l.MergeInto))
			return r
		}
		return lc.move(ctx, task, l, exp, r)
	case intentAfter:
		snap, err := lc.repo.Scan(ctx, lc.runWorkDir(), lc.stateDir)
		if err != nil || snap.Hash() != l.TreeSHA256 {
			return lc.moveFailed(ctx, task, l, st, "the run's tree at the candidate is not the candidate's", r)
		}
		return lc.merged(ctx, task, l, snap, r)
	}
	return lc.moveFailed(ctx, task, l, st, "the run's worktree is neither at the expected tip nor at the candidate", r)
}
