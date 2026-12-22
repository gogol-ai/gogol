package engine

import (
	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// runTree gives a landing and a push the checks and the commit of a run's
// worktree that they share (package runtree), over the engine's own
// repository, clock and saved trees.
func (e *Engine) runTree() runtree.Tree {
	return runtree.Tree{
		Repo:     e.repo,
		StateDir: e.stateDir,
		Clock:    e.clock,
		JudgedChanges: func(runID, taskID string, attempt int, cur *snapshot.Snapshot) []string {
			return changedPaths(e.repo, e.stateDir, runID, taskID, attempt, cur)
		},
		BeforeCommit: func() { landAt("before-commit") },
	}
}
