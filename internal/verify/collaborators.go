package verify

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Trees hashes a working directory as an evidence anchor does, and reads
// the manifest of a tree that was saved. Deps.Trees names one.
type Trees interface {
	// Scan hashes workDir, the state directory left out.
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	// LoadSnapshot reads a saved manifest.
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
}

// Setup runs the trusted workflow's setup in the temporary worktree.
// Deps.Setup names one.
type Setup interface {
	// Begin hashes the checkout, clean at commit, before the command
	// starts: the tree as found is what Run compares with.
	Begin(ctx context.Context, c SetupCheckout, commit string) (SetupStart, error)
	// Run runs the command in the checkout begun as st.
	Run(ctx context.Context, r SetupRequest, st SetupStart) SetupResult
}

// SetupCheckout is the checkout to prepare.
type SetupCheckout struct {
	// Root is the top of the checkout: what is hashed.
	Root string
	// Dir is the working directory inside it, where the command runs: the
	// same subdirectory as the run's tasks.
	Dir string
	// StateDir is gogol's state directory, left out of every hash.
	StateDir string
}

// SetupStart is a checkout hashed before its setup.
type SetupStart struct {
	// Handle is what the Setup keeps of the start for Run; verify passes
	// it back unread.
	Handle any
}

// SetupRequest is one setup to run.
type SetupRequest struct {
	Setup    *workflow.Setup
	Checkout SetupCheckout
	RunID    string
	// For is the kind of checkout (workflow.SetupForVerify), and LaneTask
	// the lane task it is prepared for, "" when none.
	For      string
	LaneTask string
	// Environ is the environment the command starts from, before gogol's
	// own variables: the resolved allowlist, or nil to inherit.
	Environ []string
	// StdoutPath and StderrPath receive the command's output.
	StdoutPath, StderrPath string
	// Policy, if non-nil, confines the command with the OS sandbox.
	Policy *SandboxPolicy
}

// SetupResult is how a setup ended.
type SetupResult struct {
	// Succeeded: the checkout is prepared.
	Succeeded bool
	// Took is how long the setup took.
	Took time.Duration
	// Changed: the command left the checkout otherwise than it found it.
	Changed bool
	// Error says why the setup did not succeed; "" when it did.
	Error string
	// NotStarted: the command is known not to have run.
	NotStarted bool
}

// Sandbox is the operating system's sandbox, which confines the re-run
// checks and the setup. Deps.Sandbox names one.
type Sandbox interface {
	// Check reports whether a process can be confined here.
	Check() error
	// Mechanism names the sandbox, for the report.
	Mechanism() string
	// FindGit describes the repository around dir for a policy, nil when
	// there is none.
	FindGit(ctx context.Context, dir string) *SandboxGit
	// ExpandHome turns a leading "~/" of a writable path into the home
	// directory.
	ExpandHome(path string) (string, error)
}

// SandboxPolicy is what the setup's command may write.
type SandboxPolicy struct {
	// WorkDir is writable; StateDir, gogol's state directory, is not,
	// except for WorkDir when that is inside it.
	WorkDir  string
	StateDir string
	// Write lists further writable paths.
	Write []string
	// Git, if set, adds what git needs to commit in WorkDir.
	Git *SandboxGit
}

// SandboxGit is the repository around a confined working directory.
type SandboxGit struct {
	Dir    string // the work tree's own git directory
	Common string // the git directory shared by all work trees
	// HeadRef is the full name of the branch checked out, empty when HEAD
	// is detached.
	HeadRef string
}
