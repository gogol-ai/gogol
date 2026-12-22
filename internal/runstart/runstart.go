//go:build unix

// Package runstart is what starting a run takes before and around the
// engine: the settings the run follows once the command line has overridden
// the workflow's, what must hold of git and the sandbox, the run's id, its
// worktree, and the removal of that worktree when the run was never
// created. It prints nothing and knows no flags or exit codes: a condition
// that does not hold is a *Refusal or an *IDTaken, and warnings are
// returned for the caller to show.
package runstart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Repo is what starting a run asks of git.
type Repo interface {
	engine.WorktreeRepository
	CheckWorkTree(ctx context.Context, workDir string) error
	GitVersionAtLeast(ctx context.Context, major, minor int) error
	Inspect(ctx context.Context, dir string) (*gitmodel.WorktreeSource, error)
}

// Refusal is a condition of the start that does not hold: no run was
// created and nothing was made.
type Refusal struct{ Err error }

func (r *Refusal) Error() string { return r.Err.Error() }
func (r *Refusal) Unwrap() error { return r.Err }

// IDTaken is a run id that cannot be used, because a run, a worktree or a
// branch of that name is there: this start created no run.
type IDTaken struct {
	ID  string
	Why error
}

func (t *IDTaken) Error() string {
	return fmt.Sprintf("run id %s cannot be used, no run was created: %v", t.ID, t.Why)
}
func (t *IDTaken) Unwrap() error { return t.Why }

// Taken is err, returned by the engine for a new run id, as an *IDTaken when
// it says that another command created the run first or is creating it, and
// err itself otherwise.
func Taken(id string, err error) error {
	switch {
	case errors.Is(err, runmodel.ErrRunExists):
		return &IDTaken{id, err}
	case errors.Is(err, rundir.ErrOwned):
		// It holds the run's lock and has not recorded the run yet.
		return &IDTaken{id, errors.New("another command is creating the run")}
	}
	return err
}

// Overrides are the settings given for this run instead of the workflow's;
// nil leaves the workflow's.
type Overrides struct{ Worktree, Sandbox *bool }

// Plan is a run that may start, before anything is made: its workflow with
// the effective settings, and where it will work.
type Plan struct {
	Workflow *workflow.Workflow
	// workDir is the operator's directory; from is what the run's worktree
	// is to be made from, nil for a run in workDir itself.
	workDir string
	from    *gitmodel.WorktreeSource
}

// Decide settles where a run of w started in workDir works, and checks what
// that needs of git. It sets the effective sandbox setting in w, which the
// run's snapshot is taken of, so that the run and every resume follow it.
// Every error is a *Refusal.
func Decide(ctx context.Context, repo Repo, w *workflow.Workflow, workDir string, o Overrides) (p Plan, warnings []string, err error) {
	if o.Sandbox != nil {
		w.Sandbox, w.SandboxChosen = *o.Sandbox, true
	}
	p = Plan{Workflow: w, workDir: workDir}
	inWorktree := w.Worktree
	if o.Worktree != nil {
		inWorktree = *o.Worktree
	}
	if !inWorktree {
		if err := CheckWorktreeOnly(w); err != nil {
			return p, nil, &Refusal{err}
		}
		if err := engine.CheckGuardTree(ctx, repo.CheckWorkTree, w, workDir); err != nil {
			return p, nil, &Refusal{err}
		}
		return p, nil, nil
	}
	if p.from, warnings, err = CheckSource(ctx, repo.Inspect, workDir); err != nil {
		return p, warnings, &Refusal{err}
	}
	if err := checkLaneGit(ctx, repo, w); err != nil {
		return p, warnings, &Refusal{err}
	}
	return p, warnings, nil
}

