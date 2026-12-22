package worktree

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Lanes: a lane is a linked worktree of the run's repository on
// a branch of its own below gogol/lane/, made from the run's branch, whose
// verified work is merged back into the run's branch by a candidate commit
// and one fast-forward of the run's worktree.

// CommitLeftover commits what the run's worktree at root holds on branch
// as a leftover commit (Commit's rules), then checks that the worktree is
// clean at the branch's head: a file Commit could not take (an ignored
// rule changed meanwhile, a file written during the commit) is an error.
// made is false when the tree already equals the head's: nothing was left.
func CommitLeftover(ctx context.Context, root, branch string, msg LeftoverMessage, at time.Time) (sha string, made bool, err error) {
	sha, made, err = Commit(ctx, root, branch, msg, at)
	if err != nil {
		return "", false, err
	}
	tracked, untracked, err := statusAll(ctx, root)
	if err != nil {
		return "", false, err
	}
	if len(tracked)+len(untracked) > 0 {
		return sha, made, fmt.Errorf("the run's worktree is not clean after the leftover commit (%s)", list(append(tracked, untracked...), 10))
	}
	return sha, made, nil
}

// CreateLane adds the lane's worktree at path on the new branch, made at
// base, in the repository of top (the run's worktree). The branch must not
// exist (ErrBranchExists) and path must not exist.
func CreateLane(ctx context.Context, top, path, branch, base string) error {
	return Create(ctx, top, path, branch, base)
}

// AddLaneWorktree adds the worktree of an existing lane branch at path:
// what recovery does when the branch was made and the worktree was not.
func AddLaneWorktree(ctx context.Context, top, path, branch string) error {
	_, err := run(ctx, top, "worktree", "add", path, branch)
	return err
}

