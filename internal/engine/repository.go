package engine

import (
	"context"
	"io"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Repository is everything the engine does to git and to working trees:
// landings, pushes, lanes, anchors, drift, checkpoints, rollbacks, reviews
// and the guard.
// The engine reaches git for them only through it: the one its maker gave
// New (package adapters/gitrepo runs git). Only the Engine holds it whole, to build its parts: each
// part, and each function that reads git for the CLI, declares the
// methods it calls. The six parts below describe the port.
type Repository interface {
	RepoReader
	RepoWriter
	Remote
	TreeScanner
	LaneRepo
	Snapshots
}

// RepoReader reads a repository: its checkouts, refs, commits and trees.
// MergeTree writes objects but no ref.
type RepoReader interface {
	// GitVersionAtLeast fails unless git is at least major.minor;
	// PushGitVersion unless it is new enough to push.
	GitVersionAtLeast(ctx context.Context, major, minor int) error
	PushGitVersion(ctx context.Context) error
	Checkout(ctx context.Context, dir string) (*gitmodel.CheckoutInfo, error)
	TopLevel(ctx context.Context, dir string) (string, error)
	CommonDir(ctx context.Context, dir string) (string, error)
	CurrentBranch(ctx context.Context, dir string) (string, error)
	SameRepository(ctx context.Context, a, b string) (bool, error)
	ValidBranch(ctx context.Context, dir, name string) error
	Head(ctx context.Context, root, branch string) (string, error)
	Verify(ctx context.Context, root, branch string) error
	Dirty(ctx context.Context, root string) ([]string, error)
	RevParse(ctx context.Context, dir, rev string) (string, error)
	Contains(ctx context.Context, dir, sha string) bool
	IsAncestor(ctx context.Context, root, sha, ref string) (bool, error)
	CountCommits(ctx context.Context, dir, from, to string) (int, error)
	HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error)
	CommitterDate(ctx context.Context, dir, sha string) (time.Time, error)
	ChangedPaths(ctx context.Context, gitDir, a, b string) ([]string, error)
	FindCandidate(ctx context.Context, top, base, head, run string) (sha, kind string, ok bool, err error)
	MergeTree(ctx context.Context, top, head, source string) (tree string, conflicts []string, err error)
	// ObserveRun reads the run's branch in its worktree root, for the
	// lanes; Parents and TreeOf read a commit.
	ObserveRun(ctx context.Context, root, branch string) (gitmodel.RunState, error)
	Parents(ctx context.Context, dir, sha string) ([]string, error)
	TreeOf(ctx context.Context, dir, sha string) (string, error)
	// Prefix is dir's path below the top of its work tree; TreeDiff the
	// paths where commit's tree under prefix differs from snap.
	Prefix(ctx context.Context, dir string) (string, error)
	TreeDiff(ctx context.Context, dir, commit, prefix string, snap *snapshot.Snapshot, skip func(string) bool) ([]string, error)
	// ReadBranch, RefFormat, HeldLocks and IndexMatches read what a
	// checkpoint and an interrupted rollback check before they change
	// anything.
	ReadBranch(ctx context.Context, root, branch string) (gitmodel.BranchState, error)
	RefFormat(ctx context.Context, root string) (string, error)
	HeldLocks(ctx context.Context, root, branch string) ([]string, error)
	IndexMatches(ctx context.Context, root, head string) (bool, error)
}

