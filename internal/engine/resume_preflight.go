//go:build unix

package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// PreflightStore is what the resume preflight reads of the store: the run
// and its latest event of a type.
type PreflightStore interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
}

// PreflightRepository is what the resume preflight asks of git: whether a
// worktree is still on its branch, and whether a directory is a git work
// tree.
type PreflightRepository interface {
	Verify(ctx context.Context, root, branch string) error
	CheckWorkTree(ctx context.Context, workDir string) error
}

// ResumePreflight is the resume preflight over the collaborators it needs:
// what NewResumePreflight was given.
type ResumePreflight struct {
	store    PreflightStore
	repo     PreflightRepository
	sandbox  SandboxCheck
	stateDir string
}

// NewResumePreflight makes the resume preflight; none of its arguments is
// nil. Engine.ResumePreflight is the one over the engine's own.
func NewResumePreflight(store PreflightStore, repo PreflightRepository, sandbox SandboxCheck, stateDir string) *ResumePreflight {
	return &ResumePreflight{store: store, repo: repo, sandbox: sandbox, stateDir: stateDir}
}

// preflightError is a refusal of the resume preflight: nothing was changed,
// so it matches ErrBadDecision, but its message is the check's own.
type preflightError struct{ err error }

func (p *preflightError) Error() string { return p.err.Error() }
func (p *preflightError) Unwrap() error { return p.err }
func (p *preflightError) Is(target error) bool {
	return target == ErrBadDecision
}

// ResumePreflight runs the checks a run must pass before it can resume,
// in this order: it was not replayed from a cassette, its
// guard copies were not pruned, its worktree is still there
// on its branch, a task that rolls back has a worktree to roll back in, the
// working directory is a git work tree when a task's guard,
// review or assumption approval needs one, and
// the sandbox it asks for can be given; warnings are the sandbox's. It
// reads the run without its lock and changes nothing. A caller runs it
// before Resume, so that a refusal gives the operator the advice that
// fits, with the sandbox's warnings. Resume holds the conditions of where
// the run runs (worktree-only tasks, git work tree, sandbox) again under
// the run's lock with the same messages, and refuses a replayed or pruned
// run and a missing or switched worktree with its own. Problems
// finding the run are left to Resume to report. A refusal matches
// ErrBadDecision, and a pruned run's also ErrRunPruned.
func (e *Engine) ResumePreflight(ctx context.Context, runID string) (warnings []string, err error) {
	return NewResumePreflight(e.store, e.repo, e.sandbox, e.stateDir).Check(ctx, runID)
}

// Check runs the resume preflight of run runID (Engine.ResumePreflight).
func (p *ResumePreflight) Check(ctx context.Context, runID string) (warnings []string, err error) {
	run, err := p.store.GetRun(ctx, runID)
	if err == nil && run.Replay != nil {
		return nil, &preflightError{fmt.Errorf("run %s was replayed from cassette %s (recorded run %s); resuming it would start real agents in a replayed run: nothing was changed; replay the cassette again, or start a real run",
			run.ID, run.Replay.Short(), run.Replay.SourceRun)}
	}
	if ev, ok, err := p.store.LastEvent(ctx, runID, runmodel.EventPruned); err == nil && ok {
		// Before the worktree checks, whose advice to restore a worktree
		// would not help; Resume refuses under the lock too.
		return nil, PrunedResumeError(runID, ev.At)
	}
	if err != nil {
		return nil, nil
	}
	if err := checkResumeWorktree(ctx, p.repo, run); err != nil {
		return nil, &preflightError{err}
	}
	var w workflow.Workflow
	if json.Unmarshal(run.Snapshot, &w) != nil {
		return nil, nil
	}
	return resumeConditions(ctx, p.repo, p.sandbox, p.stateDir, run, &w)
}

// checkResumeWorktree refuses a run whose worktree is gone or no longer on
// the run's branch.
func checkResumeWorktree(ctx context.Context, repo PreflightRepository, run runmodel.RunRecord) error {
	wt := run.Worktree
	if wt == nil {
		return nil
	}
	if err := repo.Verify(ctx, wt.Root, wt.Branch); err != nil {
		return fmt.Errorf("run %s cannot resume: %v. The run works in the git worktree %s on branch %s (made from %s); "+
			"restore it (in the repository: git worktree prune, then git worktree add %s %s), or check that branch out there again",
			run.ID, err, wt.Root, wt.Branch, abbrev(wt.BaseCommit), wt.Root, wt.Branch)
	}
	return nil
}

// abbrev abbreviates a commit hash as the command line shows it.
func abbrev(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}
