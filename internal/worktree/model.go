package worktree

import (
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
)

// The names, messages and records of package gitmodel, under the names
// this package has always given them.

const (
	BranchPrefix     = gitmodel.BranchPrefix
	LaneBranchPrefix = gitmodel.LaneBranchPrefix

	TrailerRun          = gitmodel.TrailerRun
	TrailerTask         = gitmodel.TrailerTask
	TrailerAttempt      = gitmodel.TrailerAttempt
	TrailerIteration    = gitmodel.TrailerIteration
	TrailerTree         = gitmodel.TrailerTree
	TrailerDecision     = gitmodel.TrailerDecision
	TrailerAcceptedTree = gitmodel.TrailerAcceptedTree
	TrailerKind         = gitmodel.TrailerKind
	TrailerLane         = gitmodel.TrailerLane

	KindLeftover  = gitmodel.KindLeftover
	KindLaneMerge = gitmodel.KindLaneMerge
	KindSquash    = gitmodel.KindSquash
	KindMerge     = gitmodel.KindMerge

	MinGitMajor = gitmodel.MinGitMajor
	MinGitMinor = gitmodel.MinGitMinor

	DestRemoteUnknown   = gitmodel.DestRemoteUnknown
	DestRemoteURLs      = gitmodel.DestRemoteURLs
	DestRemoteMirror    = gitmodel.DestRemoteMirror
	DestRemoteShadowed  = gitmodel.DestRemoteShadowed
	DestRemoteRewritten = gitmodel.DestRemoteRewritten
	DestRemoteSelf      = gitmodel.DestRemoteSelf

	PushCreated       = gitmodel.PushCreated
	PushAlreadyRemote = gitmodel.PushAlreadyRemote
)

var (
	ErrGitTooOld     = gitmodel.ErrGitTooOld
	ErrBranchMoved   = gitmodel.ErrBranchMoved
	ErrCommitMissing = gitmodel.ErrCommitMissing
	ErrNotMovable    = gitmodel.ErrNotMovable
)

type (
	CommitMessage    = gitmodel.CommitMessage
	RawChange        = gitmodel.RawChange
	SnapshotMessage  = gitmodel.SnapshotMessage
	Message          = gitmodel.Message
	LandMessage      = gitmodel.LandMessage
	LeftoverMessage  = gitmodel.LeftoverMessage
	LaneMergeMessage = gitmodel.LaneMergeMessage
	CandidateMessage = gitmodel.CandidateMessage
	CheckoutInfo     = gitmodel.CheckoutInfo
	Info             = gitmodel.WorktreeSource
	Prepared         = gitmodel.Prepared
	PublishError     = gitmodel.PublishError
	BranchState      = gitmodel.BranchState
	LockOwner        = gitmodel.LockOwner
	LaneGit          = gitmodel.LaneGit
	LaneCandidate    = gitmodel.LaneCandidate
	RunState         = gitmodel.RunState
	MoveError        = gitmodel.MoveError
	DestinationError = gitmodel.DestinationError
	Destination      = gitmodel.Destination
	ErrDirty         = gitmodel.ErrDirty
	Removed          = gitmodel.Removed
	Landing          = gitmodel.Landing
	RemoveOptions    = gitmodel.RemoveOptions
	LaneRemoved      = gitmodel.LaneRemoved
)

// Proofs a branch was deleted on (Removed.Proof).
const (
	ProofMerged  = gitmodel.ProofMerged
	ProofLanded  = gitmodel.ProofLanded
	ProofContent = gitmodel.ProofContent
)

func Branch(runID string) string                  { return gitmodel.Branch(runID) }
func LaneName(task string, generation int) string { return gitmodel.LaneName(task, generation) }
func LaneTask(name string) string                 { return gitmodel.LaneTask(name) }
func LaneBranch(run, task string, generation int) string {
	return gitmodel.LaneBranch(run, task, generation)
}
func LanePath(worktrees, run, task string, generation int) string {
	return gitmodel.LanePath(worktrees, run, task, generation)
}
func LandAction(runID, by string) string  { return gitmodel.LandAction(runID, by) }
func List(paths []string, max int) string { return gitmodel.List(paths, max) }
func IsLandCommit(trailers map[string]string, run string) bool {
	return gitmodel.IsLandCommit(trailers, run)
}
func Names(trailers map[string]string, run, task string, attempt int) bool {
	return gitmodel.Names(trailers, run, task, attempt)
}
func IsLeftoverFor(trailers map[string]string, run, lane string) bool {
	return gitmodel.IsLeftoverFor(trailers, run, lane)
}
func IsCandidateCommit(trailers map[string]string, run string) (kind string, ok bool) {
	return gitmodel.IsCandidateCommit(trailers, run)
}
func CandidateDate(finalAnchorAt, headCommitterDate time.Time) time.Time {
	return gitmodel.CandidateDate(finalAnchorAt, headCommitterDate)
}
func DestinationID(key string) string { return gitmodel.DestinationID(key) }

// list is List.
func list(paths []string, max int) string { return gitmodel.List(paths, max) }

// lockContent is what a lock file of owner holds.
func lockContent(o LockOwner) string {
	return fmt.Sprintf("gogol %s %s %s %d\n", o.Purpose, o.Run, o.Task, o.Attempt)
}

// KindVerifySnapshot is the Gogol-Kind trailer of a verify snapshot.
const KindVerifySnapshot = gitmodel.KindVerifySnapshot

// IsVerifySnapshot reports whether trailers are those of a verify snapshot
// of run.
func IsVerifySnapshot(trailers map[string]string, run string) bool {
	return gitmodel.IsVerifySnapshot(trailers, run)
}
