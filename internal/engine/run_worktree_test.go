package engine_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// wtRepo is a repository of run worktrees without git.
type wtRepo struct {
	createErr error
	branches  map[string]bool // refs that resolve
	removed   []string
	removeOpt gitmodel.RemoveOptions
}

func (r *wtRepo) CreateWorktree(context.Context, string, string, string, string) error {
	return r.createErr
}
func (r *wtRepo) RemoveWorktree(_ context.Context, root, _ string, o gitmodel.RemoveOptions) (gitmodel.Removed, error) {
	r.removed, r.removeOpt = append(r.removed, root), o
	return gitmodel.Removed{BranchDeleted: true}, nil
}
func (r *wtRepo) RevParse(_ context.Context, _, rev string) (string, error) {
	if r.branches[rev] {
		return "abc", nil
	}
	return "", errors.New("unknown revision")
}

type runsOf map[string]bool

func (r runsOf) GetRun(_ context.Context, id string) (runmodel.RunRecord, error) {
	if r[id] {
		return runmodel.RunRecord{ID: id}, nil
	}
	return runmodel.RunRecord{}, runmodel.ErrNotFound
}

func TestNewRunWorktreeFollowsFromTheRunID(t *testing.T) {
	wt := engine.NewRunWorktree("/state", "r1", "base")
	if wt.Root != filepath.Join("/state", "worktrees", "r1") || wt.Branch != gitmodel.Branch("r1") || wt.BaseCommit != "base" {
		t.Fatalf("worktree = %+v", wt)
	}
}

func TestCreateRunWorktreeTellsATakenBranch(t *testing.T) {
	ctx := context.Background()
	wt := engine.NewRunWorktree("/state", "r1", "base")
	gitErr := errors.New("fatal: a branch named 'gogol/r1' already exists")

	repo := &wtRepo{createErr: gitErr, branches: map[string]bool{"refs/heads/" + wt.Branch: true}}
	err := engine.CreateRunWorktree(ctx, repo, "/top", wt)
	if !errors.Is(err, engine.ErrRunBranchExists) || err.Error() != gitErr.Error() {
		t.Fatalf("err = %v, want git's message matching ErrRunBranchExists", err)
	}
	if !engine.RunBranchExists(ctx, repo, "/top", "r1") {
		t.Fatal("the run's branch is reported missing")
	}

	repo = &wtRepo{createErr: gitErr}
	if err := engine.CreateRunWorktree(ctx, repo, "/top", wt); err == nil || errors.Is(err, engine.ErrRunBranchExists) {
		t.Fatalf("err = %v, want another failure", err)
	}
	if err := engine.CreateRunWorktree(ctx, &wtRepo{}, "/top", wt); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardRunWorktreeOnlyOfARunNeverCreated(t *testing.T) {
	wt := *engine.NewRunWorktree("/state", "r1", "base")
	repo := &wtRepo{}
	discarded, _, err := engine.DiscardRunWorktree(context.Background(), repo, runsOf{"r1": true}, "r1", wt)
	if err != nil || discarded || len(repo.removed) != 0 {
		t.Fatalf("a created run's worktree: discarded %v, removed %q, err %v", discarded, repo.removed, err)
	}

	// Cancelled, as after an interrupted start: it still cleans up.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	discarded, res, err := engine.DiscardRunWorktree(ctx, repo, runsOf{}, "r1", wt)
	if err != nil || !discarded || !res.BranchDeleted {
		t.Fatalf("discarded %v, result %+v, err %v", discarded, res, err)
	}
	if len(repo.removed) != 1 || repo.removed[0] != wt.Root || !repo.removeOpt.Force {
		t.Fatalf("removed %q with %+v", repo.removed, repo.removeOpt)
	}
}
