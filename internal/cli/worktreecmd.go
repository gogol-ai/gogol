//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/wtremove"
)

// worktreeLine describes a run's worktree; removed adds that its directory
// is gone.
func worktreeLine(wt runmodel.Worktree, removed bool) string {
	line := fmt.Sprintf("Worktree: %s (branch %s from %s)", wt.Root, wt.Branch, short(wt.BaseCommit))
	if removed {
		line += " (removed)"
	}
	return line
}

// worktreeHint tells where to review the work of a run in a worktree.
func worktreeHint(out io.Writer, ctx context.Context, s interface {
	GetRun(context.Context, string) (runmodel.RunRecord, error)
	landStore
}, runID string) {
	run, err := s.GetRun(ctx, runID)
	if err != nil || run.Worktree == nil {
		return
	}
	if _, err := os.Stat(run.Worktree.Root); err != nil {
		return
	}
	fmt.Fprintf(out, "\n%s\nreview with: git -C %s diff %s   (new files: git -C %s status)\n",
		worktreeLine(*run.Worktree, false), run.Worktree.Root, run.Worktree.BaseCommit, run.Worktree.Root)
	if line := landHint(ctx, s, run); line != "" {
		fmt.Fprintln(out, line)
	}
}

// printLanesRemoved says what became of each lane a removal got to.
func (e *env) printLanesRemoved(lanes []wtremove.LaneResult) {
	for _, lr := range lanes {
		l, res := lr.Lane, lr.Removed
		if res.Worktree {
			fmt.Fprintf(e.stdout, "Removed lane worktree %s\n", l.Path)
		}
		switch {
		case res.BranchDeleted:
			fmt.Fprintf(e.stdout, "Deleted lane branch %s (in the run's branch)\n", l.Branch)
		case res.BranchKept != "":
			fmt.Fprintf(e.stdout, "Kept lane branch %s at %s: %s; delete it yourself when you no longer need it: git branch -D %s\n",
				l.Branch, short(res.Tip), res.BranchKept, l.Branch)
		}
	}
}

// worktreeCmd is the "worktree" command group: for now, "remove". The
// removal is package wtremove's; this reads the flags and prints what it
// did or why it did not.
func (e *env) worktreeCmd(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "remove" {
		fmt.Fprintf(e.stderr, "usage: gogol worktree remove <run-id> [--force]\n")
		return ExitUsage
	}
	c := e.newCommand("worktree remove", false)
	force := c.fs.Bool("force", false, "remove the worktree although it has uncommitted changes (they are lost)")
	pos, code, ok := e.args(c, args[1:], 1, "worktree remove <run-id> [--force]")
	if !ok {
		return code
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	req := wtremove.Request{StateDir: stateDir, RunID: pos[0], Force: *force}
	if wd, err := os.Getwd(); err == nil {
		req.From = wd
	}
	res, err := wtremove.Remove(ctx, s, gitrepo.New(), req)
	run, wt := res.Run, res.Run.Worktree
	e.printLanesRemoved(res.Lanes)
	var refused *wtremove.Refusal
	var failed *wtremove.Failed
	switch {
	case errors.Is(err, wtremove.ErrNoWorktree):
		fmt.Fprintf(e.stderr, "gogol: run %s has no worktree\n", run.ID)
		return ExitUsage
	case errors.Is(err, rundir.ErrOwned):
		fmt.Fprintf(e.stderr, "gogol: run %s is being executed by another gogol process; its worktree was not removed\n", run.ID)
		return ExitUsage
	case errors.As(err, &refused):
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	case errors.As(err, &failed) && failed.Lane != "":
		fmt.Fprintf(e.stderr, "gogol: lane %s of run %s not removed: %v\n", failed.Lane, run.ID, failed.Err)
		return ExitFailure
	case errors.As(err, &failed):
		fmt.Fprintf(e.stderr, "gogol: worktree of run %s not removed: %v\n(if it is gone already: git worktree prune, and git branch -d %s, in the repository)\n", run.ID, failed.Err, wt.Branch)
		return ExitFailure
	case err != nil:
		return e.fail("%v", err)
	}
	fmt.Fprintf(e.stdout, "Removed worktree %s\n", wt.Root)
	switch br := res.Branch; {
	case br.Proof == gitmodel.ProofMerged:
		fmt.Fprintf(e.stdout, "Deleted branch %s (fully merged)\n", wt.Branch)
	case br.Proof == gitmodel.ProofLanded:
		by := ""
		if br.Landed.Mode == runmodel.LandModeSquash {
			by = " by squash"
		}
		fmt.Fprintf(e.stdout, "Deleted branch %s (landed into %s%s at %s)\n", wt.Branch, br.Landed.Branch, by, short(br.Landed.Commit))
	case br.Proof == gitmodel.ProofContent:
		fmt.Fprintf(e.stdout, "Deleted branch %s (its %d changed paths have the same content in %s at %s; e.g. squash-merged)\n",
			wt.Branch, br.Compared, br.Target, short(br.TargetCommit))
	default:
		fmt.Fprintf(e.stdout, "Kept branch %s: %s\nMerge or land it, or delete it yourself when you no longer need it: git branch -D %s\n",
			wt.Branch, br.BranchKept, wt.Branch)
	}
	return ExitOK
}
