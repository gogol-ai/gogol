package engine

import (
	"context"
	"fmt"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// isDriftHalt reports whether h is a drift halt: the halt
// a completion from a judgement records for a changed run tree.
func isDriftHalt(h *runmodel.Halt) bool {
	return h != nil && h.Reason == runmodel.HaltRunTreeChanged && h.Judged
}

// currentTree is the run's tree as the expected tree records it: the hash
// of its working directory and, in a run that makes run commits, its
// branch's head.
func (dr *driftReader) currentTree(ctx context.Context, run runmodel.RunRecord) (*runmodel.ExpectedTree, *snapshot.Snapshot, error) {
	snap, err := dr.repo.Scan(ctx, run.WorkDir, dr.stateDir)
	if err != nil {
		return nil, nil, fmt.Errorf("hash the run's tree: %w", err)
	}
	cur := &runmodel.ExpectedTree{TreeSHA256: snap.Hash()}
	if wt := run.Worktree; wt != nil && run.RunCommits {
		if cur.Tip, err = dr.repo.Head(ctx, wt.Root, wt.Branch); err != nil {
			return nil, nil, err
		}
	}
	return cur, snap, nil
}

// driftChanged compares the run's tree with the expected tree of its
// drift halt: nil when they are the same, else the paths that differ (up
// to what can be named) and the current tree.
func (dr *driftReader) driftChanged(ctx context.Context, run runmodel.RunRecord) ([]string, *runmodel.ExpectedTree, error) {
	cur, snap, err := dr.currentTree(ctx, run)
	if err != nil {
		return nil, nil, err
	}
	exp := run.ExpectedTree
	if exp != nil && cur.TreeSHA256 == exp.TreeSHA256 && (exp.Tip == "" || cur.Tip == exp.Tip) {
		return nil, cur, nil
	}
	var changed []string
	if exp != nil && exp.Tip != "" && run.Worktree != nil {
		if prefix, err := dr.repo.Prefix(ctx, run.WorkDir); err == nil {
			changed, _ = dr.repo.TreeDiff(ctx, run.Worktree.Root, exp.Tip, prefix, snap, dr.repo.Excluder(run.WorkDir, dr.stateDir))
		}
		if cur.Tip != exp.Tip {
			changed = append(changed, fmt.Sprintf("(branch %s moved from %s to %s)", run.Worktree.Branch, short(exp.Tip), short(cur.Tip)))
		}
	}
	if len(changed) == 0 {
		changed = []string{"(the tree's hash differs)"}
	}
	return changed, cur, nil
}

// dependsOn reports whether task id depends on dep, directly or not.
func dependsOn(wf *workflow.Workflow, id, dep string) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(id string) bool {
		t, ok := wf.Task(id)
		if !ok || seen[id] {
			return false
		}
		seen[id] = true
		for _, d := range t.DependsOn {
			if d == dep || walk(d) {
				return true
			}
		}
		return false
	}
	return walk(id)
}

// compareRecovered makes the comparison a completion from a judgement
// states: the run's tree against the judged tree for an
// exclusive success (a difference halts the run with the success) and
// for NeedsHuman (reported, deciding nothing).
func (c *coordinator) compareRecovered(ctx context.Context, run runmodel.RunRecord, workDir string, task workflow.Task, wr workerResult, j rules.Judgement, m *finishMode) error {
	state := evidenceState(wr.res, wr.v)
	tc := map[string]any{}
	m.treeCheck = tc
	switch {
	case wr.v.tree == "" || (state != runmodel.Succeeded && state != runmodel.NeedsHuman):
		tc["tree_check"] = "no_anchor"
		return nil
	case state == runmodel.Succeeded && task.Lane():
		// The lane's commit is checked again by its integration.
		tc["tree_check"] = "commit"
		return nil
	case state == runmodel.Succeeded && !task.Exclusive():
		tc["tree_check"] = "not_compared"
		return nil
	}
	snap, err := c.repo.Scan(ctx, workDir, c.stateDir)
	if err != nil {
		return fmt.Errorf("task %q: hash the run's tree to complete its judged attempt: %w", task.ID, err)
	}
	kind := "worktree"
	if state == runmodel.Succeeded && j.Anchor.Publishes() {
		kind = "commit"
	}
	tc["tree_check"] = kind
	equal := snap.Hash() == wr.v.tree
	tc["tree_equal"] = equal
	if !equal {
		var changed []string
		if j.Anchor.Publishes() {
			if prefix, err := c.repo.Prefix(ctx, workDir); err == nil {
				changed, _ = c.repo.TreeDiff(ctx, j.Anchor.Root, j.Anchor.Commit, prefix, snap, c.repo.Excluder(workDir, c.stateDir))
			}
		} else {
			changed = changedPaths(c.repo, c.stateDir, run.ID, task.ID, j.Attempt, snap)
		}
		tc["tree_changed_paths"] = len(changed)
		if state == runmodel.Succeeded {
			if len(changed) == 0 {
				changed = []string{"(the tree's hash differs)"}
			}
			if len(changed) > 10 {
				changed = changed[:10]
			}
			m.drift = changed
		}
	}
	attemptHook("recover:compared:" + task.ID)
	return nil
}
