// Package gitrepo is the engine's Repository on this machine: it runs git
// (package worktree) and scans, copies and restores the files of working
// directories (package guard). Its records are those of packages gitmodel
// and snapshot, which the engine's ports name, so this package does not
// import the engine and the engine's own tests can use it.
package gitrepo

import (
	"context"
	"io"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Repository runs git and scans the file system. Its zero value is ready.
type Repository struct{}

// New returns the Repository that runs git and scans the file system.
func New() Repository { return Repository{} }

func (Repository) GitVersionAtLeast(ctx context.Context, major, minor int) error {
	return worktree.GitVersionAtLeast(ctx, major, minor)
}
func (Repository) PushGitVersion(ctx context.Context) error { return worktree.PushGitVersion(ctx) }
func (Repository) Checkout(ctx context.Context, dir string) (*gitmodel.CheckoutInfo, error) {
	return worktree.Checkout(ctx, dir)
}
func (Repository) Inspect(ctx context.Context, dir string) (*gitmodel.WorktreeSource, error) {
	return worktree.Inspect(ctx, dir)
}
func (Repository) TopLevel(ctx context.Context, dir string) (string, error) {
	return worktree.TopLevel(ctx, dir)
}
func (Repository) CommonDir(ctx context.Context, dir string) (string, error) {
	return worktree.CommonDir(ctx, dir)
}
func (Repository) CurrentBranch(ctx context.Context, dir string) (string, error) {
	return worktree.CurrentBranch(ctx, dir)
}
func (Repository) SameRepository(ctx context.Context, a, b string) (bool, error) {
	return worktree.SameRepository(ctx, a, b)
}
func (Repository) ValidBranch(ctx context.Context, dir, name string) error {
	return worktree.ValidBranch(ctx, dir, name)
}
func (Repository) Head(ctx context.Context, root, branch string) (string, error) {
	return worktree.Head(ctx, root, branch)
}
func (Repository) Verify(ctx context.Context, root, branch string) error {
	return worktree.Verify(ctx, root, branch)
}
func (Repository) Dirty(ctx context.Context, root string) ([]string, error) {
	return worktree.Dirty(ctx, root)
}
func (Repository) RevParse(ctx context.Context, dir, rev string) (string, error) {
	return worktree.RevParse(ctx, dir, rev)
}
func (Repository) Contains(ctx context.Context, dir, sha string) bool {
	return worktree.Contains(ctx, dir, sha)
}
func (Repository) IsAncestor(ctx context.Context, root, sha, ref string) (bool, error) {
	return worktree.IsAncestor(ctx, root, sha, ref)
}
func (Repository) CountCommits(ctx context.Context, dir, from, to string) (int, error) {
	return worktree.CountCommits(ctx, dir, from, to)
}
func (Repository) HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error) {
	return worktree.HeadTrailers(ctx, root, ref)
}
func (Repository) CommitterDate(ctx context.Context, dir, sha string) (time.Time, error) {
	return worktree.CommitterDate(ctx, dir, sha)
}
func (Repository) ChangedPaths(ctx context.Context, gitDir, a, b string) ([]string, error) {
	return worktree.ChangedPaths(ctx, gitDir, a, b)
}
func (Repository) FindCandidate(ctx context.Context, top, base, head, run string) (string, string, bool, error) {
	return worktree.FindCandidate(ctx, top, base, head, run)
}
func (Repository) MergeTree(ctx context.Context, top, head, source string) (string, []string, error) {
	return worktree.MergeTree(ctx, top, head, source)
}
func (Repository) Commit(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (string, bool, error) {
	return worktree.Commit(ctx, root, branch, msg, at)
}
func (Repository) CommitTreeCandidate(ctx context.Context, top, tree string, parents []string, msg gitmodel.CommitMessage, at time.Time) (string, error) {
	return worktree.CommitTreeCandidate(ctx, top, tree, parents, msg, at)
}
func (Repository) FastForward(ctx context.Context, top, branch, from, to, action string) error {
	return worktree.FastForward(ctx, top, branch, from, to, action)
}
func (Repository) PushDestination(ctx context.Context, dir, remote string) (gitmodel.Destination, error) {
	return worktree.PushDestination(ctx, dir, remote)
}
func (Repository) LsRemoteHead(ctx context.Context, dir string, d gitmodel.Destination, branch string) (string, bool, error) {
	return worktree.LsRemoteHead(ctx, dir, d, branch)
}
func (Repository) PushCreate(ctx context.Context, dir string, d gitmodel.Destination, sha, branch string) (string, error) {
	return worktree.PushCreate(ctx, dir, d, sha, branch)
}
func (Repository) Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error) {
	return guard.Scan(ctx, workDir, stateDir)
}
func (Repository) Excluder(workDir, stateDir string) func(string) bool {
	return guard.Excluder(workDir, stateDir)
}
func (Repository) VerifyDepSnapshot(root, want string) error {
	return guard.VerifyDepSnapshot(root, want)
}
func (Repository) LoadSnapshot(path string) (*snapshot.Snapshot, error) { return guard.LoadFile(path) }
func (Repository) SaveSnapshot(snap *snapshot.Snapshot, path string) error {
	return guard.SaveFile(snap, path)
}
func (Repository) ObserveRun(ctx context.Context, root, branch string) (gitmodel.RunState, error) {
	return worktree.ObserveRun(ctx, root, branch)
}
func (Repository) Parents(ctx context.Context, dir, sha string) ([]string, error) {
	return worktree.Parents(ctx, dir, sha)
}
func (Repository) TreeOf(ctx context.Context, dir, sha string) (string, error) {
	return worktree.TreeOf(ctx, dir, sha)
}
func (Repository) MoveRun(ctx context.Context, root, branch, expected, candidate, action string) error {
	return worktree.MoveRun(ctx, root, branch, expected, candidate, action)
}
func (Repository) CommitLeftover(ctx context.Context, root, branch string, msg gitmodel.LeftoverMessage, at time.Time) (string, bool, error) {
	return worktree.CommitLeftover(ctx, root, branch, msg, at)
}
func (Repository) CreateLane(ctx context.Context, top, path, branch, base string) error {
	return worktree.CreateLane(ctx, top, path, branch, base)
}
func (Repository) AddLaneWorktree(ctx context.Context, top, path, branch string) error {
	return worktree.AddLaneWorktree(ctx, top, path, branch)
}
func (Repository) InspectLane(ctx context.Context, top, path, branch string) (gitmodel.LaneGit, error) {
	return worktree.InspectLane(ctx, top, path, branch)
}
func (Repository) AddDetached(ctx context.Context, top, path, sha string) error {
	return worktree.AddDetached(ctx, top, path, sha)
}
func (Repository) CheckoutClean(ctx context.Context, path, sha string) error {
	return worktree.CheckoutClean(ctx, path, sha)
}
func (Repository) RemoveDetached(ctx context.Context, top, path string) error {
	return worktree.RemoveDetached(ctx, top, path)
}
func (Repository) MakeLaneCandidate(ctx context.Context, top, runTip, laneBase, laneTip string, msg gitmodel.LaneMergeMessage, at time.Time) (gitmodel.LaneCandidate, error) {
	return worktree.MakeLaneCandidate(ctx, top, runTip, laneBase, laneTip, msg, at)
}
func (Repository) AttributeConflicts(ctx context.Context, top, base, tip, run string, paths []string) (map[string][]string, error) {
	return worktree.AttributeConflicts(ctx, top, base, tip, run, paths)
}
func (Repository) Prefix(ctx context.Context, dir string) (string, error) {
	return worktree.Prefix(ctx, dir)
}
func (Repository) TreeDiff(ctx context.Context, dir, commit, prefix string, snap *snapshot.Snapshot, skip func(string) bool) ([]string, error) {
	return worktree.TreeDiff(ctx, dir, commit, prefix, snap, skip)
}
func (Repository) ReadBranch(ctx context.Context, root, branch string) (gitmodel.BranchState, error) {
	return worktree.ReadBranch(ctx, root, branch)
}
func (Repository) RefFormat(ctx context.Context, root string) (string, error) {
	return worktree.RefFormat(ctx, root)
}
func (Repository) HeldLocks(ctx context.Context, root, branch string) ([]string, error) {
	return worktree.HeldLocks(ctx, root, branch)
}
func (Repository) IndexMatches(ctx context.Context, root, head string) (bool, error) {
	return worktree.IndexMatches(ctx, root, head)
}
func (Repository) Prepare(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (gitmodel.Prepared, error) {
	return worktree.Prepare(ctx, root, branch, msg, at)
}
func (Repository) Publish(ctx context.Context, root, branch string, p gitmodel.Prepared, reflog string) error {
	return worktree.Publish(ctx, root, branch, p, reflog)
}
func (Repository) ResetIndex(ctx context.Context, root, head, run string) error {
	return worktree.ResetIndex(ctx, root, head, run)
}
func (Repository) LockGit(ctx context.Context, root, branch string, owner gitmodel.LockOwner, hook func(point string)) (gitmodel.Locks, error) {
	l, err := worktree.LockGit(ctx, root, branch, owner, hook)
	if err != nil {
		// Never a nil *GitLocks in a non-nil interface.
		return nil, err
	}
	return l, nil
}
func (Repository) StaleLocks(ctx context.Context, root, branch, run string) ([]string, []string, error) {
	return worktree.StaleLocks(ctx, root, branch, run)
}
func (Repository) CheckWorkTree(ctx context.Context, workDir string) error {
	return guard.CheckWorkTree(ctx, workDir)
}
func (Repository) ScanAgainst(ctx context.Context, workDir, stateDir string, ref *snapshot.Snapshot) (*snapshot.Snapshot, error) {
	return guard.ScanAgainst(ctx, workDir, stateDir, ref)
}
func (Repository) Take(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) error {
	return guard.Take(ctx, workDir, stateDir, dir, rules)
}
func (Repository) TakeAll(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) error {
	return guard.TakeAll(ctx, workDir, stateDir, dir, rules)
}
func (Repository) Compare(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) ([]snapshot.Violation, error) {
	return guard.Compare(ctx, workDir, stateDir, dir, rules)
}
func (Repository) LoadSnapshotDir(dir string) (*snapshot.Snapshot, error) { return guard.Load(dir) }
func (Repository) CopyFiles(workDir, dir string, snap *snapshot.Snapshot, paths []string) error {
	return guard.CopyFiles(workDir, dir, snap, paths)
}
func (Repository) VerifyCopy(dir, p string, e snapshot.Entry) error {
	return guard.VerifyCopy(dir, p, e)
}
func (Repository) WriteDiff(ctx context.Context, dir, beforeDir, afterDir string, before, after *snapshot.Snapshot, changes []snapshot.Change, w io.Writer) error {
	return guard.WriteDiff(ctx, dir, beforeDir, afterDir, before, after, changes, w)
}
func (Repository) Revert(ctx context.Context, workDir, stateDir string, snap *snapshot.Snapshot, source func(p string) string) ([]snapshot.Violation, error) {
	return guard.Revert(ctx, workDir, stateDir, snap, source)
}
func (Repository) RevertPaths(workDir string, snap *snapshot.Snapshot, paths []string, source func(p string) string, accept func(p string) []snapshot.State,
	after func(done int), token string, staged func(p string)) ([]string, string, error) {
	return guard.RevertPaths(workDir, snap, paths, source, accept, after, token, staged)
}
func (Repository) RemoveEmptiedDirs(workDir string, base *snapshot.Snapshot, removed []string) ([]string, []error) {
	return guard.RemoveEmptiedDirs(workDir, base, removed)
}
func (Repository) RemoveRestoreTemps(workDir string, paths []string, token string) ([]string, error) {
	return guard.RemoveRestoreTemps(workDir, paths, token)
}
func (Repository) LinkedParent(workDir, p string) (string, error) {
	return guard.LinkedParent(workDir, p)
}

// CreateWorktree adds a run's worktree on a new branch.
func (Repository) CreateWorktree(ctx context.Context, top, path, branch, commit string) error {
	return worktree.Create(ctx, top, path, branch, commit)
}

// What removing a run's worktree asks of git: the state of its lanes, their
// removal and the worktree's, with the proof its branch is deleted on.
func (Repository) LaneOffBranch(ctx context.Context, dir, path, branch string) (string, error) {
	return worktree.LaneOffBranch(ctx, dir, path, branch)
}
func (Repository) LaneDirty(ctx context.Context, dir, path, branch string) ([]string, error) {
	return worktree.LaneDirty(ctx, dir, path, branch)
}
func (Repository) RemoveLane(ctx context.Context, dir, path, branch, runBranch string, force bool) (gitmodel.LaneRemoved, error) {
	return worktree.RemoveLane(ctx, dir, path, branch, runBranch, force)
}
func (Repository) RemoveWorktree(ctx context.Context, root, branch string, o gitmodel.RemoveOptions) (gitmodel.Removed, error) {
	return worktree.RemoveWith(ctx, root, branch, o)
}

// TreeFiles and ReadBlobs read a commit's files from git's objects: what
// a cassette's export rebuilds an attempt's tree from.
func (Repository) TreeFiles(ctx context.Context, dir, commit, prefix string) (map[string]gitmodel.TreeFile, error) {
	return worktree.TreeFiles(ctx, dir, commit, prefix)
}
func (Repository) ReadBlobs(ctx context.Context, dir string, ids []string, fn func(id string, data []byte) error) error {
	return worktree.ReadBlobs(ctx, dir, ids, fn)
}
