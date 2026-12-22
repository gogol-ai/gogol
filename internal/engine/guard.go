package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// guardDirRel is where an attempt's snapshot and copies of protected files
// live, relative to the state directory. It is written before the work
// starts, so that recovery finds it after a crash.
func guardDirRel(runID, taskID string, attempt int) string {
	return filepath.Join("runs", runID, "guard", fmt.Sprintf("%s.%d", taskID, attempt))
}

// endName is the manifest of the tree a reviewed attempt left, saved in its
// snapshot directory as the last step of its worker.
const endName = "end.json"

// recordEnd saves end.json for an attempt of a reviewed task, or of one that
// rolls back, that took its
// snapshot: scanned, when a step of the attempt has just scanned the tree,
// else a fresh scan. A failure is logged, not fatal: the gap after this
// attempt then reads as unknown.
func (w *worker) recordEnd(ctx context.Context, task workflow.Task, req executor.Request, scanned *snapshot.Snapshot) {
	if task.Review == nil && !task.RollsBack() {
		return
	}
	dir := filepath.Join(w.stateDir, guardDirRel(req.RunID, task.ID, req.Attempt))
	if _, err := w.repo.LoadSnapshotDir(dir); err != nil {
		return // no complete snapshot: the work never ran
	}
	snap := scanned
	if snap == nil {
		var err error
		if snap, err = w.repo.Scan(context.WithoutCancel(ctx), req.WorkDir, w.stateDir); err != nil {
			w.log.Error("record the tree the attempt left failed", "run", req.RunID, "task", task.ID, "attempt", req.Attempt, "error", err)
			return
		}
	}
	if err := w.repo.SaveSnapshot(snap, filepath.Join(dir, endName)); err != nil {
		w.log.Error("record the tree the attempt left failed", "run", req.RunID, "task", task.ID, "attempt", req.Attempt, "error", err)
	}
}

func rulesOf(t workflow.Task) snapshot.Rules {
	return snapshot.Rules{Protected: t.ProtectedFiles, Writes: t.Writes}
}

// work runs one attempt in a worker goroutine: the task's work and then its
// evidence (verdict and checks). A guarded task's work is wrapped by the
// write boundary: snapshot before, comparison after, and on a violation the
// protected files are restored and no check runs, since the checks would
// judge a tree the agent shaped.
//
// A reviewed task takes the same snapshot with a copy of every listed file,
// from which its reviewer's diff is made and anything the reviewer changes
// is restored; one that is also guarded uses it for both.
//
// An attempt that starts with a rollback (rollbackFrom > 0) first
// puts the tree back to the task start, inside its exclusive window and
// before its snapshot; a rollback that fails ends the attempt before its
// work, with no snapshot.
//
// hist is what the attempt is told about its task's earlier attempts,
// rendered into req.History before the work: after the rollback,
// whose summary it includes.
func (w *worker) work(ctx context.Context, task workflow.Task, req executor.Request, rollbackFrom int, hist *attemptHistory, cp checkpointing) (executor.Result, verification) {
	if !task.Exclusive() {
		if agentPart(task) {
			req.Agent.History = w.hist.render(hist, task, req, nil)
		}
		res := w.execute(ctx, task, req)
		v := w.verify(ctx, task, req, &res) // before res is copied: it may change res
		return res, v
	}
	var rb *runmodel.RollbackRecord
	if rollbackFrom > 0 {
		var msg string
		rb, msg = w.rollbacks.rollback(context.WithoutCancel(ctx), req.RunID, req.WorkDir, task, req.Attempt, rollbackFrom, false)
		if msg != "" {
			w.log.Error("rollback failed", "run", req.RunID, "task", task.ID, "attempt", req.Attempt, "error", msg)
			return w.rollbacks.rollbackFailed(msg), verification{rollback: rb}
		}
	}
	if agentPart(task) {
		req.Agent.History = w.hist.render(hist, task, req, rb)
	}
	res, v := w.exclusiveWork(ctx, task, req, cp)
	v.rollback = rb
	return res, v
}

