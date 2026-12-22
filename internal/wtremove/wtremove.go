//go:build unix

// Package wtremove removes a run's worktree (gogol worktree remove): under
// the run's lock, its lanes first and then the worktree itself, deleting a
// branch only on proof that its work is integrated. It decides what may be
// removed and in which order; git and the run's records are reached through
// the interfaces it declares, and what happened is returned for the command
// to print.
package wtremove

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Store is what the removal reads of a run.
type Store interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	Lanes(ctx context.Context, runID string) ([]runmodel.LaneRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
}

// Repo is what the removal asks of git.
type Repo interface {
	// LaneOffBranch says why the lane at path is not on its branch at its
	// tip, "" when it is.
	LaneOffBranch(ctx context.Context, dir, path, branch string) (string, error)
	// LaneDirty and Dirty list the paths with uncommitted changes.
	LaneDirty(ctx context.Context, dir, path, branch string) ([]string, error)
	Dirty(ctx context.Context, root string) ([]string, error)
	// RemoveLane removes a lane's worktree and deletes its branch when
	// the run's branch contains its tip.
	RemoveLane(ctx context.Context, dir, path, branch, runBranch string, force bool) (gitmodel.LaneRemoved, error)
	// RemoveDetached removes a detached scratch worktree, if it is there.
	RemoveDetached(ctx context.Context, top, path string) error
	// RemoveWorktree removes the run's worktree and deletes its branch on
	// proven integration; a worktree with uncommitted changes is refused
	// with *gitmodel.ErrDirty unless forced.
	RemoveWorktree(ctx context.Context, root, branch string, o gitmodel.RemoveOptions) (gitmodel.Removed, error)
}

// Request names the run and how its worktree is removed.
type Request struct {
	StateDir string
	RunID    string
	// Force removes worktrees with uncommitted changes, which are lost.
	Force bool
	// From is the directory the operator runs in: the current branch of
	// its checkout is what a branch's integration is judged against.
	From string
}

// LaneResult is what happened to one lane.
type LaneResult struct {
	Lane    runmodel.LaneRecord
	Removed gitmodel.LaneRemoved
}

// Result is what was removed. With an error it holds what was removed
// before it.
type Result struct {
	Run   runmodel.RunRecord
	Lanes []LaneResult
	// Removed: the run's worktree was removed; Branch says what became of
	// its branch.
	Removed bool
	Branch  gitmodel.Removed
}

// ErrNoWorktree: the run has no worktree.
var ErrNoWorktree = errors.New("the run has no worktree")

// Refusal is a removal refused before anything was removed: Lines say
// what is in the way, Advice what the operator can do about it.
type Refusal struct {
	Lines  []string
	Advice string
}

func (r *Refusal) Error() string {
	return strings.Join(r.Lines, "; ") + ": nothing was removed; " + r.Advice
}

const adviceUncommitted = "commit them (or copy them out), or use --force to discard them"

// Failed is a removal git did not carry out: of the lane at Lane, or of
// the run's worktree when Lane is empty. Earlier lanes may be gone.
type Failed struct {
	Lane string
	Err  error
}

func (f *Failed) Error() string { return f.Err.Error() }
func (f *Failed) Unwrap() error { return f.Err }

