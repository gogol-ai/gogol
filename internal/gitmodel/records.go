package gitmodel

import (
	"errors"
	"fmt"
)

// ErrGitTooOld is returned by GitVersionAtLeast for an older git.
var ErrGitTooOld = errors.New("git is too old")

// CheckoutInfo is the state of a checkout an operator lands into.
type CheckoutInfo struct {
	Top       string // top level of the work tree
	GitDir    string // the work tree's own git directory
	CommonDir string // the repository's common git directory
	// Branch is the short name of the checked-out branch; "" when HEAD is
	// detached.
	Branch string
	Head   string // the commit HEAD names
	// Tracked are paths with uncommitted changes to tracked files, staged or
	// not; Untracked the untracked, not ignored files (every file, not
	// collapsed to directories).
	Tracked   []string
	Untracked []string
	// InProgress names an operation stopped in the checkout: "merge",
	// "cherry-pick", "revert" or "rebase"; "" when none.
	InProgress string
	// VerifySignatures: merge.verifySignatures is true in the checkout.
	VerifySignatures bool
}

// Prepared is a run commit made but not yet on its branch: the
// branch's head Prepare read (Parent, O), the commit holding the
// worktree's tree (Commit, P; equal to Parent when Unchanged) and that
// tree.
type Prepared struct {
	Parent    string
	Commit    string
	Tree      string
	Unchanged bool
}

// PublishError says why Publish did not move the branch, with what it
// found: Reason is ErrBranchMoved or ErrCommitMissing.
type PublishError struct {
	Reason error
	Branch string
	HEAD   string // what the worktree's HEAD names: a branch, "detached" or ""
	Parent string // O
	Commit string // P
	Head   string // the branch's head, "" when the branch is missing
}

func (e *PublishError) Error() string {
	switch {
	case e.Reason == ErrCommitMissing:
		return fmt.Sprintf("%s: commit %s on branch %s (expected parent %s) is missing", e.Reason, e.Commit, e.Branch, e.Parent)
	case e.Head == "":
		return fmt.Sprintf("%s: branch %s is missing (expected parent %s, commit %s)", e.Reason, e.Branch, e.Parent, e.Commit)
	case e.HEAD != e.Branch:
		return fmt.Sprintf("%s: the worktree's HEAD names %s, not branch %s (expected parent %s, commit %s, head %s)", e.Reason, e.HEAD, e.Branch, e.Parent, e.Commit, e.Head)
	}
	return fmt.Sprintf("%s: branch %s is at %s, neither the expected parent %s nor commit %s", e.Reason, e.Branch, e.Head, e.Parent, e.Commit)
}

func (e *PublishError) Unwrap() error { return e.Reason }

// BranchState is a branch's head and what HEAD names, as git confirms
// them: HEAD is a branch name, or "detached".
type BranchState struct {
	Head string
	HEAD string
}

// LockOwner is what a lock file gogol writes says about who holds it.
type LockOwner struct {
	Purpose string // "checkpoint" or "rollback"
	Run     string
	Task    string
	Attempt int
}

// LaneGit is what exists in git of a lane: the tip of its branch ("" when
// the branch does not exist) and whether a worktree is registered at its
// path, with the branch it has checked out ("" when detached).
type LaneGit struct {
	BranchTip      string
	Worktree       bool
	WorktreeBranch string
	WorktreeHead   string
}

// LaneCandidate is a lane's merge candidate, or why there is none.
type LaneCandidate struct {
	// Commit is the candidate: a new commit with parents run tip and lane
	// tip, or the lane tip itself in the fast case. "" with Conflicts.
	Commit string
	// Fast is set when the run's tip is the lane's base: no merge commit.
	Fast bool
	// Conflicts are the conflicting paths, in git's order.
	Conflicts []string
}

// ErrNotMovable is returned by MoveRun when the run's worktree is not in
// the state a move starts from: nothing was moved.
var ErrNotMovable = errors.New("the run's worktree cannot be moved")

// RunState is what the run's worktree shows: its branch's tip, HEAD, the
// branch HEAD has checked out ("" when detached) and every changed path,
// tracked or untracked.
type RunState struct {
	Branch    string
	BranchTip string
	Head      string
	Changed   []string
}

// At reports whether the state is branch checked out at sha with no
// changed path.
func (s RunState) At(branch, sha string) bool {
	return s.Branch == branch && s.BranchTip == sha && s.Head == sha && len(s.Changed) == 0
}

// MoveError is a move that did not end at the candidate: what the run's
// worktree showed afterwards.
type MoveError struct {
	State RunState
	Err   string
}

func (e *MoveError) Error() string {
	msg := fmt.Sprintf("the move did not end at the candidate: %s is at %s, HEAD at %s", e.State.Branch, short(e.State.BranchTip), short(e.State.Head))
	if len(e.State.Changed) > 0 {
		msg += ", changed: " + list(e.State.Changed, 10)
	}
	if e.Err != "" {
		msg += " (" + e.Err + ")"
	}
	return msg
}

// MinGitMajor and MinGitMinor are the git version the gated modes need:
// `git merge-tree --write-tree` appeared in git 2.38.
const (
	MinGitMajor = 2
	MinGitMinor = 38
)

var (
	// ErrBranchMoved: the branch is missing, the worktree's HEAD does not
	// name it, or its head is neither the expected parent nor the commit.
	ErrBranchMoved = errors.New("branch_moved")
	// ErrCommitMissing: the prepared commit's object is gone.
	ErrCommitMissing = errors.New("commit_missing")
)

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// TreeFile is one file of a commit's tree: its git mode ("100644",
// "100755", "120000", or another such as "160000" for a submodule) and its
// blob id.
type TreeFile struct {
	Mode string
	Blob string
}

// WorktreeSource is what a directory of a repository says about a new worktree made
// from it.
type WorktreeSource struct {
	Top        string   // top level of the work tree
	Prefix     string   // the directory's path inside it, slash-separated, "" at the top
	Head       string   // the commit HEAD names (full hash)
	Tracked    []string // paths with uncommitted changes to tracked files, staged or not
	Untracked  []string // untracked paths that are not ignored
	Submodules bool     // the repository has a .gitmodules file
}
