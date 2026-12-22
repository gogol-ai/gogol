package gitmodel

import "fmt"

// ErrDirty is returned by Remove when the worktree has uncommitted changes.
type ErrDirty struct{ Paths []string }

func (e *ErrDirty) Error() string {
	return fmt.Sprintf("the worktree has uncommitted changes (%s)", List(e.Paths, 10))
}

// Proofs a branch was deleted on (Removed.Proof).
const (
	ProofMerged  = "merged"  // git branch -d accepted it
	ProofLanded  = "landed"  // a land record names its tip, still in the landed branch
	ProofContent = "content" // every path it changed has its content in the target
)

// Removed says what Remove did with the branch.
type Removed struct {
	BranchDeleted bool
	// Proof is why the branch was deleted (ProofMerged, ProofLanded or
	// ProofContent); "" when it was kept.
	Proof string
	// BranchKept is why the branch was kept; empty if it was deleted.
	BranchKept string
	// Target and TargetCommit are the branch (or "HEAD" when detached) and
	// commit the integration proofs were judged against; Tip the branch's
	// tip when it was read.
	Target, TargetCommit, Tip string
	// Landed is the land record that proved the integration, if it did.
	Landed *Landing
	// Compared is the number of paths the branch changed since its base;
	// Differing (at most 10) and DifferingCount those that differ in the
	// target.
	Compared       int
	Differing      []string
	DifferingCount int
	// Moved: the branch moved between the proof and the deletion.
	Moved bool
}

// Landing is a run's land record as Remove needs it: the commit landed,
// the branch it was landed into, the mode ("ff", "squash" or "merge"; ""
// in records of older binaries, read as "ff") and, for a squash or merge,
// the source the candidate merged.
type Landing struct {
	Commit string
	Branch string
	Mode   string
	Source string
}

// Proves reports whether the landing record names tip: a fast-forward that
// landed tip itself, or a squash whose source was tip.
func (l *Landing) Proves(tip string) bool {
	switch l.Mode {
	case "", "ff":
		return l.Commit == tip
	case KindSquash:
		return l.Source == tip
	}
	return false
}

// RemoveOptions are what Remove needs beyond the worktree.
type RemoveOptions struct {
	// Force removes a worktree with uncommitted changes, which are lost.
	Force bool
	// Landed is the run's land record, nil if it was not landed.
	Landed *Landing
	// BaseCommit is the commit the branch was made from; without it there is
	// no content proof.
	BaseCommit string
	// From is the directory the operator runs in: the current branch of its
	// checkout is the target of the proofs when it is a checkout of the same
	// repository, not the worktree itself and not on a gogol/ branch; else
	// the main checkout's HEAD is.
	From string
}

// LaneRemoved says what RemoveLane did with a lane.
type LaneRemoved struct {
	// Worktree: the lane's worktree was removed.
	Worktree bool
	// BranchDeleted: the lane's branch was deleted, its tip being in the
	// run's branch; BranchKept is why it was kept, "" when it was deleted
	// or did not exist; Tip is its tip.
	BranchDeleted bool
	BranchKept    string
	Tip           string
}
