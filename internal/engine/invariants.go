//go:build unix

package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// ErrStartRefused is a run the engine refused to start because a condition
// it needs does not hold; nothing was created.
var ErrStartRefused = errors.New("run refused")

// SandboxCheck tells whether this machine can give a workflow the sandbox
// it asks for (execution.sandbox), with stateDir the state directory the
// run's agents must not write. warnings name what stays unconfined; the
// error says why the sandbox cannot be given. The engine requires it of a
// run's start and resume; the CLI shows the warnings of its own check.
type SandboxCheck interface {
	CheckSandbox(ctx context.Context, w *workflow.Workflow, stateDir, workDir string) (warnings []string, err error)
}

// WorktreeOnlyTask returns the first task of w that runs only in a run's
// own worktree, and what of it needs one: a lane is made from the run's
// branch, and a rollback rewrites every listed file, which must
// never be the operator's own checkout.
func WorktreeOnlyTask(w *workflow.Workflow) (t workflow.Task, what string, ok bool) {
	for _, t := range w.Tasks {
		if t.Lane() {
			return t, "isolation: " + workflow.IsolationWorktree, true
		}
		if t.RollsBack() {
			return t, "rollback: " + workflow.RollbackTaskStart, true
		}
	}
	return workflow.Task{}, "", false
}

// checkStart holds what a run needs of where it runs before the engine
// creates anything: a task that needs a worktree has one, a guarded,
// reviewed or approved task has a git work tree, and the sandbox it asks
// for can be given. The command line checks the same first, with advice
// on its flags; the engine holds them for every caller. A replay starts no
// agent, so its sandbox is not asked for.
func (e *Engine) checkStart(ctx context.Context, wf *workflow.Workflow, workDir string, wt *runmodel.Worktree, replay *runmodel.ReplayMarker) error {
	if wt == nil {
		if t, what, ok := WorktreeOnlyTask(wf); ok {
			return fmt.Errorf("%w: task %q sets %s, which runs only in a run's own worktree, and the run has none", ErrStartRefused, t.ID, what)
		}
		if err := CheckGuardTree(ctx, e.repo.CheckWorkTree, wf, workDir); err != nil {
			return fmt.Errorf("%w: %w", ErrStartRefused, err)
		}
	}
	if replay == nil {
		if _, err := e.sandbox.CheckSandbox(ctx, wf, e.stateDir, workDir); err != nil {
			return fmt.Errorf("%w: %w", ErrStartRefused, err)
		}
	}
	return nil
}

// checkResume holds the same of a run to resume, under its lock: a task
// that rolls back has the run's worktree, a guarded, reviewed or approved
// task a git work tree, and the sandbox can be given. A refusal changes
// nothing and matches ErrBadDecision; its message is the preflight's.
func (e *Engine) checkResume(ctx context.Context, run runmodel.RunRecord, w *workflow.Workflow) error {
	_, err := e.resumeConditions(ctx, run, w)
	return err
}

// resumeConditions is checkResume, with the sandbox's warnings.
func (e *Engine) resumeConditions(ctx context.Context, run runmodel.RunRecord, w *workflow.Workflow) (warnings []string, err error) {
	return resumeConditions(ctx, e.repo, e.sandbox, e.stateDir, run, w)
}

func resumeConditions(ctx context.Context, repo PreflightRepository, sb SandboxCheck, stateDir string, run runmodel.RunRecord, w *workflow.Workflow) (warnings []string, err error) {
	if err := checkResumeWorktreeOnly(run, w); err != nil {
		return nil, &preflightError{err}
	}
	if err := CheckGuardTree(ctx, repo.CheckWorkTree, w, run.WorkDir); err != nil {
		return nil, &preflightError{err}
	}
	warnings, err = sb.CheckSandbox(ctx, w, stateDir, run.WorkDir)
	if err != nil {
		return warnings, &preflightError{fmt.Errorf("run %s cannot resume: %v", run.ID, err)}
	}
	return warnings, nil
}

// checkResumeWorktreeOnly refuses a run without a worktree whose workflow
// has a task that needs one.
func checkResumeWorktreeOnly(run runmodel.RunRecord, w *workflow.Workflow) error {
	if run.Worktree != nil {
		return nil
	}
	for _, t := range w.Tasks {
		if t.RollsBack() {
			return fmt.Errorf("run %s cannot resume: task %q sets rollback: %s, which rewrites the working tree, and the run has no worktree of its own (a rollback runs only in a run's worktree)",
				run.ID, t.ID, workflow.RollbackTaskStart)
		}
	}
	// A lane cannot start without a worktree, so only a run stored by
	// another build has one here.
	if t, what, ok := WorktreeOnlyTask(w); ok {
		return fmt.Errorf("run %s cannot resume: task %q sets %s, which runs only in a run's own worktree, and the run has none", run.ID, t.ID, what)
	}
	return nil
}

// CheckGuardTree refuses a workflow with guarded tasks (protected_files or
// writes), reviewed ones or ones under assumption approval when workDir is
// not inside a git work tree or git cannot run, as checkWorkTree tells:
// the guard and the review list the files they compare with git, and
// decisions refer to the tree the evidence was given on.
func CheckGuardTree(ctx context.Context, checkWorkTree func(context.Context, string) error, w *workflow.Workflow, workDir string) error {
	for _, t := range w.Tasks {
		if !t.Exclusive() && !t.UnderAssumptionApproval() {
			continue
		}
		if err := checkWorkTree(ctx, workDir); err != nil {
			what := "sets protected_files or writes, which need"
			switch {
			case !t.Exclusive():
				what = "is under assumption approval, which needs"
			case t.Guarded():
			case t.Review != nil:
				what = "has a review, which needs"
			default:
				what = "sets rollback, which needs"
			}
			return fmt.Errorf("task %q %s the working directory to be a git work tree: %v", t.ID, what, err)
		}
		return nil // one check serves every task
	}
	return nil
}
