//go:build unix

package verify

import (
	"context"
	"fmt"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// checkFinalAnchor: the target must hold the run's final anchor (D5).
func (v *verifier) checkFinalAnchor(ctx context.Context) error {
	if v.req.Task != "" {
		return nil
	}
	if v.run.Status != runmodel.RunSucceeded {
		v.rep.Note("final anchor not checked: the run is %s", v.run.Status)
		return nil
	}
	fa := runmodel.FinalAnchorOf(Records(v.p.Events), v.p.Attempts)
	if fa == nil {
		detail := "the run recorded no final anchor"
		if onlyAdoptions(v.decisions) {
			detail += ": its only decisions are adoptions by done_if probes, which carry no anchor"
		}
		v.rep.Add(Item{What: "final tree", Kind: KindCannotVerify, Contrib: Unverifiable, Detail: detail})
		return nil
	}
	s, err := v.hash(ctx, v.target)
	if err != nil {
		return err
	}
	it := Item{What: "final tree", Recorded: "tree " + short12(fa.Tree), Now: "tree " + short12(s.Hash())}
	exact, perm := v.matches(fa.Task, fa.Attempt, fa.Tree, s)
	where := "target " + short12(v.target) + " holds the final anchor"
	if v.snapshot != nil {
		where = "snapshot " + short12(v.target) + " of the worktree holds the final anchor (uncommitted)"
	}
	committed := false
	if a, ok := v.p.attempt(fa.Task, fa.Attempt); ok && a.CommitSHA != "" {
		committed = true
	}
	switch {
	case exact:
		it.Kind, it.Detail = KindReproduced, where
	case perm:
		it.Kind, it.Detail = KindPermBits, where
	case v.snapshot != nil && v.w1 != nil && v.w1.Hash() == fa.Tree:
		it.Kind, it.Contrib = KindCannotVerify, Unverifiable
		it.Detail = "the worktree holds the final anchor but its git snapshot does not (filters, attributes or permission bits git does not store)"
	case v.snapshot != nil:
		it.Kind, it.Contrib, it.Count = KindMismatch, Mismatch, CountTree
		it.Detail = fmt.Sprintf("the run's worktree does not hold the run's final anchor (task %s, attempt %d): changed after the run; %s",
			fa.Task, fa.Attempt, v.changedText(fa))
	case !committed && v.targetSource == "branch" && v.wtGone:
		it.Kind, it.Contrib = KindCannotVerify, Unverifiable
		it.Detail = "the final tree was never committed and the run's worktree is gone"
	case !committed && v.targetSource == "branch" && v.wtErr != nil:
		it.Kind, it.Contrib = KindCannotVerify, Unverifiable
		it.Detail = "the final tree was never committed and the run's worktree is not on its branch: " + v.wtErr.Error()
	default:
		it.Kind, it.Contrib, it.Count = KindMismatch, Mismatch, CountTree
		it.Detail = fmt.Sprintf("the target does not hold the run's final anchor (task %s, attempt %d)", fa.Task, fa.Attempt)
	}
	v.rep.Add(it)
	return nil
}

// onlyAdoptions reports whether a run was decided, and by adoptions only:
// such a run has no anchored decision.
func onlyAdoptions(ds []Decision) bool {
	for _, d := range ds {
		if !d.Adopted {
			return false
		}
	}
	return len(ds) > 0
}

// changedText names the paths of the worktree that differ from the final
// anchor, as land's tree_changed does: from a saved manifest of the
// anchoring attempt that hashes to the anchor, else the snapshot's
// uncommitted paths.
func (v *verifier) changedText(fa *runmodel.AnchorRef) string {
	for _, m := range v.p.Manifests[manifestKey(fa.Task, fa.Attempt)] {
		if m.Hash() != fa.Tree {
			continue
		}
		var paths []string
		for _, c := range snapshot.Changes(m, v.w1) {
			paths = append(paths, c.Path)
		}
		return fmt.Sprintf("changed paths (%d): %s", len(paths), gitmodel.List(paths, 10))
	}
	return fmt.Sprintf("changed paths unknown; uncommitted paths (%d): %s", len(v.snapshot.paths), gitmodel.List(v.snapshot.paths, 10))
}

// commitOf is a decision's recorded run commit, from the attempt row.
func (v *verifier) commitOf(d Decision) string {
	if a, ok := v.p.attempt(d.Task, d.Attempt); ok {
		return a.CommitSHA
	}
	return ""
}

// checkCommits re-checks every recorded run commit from git objects (D10).
func (v *verifier) checkCommits(ctx context.Context) error {
	if v.run.Worktree == nil {
		return nil
	}
	base := v.run.Worktree.BaseCommit
	var commits []Decision
	for _, d := range v.decisions {
		if v.commitOf(d) != "" {
			commits = append(commits, d)
		}
	}
	for i, d := range commits {
		if !v.inTask(d.Task) {
			continue
		}
		a, _ := v.p.attempt(d.Task, d.Attempt)
		c := a.CommitSHA
		what := "commit " + short12(c)
		bad := func(count, detail string) {
			v.rep.Add(Item{Task: d.Task, What: what, Kind: KindMismatch, Detail: fmt.Sprintf("attempt %d: %s", a.N, detail), Contrib: Mismatch, Count: count})
		}
		if !v.git.Contains(ctx, v.top, c) {
			bad(CountTree, "the commit does not exist in the repository")
			continue
		}
		if in, err := v.git.IsAncestor(ctx, v.top, base, c); err != nil {
			return err
		} else if !in {
			bad(CountTree, "the run's base commit "+short12(base)+" is not in its history")
		}
		if v.targetSource != "at" {
			if in, err := v.git.IsAncestor(ctx, v.top, c, v.target); err != nil {
				return err
			} else if !in {
				bad(CountTree, "not in the target's history ("+short12(v.target)+"): the branch was rewritten")
			}
			if i+1 < len(commits) {
				// A lane's commit is not in another lane's: the next
				// commit is the one the next decision left on the run's
				// branch, a merged lane's candidate.
				next := v.point(commits[i+1])
				if in, err := v.git.IsAncestor(ctx, v.top, c, next); err != nil {
					return err
				} else if !in && v.git.Contains(ctx, v.top, next) {
					bad(CountTree, fmt.Sprintf("not in the history of the next run commit %s (task %s)", short12(next), commits[i+1].Task))
				}
			}
		} else if in, err := v.git.IsAncestor(ctx, v.top, c, v.target); err == nil && !in {
			v.rep.Add(Item{Task: d.Task, What: what, Kind: KindNote, Detail: "not in the history of --at " + short12(v.target)})
		}
		if err := v.judgedCommit(ctx, d, a, bad); err != nil {
			return err
		}
		if a.CommitNew {
			tr, err := v.git.HeadTrailers(ctx, v.top, c)
			switch {
			case err != nil:
				bad(CountTree, "its message cannot be read: "+err.Error())
			case !gitmodel.Names(tr, v.run.ID, d.Task, a.N):
				bad(CountTree, fmt.Sprintf("its trailers name run %q, task %q, attempt %q, not this attempt",
					tr[gitmodel.TrailerRun], tr[gitmodel.TrailerTask], tr[gitmodel.TrailerAttempt]))
			case tr[gitmodel.TrailerTree] != a.TreeSHA256:
				bad(CountTree, fmt.Sprintf("its trailer names tree %s, the attempt's anchor is %s", short12(tr[gitmodel.TrailerTree]), short12(a.TreeSHA256)))
			}
		}
		s, err := v.hash(ctx, c)
		if err != nil {
			return err
		}
		anchor := Anchor(a)
		it := Item{Task: d.Task, What: what, Recorded: "tree " + short12(anchor), Now: "tree " + short12(s.Hash())}
		switch exact, perm := v.matches(d.Task, a.N, anchor, s); {
		case exact:
			it.Kind = KindReproduced
		case perm:
			it.Kind = KindPermBits
		default:
			it.Kind, it.Contrib, it.Count = KindMismatch, Mismatch, CountTree
			it.Detail = fmt.Sprintf("attempt %d: the commit's tree does not hash to the attempt's anchor", a.N)
		}
		v.rep.Add(it)
	}
	return nil
}

// candidates are the commits where a judged tree is looked for, in order:
// the target, the recorded commits newest first, then the target's
// first-parent ancestors down to the base (D5).
func (v *verifier) candidates(ctx context.Context) ([]string, error) {
	out := []string{v.target}
	if v.run.Worktree == nil {
		return out, nil
	}
	for i := len(v.decisions) - 1; i >= 0; i-- {
		if c := v.commitOf(v.decisions[i]); c != "" && v.git.Contains(ctx, v.top, c) {
			out = append(out, c)
		}
	}
	fp, err := v.git.FirstParents(ctx, v.top, v.target, v.run.Worktree.BaseCommit)
	if err != nil {
		return nil, err
	}
	return append(out, fp...), nil
}
