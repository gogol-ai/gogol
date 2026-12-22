package engine

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// SetupCommand prepares one checkout (execution.setup): the
// engine journals a setup around it and decides what its result means.
// The engine's maker gives New one (the local adapter hashes the checkout
// and runs the command, package setup).
type SetupCommand interface {
	// Begin finds or checks the base of the checkout before the command
	// starts; an error refuses the setup.
	Begin(ctx context.Context, c SetupCheckout, recorded *SetupBase, commit, manifest string) (SetupStart, error)
	// Run runs the command in the checkout begun as st.
	Run(ctx context.Context, r SetupRequest, st SetupStart) SetupResult
}

// SetupOutcome is how a setup ended, spelled as the journal records it in
// the result of a setup.finished event.
type SetupOutcome string

// Results of a setup, as the journal records them.
const (
	SetupOK        SetupOutcome = "ok"        // exit status 0, checkout unchanged
	SetupFailed    SetupOutcome = "failed"    // another exit status or a signal
	SetupTimeout   SetupOutcome = "timeout"   // stopped at execution.setup.timeout
	SetupChanged   SetupOutcome = "changed"   // exit status 0, but the checkout changed
	SetupRefused   SetupOutcome = "refused"   // not started: the checkout differs from its base
	SetupCancelled SetupOutcome = "cancelled" // stopped with the command that ran it
	SetupError     SetupOutcome = "error"     // could not be started, or the checkout not read
	// SetupInterrupted closes a setup whose orchestrator ended before
	// recording its result.
	SetupInterrupted SetupOutcome = "interrupted"
)

// SetupCheckout is one checkout to prepare.
type SetupCheckout struct {
	// Root is the top of the checkout: what is hashed.
	Root string
	// Dir is the working directory inside it, where the command runs: the
	// same subdirectory as the run's tasks.
	Dir string
	// StateDir is gogol's state directory, left out of every hash.
	StateDir string
}

// SetupBase is a checkout as made: the hash of its tree before any setup
// ran in it, the commit it was made from, and where the manifest of that
// tree is kept ("" for a temporary checkout, which is made clean each
// time).
type SetupBase struct {
	Tree     string
	Commit   string
	Manifest string
}

// SetupStart is a checkout hashed before its setup: its base, taken now
// or as recorded, and the paths that refuse the setup.
type SetupStart struct {
	Base SetupBase
	// RefusedPaths are up to a few paths that differ from the base; empty
	// when the checkout still is as made.
	RefusedPaths []string
	// Handle is what the SetupCommand keeps of the start for Run; the
	// engine passes it back unread.
	Handle any
}

// SetupRequest is one setup to run.
type SetupRequest struct {
	Setup    *workflow.Setup
	Checkout SetupCheckout
	RunID    string
	// For is the kind of checkout (workflow.SetupFor*), and LaneTask the
	// lane task it belongs to, "" when none.
	For      string
	LaneTask string
	// Environ is the environment the command starts from, before gogol's
	// own variables: the resolved allowlist, or nil to inherit.
	Environ []string
	// StdoutPath and StderrPath receive the command's output.
	StdoutPath, StderrPath string
	// Started, if non-nil, is called once the command's process group
	// exists and before the command begins; an error keeps it from running.
	Started func(executor.Process) error
	// OnOutput, if non-nil, is called once, when the command first writes
	// to its standard output.
	OnOutput func()
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// SetupResult is how a setup ended.
type SetupResult struct {
	// Outcome is one of the Setup result constants.
	Outcome  SetupOutcome
	ExitCode *int
	Started  time.Time
	Finished time.Time
	// Tree is the checkout's hash after the command, when it is the hash
	// before it.
	Tree string
	// ChangedPaths are up to a few paths the command changed in the
	// checkout, and ChangedTotal their number.
	ChangedPaths []string
	ChangedTotal int
	// Error says why the setup did not succeed; "" for SetupOK.
	Error string
	// NotStarted: the command is known not to have run.
	NotStarted bool
}

// Succeeded reports whether the checkout is prepared.
func (r SetupResult) Succeeded() bool { return r.Outcome == SetupOK }

// Duration is how long the setup took.
func (r SetupResult) Duration() time.Duration { return r.Finished.Sub(r.Started) }