// Remove removes the worktree of the run and its lanes. It holds the run's
// lock for the whole removal, so that no run or resume starts in between;
// rundir.ErrOwned means another process owns the run. A *Refusal changed
// nothing; a *Failed may have removed lanes, which the result lists.
func Remove(ctx context.Context, s Store, repo Repo, req Request) (Result, error) {
	var res Result
	run, err := s.GetRun(ctx, req.RunID)
	if err != nil {
		return res, err
	}
	res.Run = run
	wt := run.Worktree
	if wt == nil {
		return res, ErrNoWorktree
	}
	release, err := rundir.Lock(req.StateDir, run.ID)
	if err != nil {
		return res, err
	}
	defer release()

	opts := gitmodel.RemoveOptions{Force: req.Force, BaseCommit: wt.BaseCommit, From: req.From}
	if ev, ok, err := s.LastEvent(ctx, run.ID, runmodel.EventLanded); err != nil {
		return res, fmt.Errorf("read the landing record: %w", err)
	} else if ok {
		if l, err := runmodel.ParseLanded(ev); err == nil {
			opts.Landed = &gitmodel.Landing{Commit: l.Commit, Branch: l.Branch, Mode: l.Mode, Source: l.Source}
		}
	}
	if res.Lanes, err = removeLanes(ctx, s, repo, run, req.Force); err != nil {
		return res, err
	}
	res.Branch, err = repo.RemoveWorktree(ctx, wt.Root, wt.Branch, opts)
	var dirty *gitmodel.ErrDirty
	switch {
	case errors.As(err, &dirty):
		return res, &Refusal{Lines: []string{err.Error()}, Advice: adviceUncommitted}
	case err != nil:
		return res, &Failed{Err: err}
	}
	res.Removed = true
	return res, nil
}

// removeLanes removes the run's lanes before its worktree:
// with the run's worktree's refusal, a lane with uncommitted changes
// refuses the whole removal unless force, before anything is removed. A
// lane's branch is deleted when the run's branch contains it, else kept
// and named.
func removeLanes(ctx context.Context, s Store, repo Repo, run runmodel.RunRecord, force bool) ([]LaneResult, error) {
	wt := run.Worktree
	lanes, err := s.Lanes(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("read the run's lanes: %w", err)
	}
	if len(lanes) == 0 {
		return nil, nil
	}
	if _, err := os.Stat(wt.Root); err != nil {
		// The removal of the run's worktree says what is wrong with it.
		return nil, nil
	}
	// A lane that is not on its branch may hold commits nothing else
	// refers to: it is left to the operator, force or not.
	var off []string
	for _, l := range lanes {
		why, err := repo.LaneOffBranch(ctx, wt.Root, l.Path, l.Branch)
		if err != nil {
			return nil, fmt.Errorf("read lane %s: %w", l.Path, err)
		}
		if why != "" {
			off = append(off, fmt.Sprintf("lane %s: %s", l.Path, why))
		}
	}
	if len(off) > 0 {
		return nil, &Refusal{Lines: off, Advice: "put each lane back on its branch (git -C <lane> switch <branch>, after keeping what you committed there), or remove it yourself with git worktree remove"}
	}
	if !force {
		var lines []string
		for _, l := range lanes {
			paths, err := repo.LaneDirty(ctx, wt.Root, l.Path, l.Branch)
			if err != nil {
				return nil, fmt.Errorf("read lane %s: %w", l.Path, err)
			}
			if len(paths) > 0 {
				lines = append(lines, fmt.Sprintf("lane %s has uncommitted changes (%s)", l.Path, gitmodel.List(paths, 10)))
			}
		}
		if paths, err := repo.Dirty(ctx, wt.Root); err == nil && len(paths) > 0 {
			lines = append(lines, (&gitmodel.ErrDirty{Paths: paths}).Error())
		}
		if len(lines) > 0 {
			return nil, &Refusal{Lines: lines, Advice: adviceUncommitted}
		}
	}
	var done []LaneResult
	for _, l := range lanes {
		r, err := repo.RemoveLane(ctx, wt.Root, l.Path, l.Branch, wt.Branch, force)
		if err != nil {
			return done, &Failed{Lane: l.Path, Err: err}
		}
		done = append(done, LaneResult{Lane: l, Removed: r})
	}
	dir := filepath.Join(filepath.Dir(wt.Root), run.ID+".lanes")
	if err := repo.RemoveDetached(ctx, wt.Root, filepath.Join(dir, "candidate")); err != nil {
		return done, fmt.Errorf("remove the scratch worktree of the lanes' merges: %w", err)
	}
	_ = os.Remove(dir) // only when empty
	return done, nil
}
