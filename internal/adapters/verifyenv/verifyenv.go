// Package verifyenv is what gogol verify and the landing gate reach on this
// machine: git (package worktree), the file system's trees (package guard),
// the setup's command (package setup) and the operating system's sandbox
// (package sandbox), as the ports package verify declares. It converts
// between the ports' types and those packages' own, so that verify imports
// none of them.
package verifyenv

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/setup"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Repo is the verify.Repo that runs git.
func Repo() verify.Repo { return gitRepo{} }

// Trees is the verify.Trees that reads the file system.
func Trees() verify.Trees { return fileTrees{} }

// Setup is the verify.Setup that runs the setup's command.
func Setup() verify.Setup { return commandSetup{} }

// Sandbox is this machine's sandbox.
func Sandbox() verify.Sandbox { return osSandbox{} }

// Fill names this machine's collaborators, and its clock, in d where it
// names none.
func Fill(d verify.Deps) verify.Deps {
	if d.Repo == nil {
		d.Repo = Repo()
	}
	if d.Trees == nil {
		d.Trees = Trees()
	}
	if d.Setup == nil {
		d.Setup = Setup()
	}
	if d.Sandbox == nil {
		d.Sandbox = Sandbox()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return d
}

// gitRepo is the Repo that runs git (package worktree).
type gitRepo struct{}

var _ verify.Repo = gitRepo{}

func (gitRepo) TopLevel(ctx context.Context, dir string) (string, error) {
	return worktree.TopLevel(ctx, dir)
}

func (gitRepo) Prefix(ctx context.Context, dir string) (string, error) {
	return worktree.Prefix(ctx, dir)
}

func (gitRepo) VerifyWorktree(ctx context.Context, root, branch string) error {
	return worktree.Verify(ctx, root, branch)
}

func (gitRepo) DirtyNoLock(ctx context.Context, root string) ([]string, error) {
	return worktree.DirtyNoLock(ctx, root)
}

func (gitRepo) Contains(ctx context.Context, dir, sha string) bool {
	return worktree.Contains(ctx, dir, sha)
}

func (gitRepo) ResolveCommit(ctx context.Context, dir, rev string) (string, error) {
	return worktree.ResolveCommit(ctx, dir, rev)
}

func (gitRepo) IsAncestor(ctx context.Context, root, sha, ref string) (bool, error) {
	return worktree.IsAncestor(ctx, root, sha, ref)
}

func (gitRepo) Parents(ctx context.Context, dir, sha string) ([]string, error) {
	return worktree.Parents(ctx, dir, sha)
}

func (gitRepo) FirstParents(ctx context.Context, dir, tip, base string) ([]string, error) {
	return worktree.FirstParents(ctx, dir, tip, base)
}

func (gitRepo) TreeOf(ctx context.Context, dir, sha string) (string, error) {
	return worktree.TreeOf(ctx, dir, sha)
}

func (gitRepo) HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error) {
	return worktree.HeadTrailers(ctx, root, ref)
}

func (gitRepo) Blob(ctx context.Context, dir, sha, path string) ([]byte, error) {
	return worktree.Blob(ctx, dir, sha, path)
}

func (gitRepo) DiffRaw(ctx context.Context, dir, a, b string) ([]worktree.RawChange, error) {
	return worktree.DiffRaw(ctx, dir, a, b)
}

func (gitRepo) MergeTree(ctx context.Context, top, head, source string) (string, []string, error) {
	return worktree.MergeTree(ctx, top, head, source)
}

func (gitRepo) Snapshot(ctx context.Context, root, tip, subdir, exclude string, msg worktree.CommitMessage, at time.Time, index string) (string, string, []string, error) {
	return worktree.Snapshot(ctx, root, tip, subdir, exclude, msg, at, index)
}

func (gitRepo) PruneLeftovers(ctx context.Context, top, dir string) error {
	return worktree.PruneLeftovers(ctx, top, dir)
}

func (gitRepo) AddDetached(ctx context.Context, top, path, sha string) error {
	return worktree.AddDetached(ctx, top, path, sha)
}

func (gitRepo) CheckoutClean(ctx context.Context, path, sha string) error {
	return worktree.CheckoutClean(ctx, path, sha)
}

func (gitRepo) RemoveDetached(ctx context.Context, top, path string) error {
	return worktree.RemoveDetached(ctx, top, path)
}

// fileTrees reads the file system (package guard).
type fileTrees struct{}

var _ verify.Trees = fileTrees{}

func (fileTrees) Scan(ctx context.Context, workDir, stateDir string) (*guard.Snapshot, error) {
	return guard.Scan(ctx, workDir, stateDir)
}

func (fileTrees) LoadSnapshot(path string) (*guard.Snapshot, error) { return guard.LoadFile(path) }

// commandSetup runs the setup's command (package setup).
type commandSetup struct{}

var _ verify.Setup = commandSetup{}

func (commandSetup) Begin(ctx context.Context, c verify.SetupCheckout, commit string) (verify.SetupStart, error) {
	// No base is recorded and no manifest kept: the worktree is temporary
	// and made clean each time.
	st, err := setup.Begin(ctx, setup.Checkout(c), nil, commit, "")
	if err != nil {
		return verify.SetupStart{}, err
	}
	return verify.SetupStart{Handle: st}, nil
}

func (commandSetup) Run(ctx context.Context, r verify.SetupRequest, st verify.SetupStart) verify.SetupResult {
	start, ok := st.Handle.(setup.Start)
	if !ok {
		// Only this adapter's Begin makes a Handle: a start from anywhere
		// else would run the command with nothing to compare against.
		return verify.SetupResult{NotStarted: true, Error: "setup start was not made by this setup's Begin"}
	}
	res := setup.Run(ctx, setup.Request{
		Setup: r.Setup, Checkout: setup.Checkout(r.Checkout), RunID: r.RunID, For: r.For, LaneTask: r.LaneTask,
		Environ: r.Environ, StdoutPath: r.StdoutPath, StderrPath: r.StderrPath, Policy: sandboxPolicy(r.Policy),
	}, start)
	return verify.SetupResult{Succeeded: res.Succeeded(), Took: res.Duration(), Changed: res.ChangedTotal > 0,
		Error: res.Error, NotStarted: res.NotStarted}
}

// sandboxPolicy is p as package sandbox takes it; nil, for a command that
// is not confined, stays nil.
func sandboxPolicy(p *verify.SandboxPolicy) *sandbox.Policy {
	if p == nil {
		return nil
	}
	return &sandbox.Policy{WorkDir: p.WorkDir, StateDir: p.StateDir, Write: p.Write, Git: (*sandbox.Git)(p.Git)}
}

// osSandbox is this machine's sandbox (package sandbox).
type osSandbox struct{}

var _ verify.Sandbox = osSandbox{}

func (osSandbox) Check() error      { return sandbox.Check() }
func (osSandbox) Mechanism() string { return sandbox.Mechanism() }
func (osSandbox) FindGit(ctx context.Context, dir string) *verify.SandboxGit {
	return (*verify.SandboxGit)(sandbox.FindGit(ctx, dir))
}
func (osSandbox) ExpandHome(path string) (string, error) { return sandbox.ExpandHome(path) }