// CheckSource refuses a run in a worktree that cannot be made (git cannot
// run, the directory is not in a work tree, HEAD names no commit) or that
// would lack what the operator is working on (uncommitted changes to
// tracked files), inspecting the repository of workDir with inspect. The
// warnings name what the worktree will not have.
func CheckSource(ctx context.Context, inspect func(context.Context, string) (*gitmodel.WorktreeSource, error), workDir string) (from *gitmodel.WorktreeSource, warnings []string, err error) {
	from, err = inspect(ctx, workDir)
	if err != nil {
		return nil, nil, fmt.Errorf("a run in a worktree needs a git repository with a commit: %v", err)
	}
	if len(from.Tracked) > 0 {
		return nil, nil, fmt.Errorf("tracked files have uncommitted changes (%s); the worktree is made from HEAD (%s) and would not have them: commit or stash them first",
			gitmodel.List(from.Tracked, 10), short(from.Head))
	}
	if len(from.Untracked) > 0 {
		warnings = append(warnings, fmt.Sprintf("untracked files are not in the worktree: %s", gitmodel.List(from.Untracked, 10)))
	}
	if from.Submodules {
		warnings = append(warnings, "the repository has submodules; they are not initialised in the worktree")
	}
	return from, warnings, nil
}

// CheckWorktreeOnly refuses a workflow with a task that runs only in a
// run's own worktree, for a run that would not have one: a rollback
// rewrites every listed file, which must never be the operator's own
// checkout, and a lane is made from the run's branch.
func CheckWorktreeOnly(w *workflow.Workflow) error {
	t, _, ok := engine.WorktreeOnlyTask(w)
	switch {
	case !ok:
		return nil
	case t.Lane():
		return fmt.Errorf("task %q sets isolation: %s, which makes its lane from the run's branch, so it runs only in a run's own worktree: run without --no-worktree (execution.worktree: true)",
			t.ID, workflow.IsolationWorktree)
	default:
		return fmt.Errorf("task %q sets rollback: %s, which rewrites the working tree, so it runs only in a run's own worktree: run with --worktree (or set execution.worktree: true, without --no-worktree)",
			t.ID, workflow.RollbackTaskStart)
	}
}

// checkLaneGit refuses a workflow with a lane when git is older than a
// lane's merge needs.
func checkLaneGit(ctx context.Context, repo Repo, w *workflow.Workflow) error {
	for _, t := range w.Tasks {
		if t.Lane() {
			if err := repo.GitVersionAtLeast(ctx, gitmodel.MinGitMajor, gitmodel.MinGitMinor); err != nil {
				return fmt.Errorf("task %q sets isolation: %s: %w", t.ID, workflow.IsolationWorktree, err)
			}
			return nil
		}
	}
	return nil
}

// Starter makes what a run needs in a state directory.
type Starter struct {
	Repo    Repo
	Sandbox engine.SandboxCheck
	// Runs tells which runs the state directory holds.
	Runs     engine.WorktreeRunReader
	StateDir string
}

// Run is a run ready to be created: its worktree, if it has one, is made.
type Run struct {
	ID       string
	Workflow *workflow.Workflow
	WorkDir  string
	Worktree *runmodel.Worktree
}

// Prepare checks the sandbox, takes the run's id (given, or a fresh one for
// "") and makes the run's worktree. An error is a *Refusal, an *IDTaken, or
// a failure to read the store or make the worktree.
func (s Starter) Prepare(ctx context.Context, p Plan, given string) (r Run, warnings []string, err error) {
	r = Run{Workflow: p.Workflow, WorkDir: p.workDir}
	if warnings, err = s.Sandbox.CheckSandbox(ctx, p.Workflow, s.StateDir, p.workDir); err != nil {
		return r, warnings, &Refusal{err}
	}
	if r.ID, err = s.ID(ctx, p.workDir, given); err != nil {
		return r, warnings, err
	}
	if p.from != nil {
		r.Worktree = engine.NewRunWorktree(s.StateDir, r.ID, p.from.Head)
		if err := s.MakeWorktree(ctx, p.from.Top, r.ID, r.Worktree, given != ""); err != nil {
			return r, warnings, err
		}
		r.WorkDir = filepath.Join(r.Worktree.Root, filepath.FromSlash(p.from.Prefix))
	}
	if StateExposed(p.Workflow, s.StateDir, r.WorkDir) {
		warnings = append(warnings, fmt.Sprintf("state directory %s is inside the working directory, where agents may write it; "+
			"an agent that edits it could change what a resume runs (use the default or a --state-dir outside)", s.StateDir))
	}
	return r, warnings, nil
}

