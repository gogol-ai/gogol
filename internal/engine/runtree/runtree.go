// Package runtree is what a landing and a push both do
// with a run's worktree before anything moves or is sent: they check that
// the run succeeded in a worktree that is still there, compare the tree
// with the run's final evidence anchor, and commit the leftovers a
// verification judged.
//
// It is shared by use cases of the engine and lies below it: it
// declares the ports it needs (Repo, Records, Clock), the engine supplies
// them, and it does not import the engine. It decides nothing about the
// landing or the push: a refusal is returned as its kind and text, which
// the caller wraps in its own.
package runtree

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Kinds of the refusals this package gives.
const (
	RunStatus       = "run_status"
	NoWorktree      = "no_worktree"
	WorktreeInvalid = "worktree_invalid"
	TreeChanged     = "tree_changed"
	NoAnchor        = "no_anchor"
)

// Repo is what the checks read of the repository, and the one commit they
// make.
type Repo interface {
	ChangedPaths(ctx context.Context, gitDir, a, b string) ([]string, error)
	// Commit commits the work tree of root on branch; made is false when
	// there was nothing to commit.
	Commit(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (sha string, made bool, err error)
	Dirty(ctx context.Context, root string) ([]string, error)
	RevParse(ctx context.Context, dir, rev string) (string, error)
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	Verify(ctx context.Context, root, branch string) error
}

// Records is what the final anchor is read from.
type Records interface {
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
}

// Clock stamps the land commit.
type Clock interface {
	Now() time.Time
}

// Tree checks the worktree of a run and commits its leftovers.
type Tree struct {
	Repo     Repo
	StateDir string
	Clock    Clock
	// JudgedChanges lists the paths that differ between the tree an attempt
	// was judged on, where it was saved, and cur; nil when it was not saved.
	// Without this function no judged tree is known to be saved.
	JudgedChanges func(runID, taskID string, attempt int, cur *snapshot.Snapshot) []string
	// BeforeCommit, if set, is called just before the land commit is made
	// (tests).
	BeforeCommit func()
}

// StatusRefusal refuses a run that did not succeed, for a command that
// would have verb (landed, pushed) it; "" when it succeeded.
func StatusRefusal(run runmodel.RunRecord, verb string) (kind, msg string) {
	if run.Status == runmodel.RunSucceeded {
		return "", ""
	}
	why := fmt.Sprintf("its status is %s", run.Status)
	if run.Status == runmodel.RunRunning {
		why += "; no process owns it, so it was interrupted: resume it with gogol resume " + run.ID
	}
	return RunStatus, fmt.Sprintf("only a succeeded run can be %s, and %s", verb, why)
}

// NoWorktreeRefusal refuses a run that did not run in a worktree, for a
// command that would verb (land, push) its branch.
func NoWorktreeRefusal(run runmodel.RunRecord, verb string) (kind, msg string) {
	if run.Worktree != nil {
		return "", ""
	}
	return NoWorktree, fmt.Sprintf("run %s did not run in a worktree, so it has no branch to %s; its changes are in %s", run.ID, verb, run.WorkDir)
}

// WorktreeRefusal refuses a run whose worktree no longer exists, is not a
// linked worktree, or does not have the run's branch checked out.
func (t Tree) WorktreeRefusal(ctx context.Context, run runmodel.RunRecord) (kind, msg string) {
	wt := run.Worktree
	if err := t.Repo.Verify(ctx, wt.Root, wt.Branch); err != nil {
		return WorktreeInvalid, fmt.Sprintf("%v. The run worked in the git worktree %s on branch %s (made from %s); "+
			"restore it (in the repository: git worktree prune, then git worktree add %s %s), or inspect the branch with git log %s",
			err, wt.Root, wt.Branch, short(wt.BaseCommit), wt.Root, wt.Branch, wt.Branch)
	}
	return "", ""
}

// Comparison is a run's tree against its final anchor.
type Comparison struct {
	// Anchor is the run's final anchor, nil without one.
	Anchor *runmodel.AnchorRef
	// Tree is the run's working directory as hashed now.
	Tree *snapshot.Snapshot
	// Dirty are the worktree's uncommitted paths, Outside those of them
	// outside the run's working directory.
	Dirty, Outside []string
	// Changed: there is no anchor, the hashes differ, or Outside holds a
	// path.
	Changed bool
}

// Compare hashes the run's working directory and compares it with the
// run's final anchor; dirty are the worktree's uncommitted
// paths.
func (t Tree) Compare(ctx context.Context, s Records, run runmodel.RunRecord, dirty []string) (Comparison, error) {
	anchor, err := finalAnchor(ctx, s, run)
	if err != nil {
		return Comparison{}, err
	}
	cur, err := t.Repo.Scan(ctx, run.WorkDir, t.StateDir)
	if err != nil {
		return Comparison{}, fmt.Errorf("hash the worktree: %w", err)
	}
	c := Comparison{Anchor: anchor, Tree: cur, Dirty: dirty}
	if prefix, err := filepath.Rel(run.Worktree.Root, run.WorkDir); err == nil && prefix != "." {
		p := filepath.ToSlash(prefix) + "/"
		for _, d := range dirty {
			if !strings.HasPrefix(d, p) {
				c.Outside = append(c.Outside, d)
			}
		}
	}
	c.Changed = anchor == nil || anchor.Tree != cur.Hash() || len(c.Outside) > 0
	return c, nil
}

// finalAnchor is the tree of the latest anchored decision of the run, read
// from the store (runmodel.FinalAnchorOf).
func finalAnchor(ctx context.Context, s Records, run runmodel.RunRecord) (*runmodel.AnchorRef, error) {
	evs, err := s.Events(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	atts := map[string][]runmodel.AttemptRecord{}
	for _, c := range runmodel.AnchorEvents(evs) {
		if _, ok := atts[c.Task]; ok {
			continue
		}
		if atts[c.Task], err = s.Attempts(ctx, run.ID, c.Task); err != nil {
			return nil, err
		}
	}
	return runmodel.FinalAnchorOf(evs, atts), nil
}

// ChangeRefusal explains a comparison that found a change: a tree that
// differs from the final anchor, or a run without one. The text ends in a
// newline; the caller adds what was not done and the way on.
func (t Tree) ChangeRefusal(run runmodel.RunRecord, c Comparison) (kind, msg string) {
	anchor, cur := c.Anchor, c.Tree.Hash()
	var b strings.Builder
	switch {
	case anchor == nil:
		fmt.Fprintf(&b, "the run recorded no evidence anchor, so its tree was never bound to evidence\n  now: tree %s\n", cur)
		return NoAnchor, b.String()
	case len(c.Outside) > 0 && anchor.Tree == cur:
		fmt.Fprintf(&b, "the worktree has uncommitted changes outside the run's working directory, which no evidence judged: %s\n",
			gitmodel.List(c.Outside, 10))
		return TreeChanged, b.String()
	}
	fmt.Fprintf(&b, "the tree changed since the run's evidence was given\n")
	fmt.Fprintf(&b, "  anchor: tree %s (task %s, attempt %d)\n  now:    tree %s\n", anchor.Tree, anchor.Task, anchor.Attempt, cur)
	// Only NeedsHuman attempts and reviews save the judged tree.
	var changed []string
	if t.JudgedChanges != nil {
		changed = t.JudgedChanges(run.ID, anchor.Task, anchor.Attempt, c.Tree)
	}
	switch {
	case len(changed) > 0:
		fmt.Fprintf(&b, "  changed paths (%d): %s\n", len(changed), gitmodel.List(changed, 10))
	case len(c.Dirty) > 0:
		fmt.Fprintf(&b, "  changed paths: unknown (the judged tree was not saved); uncommitted in the worktree (%d, the run's own leftovers included): %s\n",
			len(c.Dirty), gitmodel.List(c.Dirty, 10))
	default:
		b.WriteString("  changed paths: unknown (the judged tree was not saved)\n")
	}
	if len(c.Outside) > 0 {
		fmt.Fprintf(&b, "  uncommitted outside the run's working directory: %s\n", gitmodel.List(c.Outside, 10))
	}
	return TreeChanged, b.String()
}

// Words are the words of a leftover commit's errors: what was being done
// (landing, pushing), what was then not done (landed, sent), what was not
// moved, and the command to run again.
type Words struct{ Doing, Undone, NotMoved, Again string }

// LeftoverCommit is a land commit made after a verification: SHA is "" when
// none was made, Made false when there was nothing to commit, Paths the
// number of paths it changed.
type LeftoverCommit struct {
	SHA   string
	Made  bool
	Paths int
}

// Verified is what a verification judged: the snapshot commit Source of
// the worktree, made on the branch tip Tip, whose tree hashed to Tree.
// AnchorTree is the tree of the run's final anchor.
type Verified struct{ Tip, Source, Tree, AnchorTree string }

// CommitLeftovers commits the worktree's leftovers as the land commit
// after a verification judged v: the worktree must still hash
// to v.Tree, and after the commit the land commit's tree must be the
// snapshot's, the worktree clean and still hashing to v.Tree.
// gitDir is the repository's git directory, for counting the
// changed paths. An error after the commit still returns it.
func (t Tree) CommitLeftovers(ctx context.Context, run runmodel.RunRecord, w Words, gitDir string, v Verified) (LeftoverCommit, error) {
	wt := run.Worktree
	var lc LeftoverCommit
	now, err := t.Repo.Scan(ctx, run.WorkDir, t.StateDir)
	if err != nil {
		return lc, fmt.Errorf("hash the worktree: %w", err)
	}
	if now.Hash() != v.Tree {
		return lc, fmt.Errorf("the worktree changed while %s (now tree %s, verified %s); nothing was committed or %s: check the worktree, then run %s again",
			w.Doing, short(now.Hash()), short(v.Tree), w.Undone, w.Again)
	}
	if t.BeforeCommit != nil {
		t.BeforeCommit()
	}
	sha, made, err := t.Repo.Commit(ctx, wt.Root, wt.Branch, gitmodel.LandMessage{Run: run.ID, TreeSHA256: v.AnchorTree}, t.Clock.Now())
	if err != nil {
		return lc, fmt.Errorf("the land commit could not be made; nothing was %s: %w", w.Undone, err)
	}
	lc.SHA, lc.Made = sha, made
	if paths, err := t.Repo.ChangedPaths(ctx, gitDir, v.Tip, sha); err == nil {
		lc.Paths = len(paths)
	}
	treeL, err1 := t.Repo.RevParse(ctx, wt.Root, sha+"^{tree}")
	treeS, err2 := t.Repo.RevParse(ctx, wt.Root, v.Source+"^{tree}")
	left, err3 := t.Repo.Dirty(ctx, wt.Root)
	after, err4 := t.Repo.Scan(ctx, run.WorkDir, t.StateDir)
	if err := errors.Join(err1, err2, err3, err4); err != nil || treeL != treeS || len(left) > 0 || after.Hash() != v.Tree {
		why := gitmodel.List(left, 10)
		if err != nil {
			why = err.Error()
		} else if treeL != treeS {
			why = fmt.Sprintf("the land commit's tree %s is not the verified snapshot's %s", short(treeL), short(treeS))
		}
		return lc, fmt.Errorf("the worktree changed while %s (%s); the land commit %s stays on %s and %s: check the worktree, then run %s again",
			w.Doing, why, short(sha), wt.Branch, w.NotMoved, w.Again)
	}
	return lc, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