// RepoWriter makes commits and moves a branch.
type RepoWriter interface {
	// Commit commits the work tree of root on branch; made is false when
	// there was nothing to commit.
	Commit(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (sha string, made bool, err error)
	// CommitTreeCandidate makes a commit of tree with parents and no ref.
	CommitTreeCandidate(ctx context.Context, top, tree string, parents []string, msg gitmodel.CommitMessage, at time.Time) (string, error)
	// FastForward moves branch of the checkout top from one commit to
	// another, recording action in the reflog.
	FastForward(ctx context.Context, top, branch, from, to, action string) error
	// MoveRun moves the run's branch from expected to candidate (a lane's
	// merge), recording action in the reflog.
	MoveRun(ctx context.Context, root, branch, expected, candidate, action string) error
	// CommitLeftover commits what a lane's attempt left in its worktree.
	CommitLeftover(ctx context.Context, root, branch string, msg gitmodel.LeftoverMessage, at time.Time) (sha string, made bool, err error)
	// Prepare makes a run commit without moving the branch; Publish moves
	// the branch to it.
	Prepare(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (gitmodel.Prepared, error)
	Publish(ctx context.Context, root, branch string, p gitmodel.Prepared, reflog string) error
	// ResetIndex resets the index of root to head; LockGit takes git's
	// locks of root and branch; StaleLocks removes the run's own locks
	// left by a crash and names the others.
	ResetIndex(ctx context.Context, root, head, run string) error
	LockGit(ctx context.Context, root, branch string, owner gitmodel.LockOwner, hook func(point string)) (gitmodel.Locks, error)
	StaleLocks(ctx context.Context, root, branch, run string) (removed, foreign []string, err error)
}

// Remote is the destination of a push.
type Remote interface {
	PushDestination(ctx context.Context, dir, remote string) (gitmodel.Destination, error)
	LsRemoteHead(ctx context.Context, dir string, d gitmodel.Destination, branch string) (sha string, exists bool, err error)
	// PushCreate pushes sha to a new branch of d.
	PushCreate(ctx context.Context, dir string, d gitmodel.Destination, sha, branch string) (string, error)
}

// TreeScanner hashes a working directory as an evidence anchor does,
// checks a group's dependency snapshot, and reads and writes snapshot
// files.
type TreeScanner interface {
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	// Excluder reports the paths a scan of workDir leaves out whatever git
	// lists: .git and the state directory.
	Excluder(workDir, stateDir string) func(string) bool
	// VerifyDepSnapshot fails unless the dependency snapshot at root is
	// intact and of tree want.
	VerifyDepSnapshot(root, want string) error
	// LoadSnapshot reads a snapshot file (guard.LoadFile);
	// snapshot.ErrNoSnapshot if there is none. SaveSnapshot writes snap to
	// path atomically (guard.SaveFile): a file that exists is complete.
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
	SaveSnapshot(snap *snapshot.Snapshot, path string) error
}

// LaneRepo makes and inspects the worktrees of lanes and the merge
// candidates of their branches.
type LaneRepo interface {
	CreateLane(ctx context.Context, top, path, branch, base string) error
	AddLaneWorktree(ctx context.Context, top, path, branch string) error
	InspectLane(ctx context.Context, top, path, branch string) (gitmodel.LaneGit, error)
	// AddDetached adds a worktree at path with sha checked out, detached;
	// CheckoutClean resets it to sha; RemoveDetached removes it.
	AddDetached(ctx context.Context, top, path, sha string) error
	CheckoutClean(ctx context.Context, path, sha string) error
	RemoveDetached(ctx context.Context, top, path string) error
	MakeLaneCandidate(ctx context.Context, top, runTip, laneBase, laneTip string, msg gitmodel.LaneMergeMessage, at time.Time) (gitmodel.LaneCandidate, error)
	AttributeConflicts(ctx context.Context, top, base, tip, run string, paths []string) (map[string][]string, error)
}

// Snapshots keeps the guard's snapshots of a working directory and the
// copies of its files, and puts a directory back from them: what the
// guard, a rollback and a review do to files (package guard).
type Snapshots interface {
	CheckWorkTree(ctx context.Context, workDir string) error
	ScanAgainst(ctx context.Context, workDir, stateDir string, ref *snapshot.Snapshot) (*snapshot.Snapshot, error)
	// Take keeps the snapshot of workDir in dir with copies of the files
	// rules protect; TakeAll with copies of every file.
	Take(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) error
	TakeAll(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) error
	Compare(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) ([]snapshot.Violation, error)
	// LoadSnapshotDir reads the snapshot kept in dir (guard.Load).
	LoadSnapshotDir(dir string) (*snapshot.Snapshot, error)
	CopyFiles(workDir, dir string, snap *snapshot.Snapshot, paths []string) error
	VerifyCopy(dir, p string, e snapshot.Entry) error
	WriteDiff(ctx context.Context, dir, beforeDir, afterDir string, before, after *snapshot.Snapshot, changes []snapshot.Change, w io.Writer) error
	Revert(ctx context.Context, workDir, stateDir string, snap *snapshot.Snapshot, source func(p string) string) ([]snapshot.Violation, error)
	RevertPaths(workDir string, snap *snapshot.Snapshot, paths []string, source func(p string) string, accept func(p string) []snapshot.State,
		after func(done int), token string, staged func(p string)) (restored []string, stopped string, err error)
	RemoveEmptiedDirs(workDir string, base *snapshot.Snapshot, removed []string) ([]string, []error)
	RemoveRestoreTemps(workDir string, paths []string, token string) ([]string, error)
	LinkedParent(workDir, p string) (string, error)
}