// ID is the id of a new run started in workDir: given, after checking that
// nothing of that name exists (*IDTaken), or a fresh one for "". A caller
// that records the id before it starts the run can find the run again after
// any crash, and a second run of the same id is impossible.
func (s Starter) ID(ctx context.Context, workDir, given string) (string, error) {
	if given == "" {
		return engine.NewRunID(time.Now()), nil
	}
	if _, err := s.Runs.GetRun(ctx, given); err == nil {
		return "", &IDTaken{given, runmodel.ErrRunExists}
	} else if !errors.Is(err, runmodel.ErrNotFound) {
		return "", err
	}
	if root := engine.NewRunWorktree(s.StateDir, given, "").Root; exists(root) {
		return "", &IDTaken{given, fmt.Errorf("its worktree path %s exists", root)}
	}
	if engine.RunBranchExists(ctx, s.Repo, workDir, given) {
		return "", &IDTaken{given, fmt.Errorf("the branch %s exists", gitmodel.Branch(given))}
	}
	return given, nil
}

// MakeWorktree makes the worktree wt of run id in the repository whose top
// level is top. With a given id, a branch that is there is another
// command's, which was given the same id and was first: *IDTaken.
func (s Starter) MakeWorktree(ctx context.Context, top, id string, wt *runmodel.Worktree, given bool) error {
	err := engine.CreateRunWorktree(ctx, s.Repo, top, wt)
	switch {
	case err == nil:
		return nil
	case given && errors.Is(err, engine.ErrRunBranchExists):
		return &IDTaken{id, err}
	}
	return fmt.Errorf("create worktree: %w", err)
}

// Discard removes the worktree made for run id when the run was never
// created, which discarded reports; the warnings name what is left of it.
func (s Starter) Discard(ctx context.Context, id string, wt runmodel.Worktree) (discarded bool, warnings []string) {
	discarded, res, err := engine.DiscardRunWorktree(ctx, s.Repo, s.Runs, id, wt)
	switch {
	case !discarded:
	case err != nil:
		warnings = append(warnings, fmt.Sprintf("could not remove the worktree %s made for this run: %v (remove it with git worktree remove, and delete branch %s)", wt.Root, err, wt.Branch))
	case !res.BranchDeleted:
		warnings = append(warnings, fmt.Sprintf("branch %s was kept: %s (delete it with git branch -D %s)", wt.Branch, res.BranchKept, wt.Branch))
	}
	return discarded, warnings
}

// Runner creates and executes a run: the engine.
type Runner interface {
	RunFrom(ctx context.Context, runID string, wf *workflow.Workflow, workDir string, wt *runmodel.Worktree, src runmodel.WorkflowSource) (engine.Result, error)
}

// Start runs r. When the run was never created its worktree is removed; a
// run of the same id that another command created first, or is creating, is
// an *IDTaken: that run, and everything named after it, is the other
// command's.
func (s Starter) Start(ctx context.Context, eng Runner, r Run, src runmodel.WorkflowSource) (res engine.Result, warnings []string, err error) {
	res, err = eng.RunFrom(ctx, r.ID, r.Workflow, r.WorkDir, r.Worktree, src)
	if err != nil && r.Worktree != nil {
		_, warnings = s.Discard(ctx, r.ID, *r.Worktree)
	}
	return res, warnings, Taken(r.ID, err)
}

// StateExposed reports whether the agents of w, working in workDir, may
// write the state directory because it is inside workDir.
func StateExposed(w *workflow.Workflow, stateDir, workDir string) bool {
	return within(stateDir, workDir) && slices.ContainsFunc(w.Tasks, func(t workflow.Task) bool { return t.Caps().Runner })
}

// within reports whether path is dir or inside it: whether dir is path or
// one of its parents, compared as files (through symlinks, and in any
// letter case on a file system that ignores it).
func within(path, dir string) bool {
	d, err := os.Stat(dir)
	if err != nil {
		return false
	}
	// Both the path as named and where it leads: a symlink in the
	// directory pointing elsewhere is still in it (an agent could repoint
	// it).
	if real, err := filepath.EvalSymlinks(path); err == nil && real != path && inside(real, d) {
		return true
	}
	return inside(path, d)
}

// inside reports whether d is path or one of its parents.
func inside(path string, d os.FileInfo) bool {
	for p := path; ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, d) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}
