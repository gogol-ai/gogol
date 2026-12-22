package land

import (
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Kinds of Refusal.
const (
	KindRunStatus          = runtree.RunStatus
	KindRunOwned           = "run_owned"
	KindNoWorktree         = runtree.NoWorktree
	KindWorktreeInvalid    = runtree.WorktreeInvalid
	KindCheckout           = "checkout"
	KindBaseMoved          = "base_moved"
	KindTreeChanged        = runtree.TreeChanged
	KindNoAnchor           = runtree.NoAnchor
	KindWouldOverwrite     = "would_overwrite"
	KindSignaturesRequired = "signatures_required"
	// Refusals of a squash or merge landing.
	KindConflicts       = "conflicts"
	KindGateFailed      = "gate_failed"
	KindGateUnavailable = "gate_unavailable"
	KindGitVersion      = "git_version"
	KindInterrupted     = "interrupted"
	// KindReplayed: the run was replayed from a cassette; no
	// mode and no flag lands it.
	KindReplayed = "replayed"
	// KindJournalHead: --expect-head names a head the run's journal chain
	// does not hold, or the chain is broken or unchained.
	KindJournalHead = "journal_head"
	// KindInto: the checkout is not on the branch, or not at the commit,
	// that --into names.
	KindInto = "into"
	// KindRequiredTree: a directory named by --require-tree does not hash
	// to the required tree, or cannot be hashed.
	KindRequiredTree = "required_tree"
	// KindRequiredSnapshot: a dependency snapshot named by
	// --require-snapshot is not intact or not of the required tree.
	KindRequiredSnapshot = "required_snapshot"
)

// Refusal is a typed refusal of a landing.
type Refusal struct {
	Kind string
	Msg  string
}

func (r *Refusal) Error() string { return r.Msg }
func (r *Refusal) Unwrap() error { return ErrRefused }

func refuse(kind, format string, a ...any) error {
	return &Refusal{Kind: kind, Msg: fmt.Sprintf(format, a...)}
}

// conflictRefusal lists the paths where merging HEAD and the run's source
// conflicts.
func conflictRefusal(run runmodel.RunRecord, co *gitmodel.CheckoutInfo, src, kind string, conflicts []string) error {
	what := "branch tip"
	if kind == runmodel.VerifySourceSnapshot {
		what = "uncommitted worktree (snapshot)"
	}
	shown := conflicts[:min(len(conflicts), 20)]
	more := ""
	if len(conflicts) > len(shown) {
		more = fmt.Sprintf(" (and %d more)", len(conflicts)-len(shown))
	}
	return refuse(KindConflicts, "merging %s at %s and the run's %s %s conflicts in %d %s: %s%s\n"+
		"gogol does not resolve conflicts; nothing was changed and no check ran.\n"+
		"Merge by hand (git merge %s; the result is not verified by gogol), or start a new run from %s",
		co.Branch, shortSHA(co.Head), what, shortSHA(src), len(conflicts), plural(len(conflicts), "path"), strings.Join(shown, ", "), more,
		run.Worktree.Branch, co.Branch)
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// treeRefusal refuses a tree that differs from the final anchor, or a run
// without one, and says how to land it anyway.
func (l *lander) treeRefusal(cmp runtree.Comparison) error {
	run, mode := l.run, l.mode
	kind, what := l.tree.ChangeRefusal(run, cmp)
	if mode != runmodel.LandModeFF {
		// No evidence judged this tree, so no gate could pass.
		return refuse(kind, "%sNothing was verified or landed: --accept-changes cannot be combined with --%s; commit the change through a new run, "+
			"or, if the base has not moved, land by fast-forward: gogol land %s --accept-changes --reason <text>", what, mode, run.ID)
	}
	return refuse(kind, "%sTo land this tree anyway: gogol land %s --accept-changes --reason <text>", what, run.ID)
}