// exclusiveWork is work for an exclusive task after its rollback, if any.
// A rollback-eligible attempt (cp.on) takes its git checkpoint and a full
// copy of the tree first, under git's locks.
func (w *worker) exclusiveWork(ctx context.Context, task workflow.Task, req executor.Request, cp checkpointing) (executor.Result, verification) {
	// The boundary must hold also when the run is cancelled: the snapshot is
	// compared and restored whatever ctx says.
	gctx := context.WithoutCancel(ctx)
	dir := filepath.Join(w.stateDir, guardDirRel(req.RunID, task.ID, req.Attempt))
	rules := rulesOf(task)
	infra := func(format string, args ...any) (executor.Result, verification) {
		now := w.clock.Now()
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: fmt.Sprintf(format, args...),
			StartedAt: now, FinishedAt: now}, verification{}
	}

	start := time.Now()
	take, what := w.repo.Take, "write boundary"
	switch {
	case task.Review != nil:
		take, what = w.repo.TakeAll, "review"
	case task.RollsBack():
		// Every attempt keeps a full copy: the earliest is the task start a
		// later rollback restores.
		take, what = w.repo.TakeAll, "rollback"
	}
	if cp.on {
		// An eligible attempt keeps a full copy too, even when it is only
		// guarded: the tree an interrupted attempt is rolled back to.
		if err := w.checkpoint(gctx, task, req, dir, rules, cp); err != nil {
			return infra("checkpoint: %v, so the attempt was not run", err)
		}
	} else if err := take(gctx, req.WorkDir, w.stateDir, dir, rules); err != nil {
		return infra("%s: snapshot of the working tree failed, so the attempt was not run: %v", what, err)
	}
	w.log.Info("snapshot taken", "run", req.RunID, "task", task.ID, "attempt", req.Attempt, "for", what, "took", time.Since(start))

	res := w.execute(ctx, task, req)
	if !task.Guarded() {
		v := w.verify(ctx, task, req, &res) // before res is copied: it may change res
		return res, v
	}

	start = time.Now()
	vs, err := w.repo.Compare(gctx, req.WorkDir, w.stateDir, dir, rules)
	w.log.Info("write boundary compared", "run", req.RunID, "task", task.ID, "attempt", req.Attempt,
		"took", time.Since(start), "violations", len(vs))
	if err != nil {
		return infra("write boundary: comparing the working tree failed, so the attempt's writes are unknown: %v", err)
	}
	if len(vs) > 0 {
		var v verification
		// The verdict is evidence even when the violation overrides it.
		v.verdict, v.reason = verdictOf(task, res)
		v.violations = vs
		markViolation(&res, vs)
		return res, v
	}
	v := w.verify(ctx, task, req, &res) // before res is copied: it may change res
	return res, v
}

// markViolation makes the attempt a failure of class violation, whatever its
// outcome: a clean exit and a pass verdict are not success once the work
// broke the write rules. A cancelled or timed-out attempt keeps its outcome.
func markViolation(res *executor.Result, vs []snapshot.Violation) {
	if res.Outcome == executor.OutcomeSucceeded {
		res.Outcome = executor.OutcomeFailed
	}
	res.ErrorClass = executor.ClassViolation
	res.Error = snapshot.Describe(vs)
}

// recoverGuard compares the working tree with the snapshot of an interrupted
// guarded attempt and restores protected files, as after a finished one. An
// attempt without a complete snapshot never ran its work: nothing to compare.
func (sv *salvager) recoverGuard(ctx context.Context, runID, workDir string, t workflow.Task, attempt int) ([]snapshot.Violation, error) {
	dir := filepath.Join(sv.stateDir, guardDirRel(runID, t.ID, attempt))
	vs, err := sv.repo.Compare(ctx, workDir, sv.stateDir, dir, rulesOf(t))
	if errors.Is(err, snapshot.ErrNoSnapshot) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("compare the working tree of the interrupted attempt with its snapshot: %w", err)
	}
	return vs, nil
}
