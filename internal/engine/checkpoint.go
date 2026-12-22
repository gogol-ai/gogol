package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The checkpoint of a rollback-eligible attempt: before the
// start gate, under git's locks, the index is reset to the branch head,
// checkpoint.json names the branch, its head and what HEAD names, and a
// full copy of the tree is taken, its manifest last. The checkpoint and
// the copy so describe one state, the one an interrupted attempt is
// rolled back to.

// checkpointName is the checkpoint's file in the attempt's snapshot
// directory.
const checkpointName = "checkpoint.json"

// checkpointing says whether an attempt takes a checkpoint, and in which
// worktree: the run's, or its lane's.
type checkpointing struct {
	on bool
	wt *runmodel.Worktree
}

// lockHook is called at the points of taking git's locks
// ("lock:prepared:<name>", "lock:linked:<name>").
func lockHook(point string) { attemptHook(point) }

// checkpoint takes an eligible attempt's checkpoint and full copy into
// dir. The locks are released before it returns, before the start gate:
// the agent may use git itself.
func (w *worker) checkpoint(ctx context.Context, task workflow.Task, req executor.Request, dir string, rules snapshot.Rules, cp checkpointing) error {
	if cp.wt == nil {
		return errors.New("the attempt has no worktree")
	}
	locks, err := w.repo.LockGit(ctx, cp.wt.Root, cp.wt.Branch,
		gitmodel.LockOwner{Purpose: "checkpoint", Run: req.RunID, Task: task.ID, Attempt: req.Attempt}, lockHook)
	if err != nil {
		return fmt.Errorf("take git's locks in %s: %w", cp.wt.Root, err)
	}
	// Released on every return; not deferred, so that a test stopping
	// here leaves them as a crash would.
	if err := w.takeCheckpoint(ctx, task, req, dir, rules, cp); err != nil {
		_ = locks.Release()
		return err
	}
	if err := locks.Release(); err != nil {
		return fmt.Errorf("release git's locks: %w", err)
	}
	return nil
}

// takeCheckpoint is checkpoint under the locks.
func (w *worker) takeCheckpoint(ctx context.Context, task workflow.Task, req executor.Request, dir string, rules snapshot.Rules, cp checkpointing) error {
	st, err := w.repo.ReadBranch(ctx, cp.wt.Root, cp.wt.Branch)
	switch {
	case err != nil:
		return err
	case st.Head == "":
		return fmt.Errorf("branch %s names no commit", cp.wt.Branch)
	case st.HEAD != cp.wt.Branch:
		return fmt.Errorf("HEAD of %s names %s, not the branch %s", cp.wt.Root, st.HEAD, cp.wt.Branch)
	}
	if err := w.repo.ResetIndex(ctx, cp.wt.Root, st.Head, req.RunID); err != nil {
		return err
	}
	attemptHook("attempt:clean-index:" + task.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(runmodel.Checkpoint{Branch: cp.wt.Branch, Head: st.Head, HEAD: st.HEAD})
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, checkpointName), b); err != nil {
		return fmt.Errorf("write the checkpoint: %w", err)
	}
	if err := w.repo.TakeAll(ctx, req.WorkDir, w.stateDir, dir, rules); err != nil {
		return fmt.Errorf("snapshot of the working tree failed: %w", err)
	}
	attemptHook("attempt:checkpoint:" + task.ID)
	w.log.Info("checkpoint taken", "run", req.RunID, "task", task.ID, "attempt", req.Attempt, "branch", cp.wt.Branch, "head", st.Head)
	return nil
}

// readCheckpoint reads the checkpoint of an attempt's snapshot directory.
func readCheckpoint(dir string) (*runmodel.Checkpoint, error) {
	b, err := os.ReadFile(filepath.Join(dir, checkpointName))
	if err != nil {
		return nil, err
	}
	var c runmodel.Checkpoint
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("read the checkpoint: %w", err)
	}
	if c.Branch == "" || c.Head == "" {
		return nil, errors.New("read the checkpoint: incomplete")
	}
	return &c, nil
}
