package engine

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// A run's worktree is made before the run is created, because the run is
// stored with it, and by the command that starts the run, which has no
// engine yet for a replay. These functions are that part of starting a run;
// like RollbackEligibility they take the repository from their caller.

// WorktreeRepository is what making and discarding a run's worktree asks
// of git.
type WorktreeRepository interface {
	// CreateWorktree adds a worktree at path on the new branch, checked
	// out from commit, in the repository whose top level is top.
	CreateWorktree(ctx context.Context, top, path, branch, commit string) error
	RemoveWorktree(ctx context.Context, root, branch string, o gitmodel.RemoveOptions) (gitmodel.Removed, error)
	RevParse(ctx context.Context, dir, rev string) (string, error)
}

// WorktreeRunReader tells whether a run exists.
type WorktreeRunReader interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
}

// NewRunWorktree names the worktree of a run that is to be created from
// commit base: its directory in the state directory and its branch follow
// from the run's id.
func NewRunWorktree(stateDir, runID, base string) *runmodel.Worktree {
	return &runmodel.Worktree{Root: filepath.Join(stateDir, "worktrees", runID), Branch: gitmodel.Branch(runID), BaseCommit: base}
}

// ErrRunBranchExists is matched by the error of CreateRunWorktree when the
// run's branch is there: a run of that id, or a command given the same id
// that was first.
var ErrRunBranchExists = errors.New("the run's branch exists")

// branchExists keeps git's message and matches ErrRunBranchExists.
type branchExists struct{ err error }

func (b branchExists) Error() string        { return b.err.Error() }
func (b branchExists) Unwrap() error        { return b.err }
func (b branchExists) Is(target error) bool { return target == ErrRunBranchExists }

// RunBranchExists reports whether the branch of run runID exists in the
// repository of dir.
func RunBranchExists(ctx context.Context, repo WorktreeRepository, dir, runID string) bool {
	_, err := repo.RevParse(ctx, dir, "refs/heads/"+gitmodel.Branch(runID))
	return err == nil
}

// CreateRunWorktree makes wt in the repository whose top level is top. A
// failure that leaves the run's branch there matches ErrRunBranchExists,
// whoever made it.
func CreateRunWorktree(ctx context.Context, repo WorktreeRepository, top string, wt *runmodel.Worktree) error {
	err := repo.CreateWorktree(ctx, top, wt.Root, wt.Branch, wt.BaseCommit)
	if err == nil {
		return nil
	}
	if _, rerr := repo.RevParse(ctx, top, "refs/heads/"+wt.Branch); rerr == nil {
		return branchExists{err}
	}
	return err
}

// DiscardRunWorktree removes the worktree made for run runID when the run
// was never created: nothing refers to it any more. The worktree of a run
// the store holds is left alone (discarded false). It is not stopped by
// ctx: a cancelled start still cleans up.
func DiscardRunWorktree(ctx context.Context, repo WorktreeRepository, s WorktreeRunReader, runID string, wt runmodel.Worktree) (discarded bool, res gitmodel.Removed, err error) {
	ctx = context.WithoutCancel(ctx)
	if _, gerr := s.GetRun(ctx, runID); !errors.Is(gerr, runmodel.ErrNotFound) {
		return false, res, nil
	}
	res, err = repo.RemoveWorktree(ctx, wt.Root, wt.Branch, gitmodel.RemoveOptions{Force: true})
	return true, res, err
}