// InspectLane reads what exists of a lane's branch and worktree, from the
// repository of top.
func InspectLane(ctx context.Context, top, path, branch string) (LaneGit, error) {
	var g LaneGit
	if out, err := run(ctx, top, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err == nil {
		g.BranchTip = strings.TrimSpace(out)
	}
	out, err := run(ctx, top, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return g, err
	}
	var cur struct {
		path, head, branch string
	}
	flush := func() {
		if cur.path != "" && samePath(cur.path, path) {
			g.Worktree, g.WorktreeHead = true, cur.head
			g.WorktreeBranch = strings.TrimPrefix(cur.branch, "refs/heads/")
		}
		cur.path, cur.head, cur.branch = "", "", ""
	}
	for _, f := range strings.Split(out, "\x00") {
		switch {
		case f == "":
			flush()
		case strings.HasPrefix(f, "worktree "):
			cur.path = strings.TrimPrefix(f, "worktree ")
		case strings.HasPrefix(f, "HEAD "):
			cur.head = strings.TrimPrefix(f, "HEAD ")
		case strings.HasPrefix(f, "branch "):
			cur.branch = strings.TrimPrefix(f, "branch ")
		}
	}
	flush()
	return g, nil
}

// Parents returns the parents of commit sha.
func Parents(ctx context.Context, dir, sha string) ([]string, error) {
	out, err := runc(ctx, dir, "rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(out)
	if len(f) == 0 {
		return nil, fmt.Errorf("commit %s not found", short(sha))
	}
	return f[1:], nil
}

// TreeOf is the git tree of commit sha.
func TreeOf(ctx context.Context, dir, sha string) (string, error) {
	out, err := runc(ctx, dir, "rev-parse", "--verify", sha+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// MakeLaneCandidate merges laneTip into runTip without touching any ref,
// index or work tree (MergeTree), in the repository of top. When runTip
// is the lane's base the candidate is laneTip. msg's TreeSHA256 is filled
// by the caller once the candidate's tree is hashed; the commit's date is
// at.
func MakeLaneCandidate(ctx context.Context, top, runTip, laneBase, laneTip string, msg LaneMergeMessage, at time.Time) (LaneCandidate, error) {
	if runTip == laneBase {
		ok, err := IsAncestor(ctx, top, laneBase, laneTip)
		if err != nil {
			return LaneCandidate{}, err
		}
		if !ok {
			return LaneCandidate{}, fmt.Errorf("lane tip %s does not descend from its base %s", short(laneTip), short(laneBase))
		}
		return LaneCandidate{Commit: laneTip, Fast: true}, nil
	}
	tree, conflicts, err := MergeTree(ctx, top, runTip, laneTip)
	if err != nil {
		return LaneCandidate{}, err
	}
	if len(conflicts) > 0 {
		return LaneCandidate{Conflicts: conflicts}, nil
	}
	sha, err := CommitTreeCandidate(ctx, top, tree, []string{runTip, laneTip}, msg, at)
	if err != nil {
		return LaneCandidate{}, err
	}
	return LaneCandidate{Commit: sha}, nil
}

// AttributeConflicts names, for each conflicting path, the tasks whose
// commits on the first-parent history of tip since base changed it: a
// lane-merge candidate of run is attributed to its lane's task, a run
// commit of run to its Gogol-Task. Other commits (the operator's, a
// leftover commit) are attributed to no task. Tasks are listed once per
// path, oldest change first.
func AttributeConflicts(ctx context.Context, top, base, tip, run string, paths []string) (map[string][]string, error) {
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	out := map[string][]string{}
	commits, err := FirstParents(ctx, top, tip, base)
	if err != nil {
		return nil, err
	}
	// FirstParents lists newest first.
	for i := len(commits) - 1; i >= 0; i-- {
		c := commits[i]
		tr, err := HeadTrailers(ctx, top, c)
		if err != nil {
			return nil, err
		}
		if tr[TrailerRun] != run {
			continue
		}
		var task string
		switch {
		case tr[TrailerKind] == KindLaneMerge:
			task = LaneTask(tr[TrailerLane])
		case tr[TrailerTask] != "":
			task = tr[TrailerTask]
		}
		if task == "" {
			continue
		}
		changed, err := runc(ctx, top, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--no-renames", c+"^1", c)
		if err != nil {
			return nil, err
		}
		for _, p := range strings.Split(changed, "\x00") {
			if want[p] && !contains(out[p], task) {
				out[p] = append(out[p], task)
			}
		}
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ObserveRun reads the state of the run's worktree at root.
func ObserveRun(ctx context.Context, root, branch string) (RunState, error) {
	var s RunState
	if out, err := runc(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err == nil {
		s.BranchTip = strings.TrimSpace(out)
	}
	if out, err := runc(ctx, root, "symbolic-ref", "-q", "HEAD"); err == nil {
		s.Branch = strings.TrimPrefix(strings.TrimSpace(out), "refs/heads/")
	}
	if out, err := runc(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		s.Head = strings.TrimSpace(out)
	}
	tracked, untracked, err := statusAll(ctx, root)
	if err != nil {
		return s, err
	}
	s.Changed = append(tracked, untracked...)
	return s, nil
}

// MoveRun moves the run's worktree at root from expected to candidate.
// Before: branch checked out and at expected, HEAD at
// expected, nothing changed, untracked files included; otherwise
// ErrNotMovable and nothing moved. Then one `git merge --ff-only
// --no-autostash` (FastForward, with its own from-check), which moves the
// branch, the index and the files together; the branch is never moved
// first, which would leave a merge that finds itself already up to date
// with the old files. After: branch and HEAD at candidate, nothing
// changed, the index's tree the candidate's; otherwise a *MoveError with
// what was seen.
func MoveRun(ctx context.Context, root, branch, expected, candidate, action string) error {
	before, err := ObserveRun(ctx, root, branch)
	if err != nil {
		return err
	}
	if !before.At(branch, expected) {
		why := fmt.Sprintf("%s is at %s, HEAD at %s, not %s", branch, short(before.BranchTip), short(before.Head), short(expected))
		if before.Branch != branch {
			why = fmt.Sprintf("the worktree has %q checked out, not %s", before.Branch, branch)
		} else if before.BranchTip == expected && before.Head == expected {
			why = "changed: " + list(before.Changed, 10)
		}
		return fmt.Errorf("%w: %s", ErrNotMovable, why)
	}
	ffErr := FastForward(ctx, root, branch, expected, candidate, action)
	if afterFastForward != nil {
		afterFastForward()
	}
	after, err := ObserveRun(ctx, root, branch)
	if err != nil {
		return &MoveError{State: after, Err: err.Error()}
	}
	if ffErr != nil || !after.At(branch, candidate) {
		e := &MoveError{State: after}
		if ffErr != nil {
			e.Err = ffErr.Error()
		}
		return e
	}
	want, err := TreeOf(ctx, root, candidate)
	if err != nil {
		return &MoveError{State: after, Err: err.Error()}
	}
	got, err := gitc(ctx, root, gitEnv(), "", "write-tree")
	if err != nil || got != want {
		return &MoveError{State: after, Err: fmt.Sprintf("the index's tree is %s, not the candidate's %s", short(got), short(want))}
	}
	return nil
}

// afterFastForward is called by tests between MoveRun's fast-forward and
// its after-check.
var afterFastForward func()

// LaneOffBranch says why the lane worktree at path is not on its own
// branch, "" when it is, or when it is not a worktree: another branch, or a
// detached HEAD, maybe with commits nothing else refers to. Such a lane is
// not removed: removing it could lose them.
func LaneOffBranch(ctx context.Context, dir, path, branch string) (string, error) {
	g, err := InspectLane(ctx, dir, path, branch)
	if err != nil || !g.Worktree {
		return "", err
	}
	switch {
	case g.WorktreeBranch == "":
		return fmt.Sprintf("its HEAD is detached at %s, not on its branch %s", shortSHA(g.WorktreeHead), branch), nil
	case g.WorktreeBranch != branch:
		return fmt.Sprintf("it has branch %s checked out, not its branch %s", g.WorktreeBranch, branch), nil
	case g.WorktreeHead != g.BranchTip:
		return fmt.Sprintf("its HEAD %s is not its branch's tip %s", shortSHA(g.WorktreeHead), shortSHA(g.BranchTip)), nil
	}
	return "", nil
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// LaneDirty lists the uncommitted paths of the lane worktree at path,
// nil when it is not a worktree of the repository of dir.
func LaneDirty(ctx context.Context, dir, path, branch string) ([]string, error) {
	g, err := InspectLane(ctx, dir, path, branch)
	if err != nil || !g.Worktree {
		return nil, err
	}
	return Dirty(ctx, path)
}

// RemoveLane removes the lane worktree at path, with force even with
// uncommitted changes, and deletes its branch when the run's branch
// contains its tip; otherwise the branch is kept. dir is a directory in
// the repository (the run's worktree).
func RemoveLane(ctx context.Context, dir, path, branch, runBranch string, force bool) (LaneRemoved, error) {
	var res LaneRemoved
	_, common, err := dirs(ctx, dir)
	if err != nil {
		return res, err
	}
	g, err := InspectLane(ctx, dir, path, branch)
	if err != nil {
		return res, err
	}
	if why, err := LaneOffBranch(ctx, dir, path, branch); err != nil {
		return res, err
	} else if why != "" {
		return res, fmt.Errorf("lane %s is not removed: %s", path, why)
	}
	if g.Worktree {
		args := []string{"--git-dir=" + common, "worktree", "remove"}
		if force {
			args = append(args, "--force")
		}
		if _, err := run(ctx, filepath.Dir(common), append(args, "--", path)...); err != nil {
			return res, err
		}
		res.Worktree = true
	}
	if g.BranchTip == "" {
		return res, nil
	}
	res.Tip = g.BranchTip
	in, err := isAncestorIn(ctx, common, g.BranchTip, "refs/heads/"+runBranch)
	switch {
	case err != nil:
		res.BranchKept = fmt.Sprintf("its integration could not be checked: %v", err)
	case !in:
		res.BranchKept = "the run's branch does not contain it"
	default:
		if err := DeleteBranch(ctx, common, branch, g.BranchTip); err != nil {
			res.BranchKept = "the branch moved while gogol checked it"
		} else {
			res.BranchDeleted = true
		}
	}
	return res, nil
}
