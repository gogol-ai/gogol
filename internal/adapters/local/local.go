// Package local holds the engine's collaborators on this machine: git and
// working trees (package adapters/gitrepo), the operating system's
// processes (package proc), a checkout's setup (package setup) and the
// runner definitions frozen in a Config (package runner). It converts
// between the engine's port types and those packages' own, so that the
// engine imports none of them.
package local

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/setup"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Collaborators are the ones that reach this machine, and forges, the
// hosting services the caller supports.
func Collaborators(forges engine.Forges) engine.Collaborators {
	return engine.Collaborators{
		Repository:  gitrepo.New(),
		Forges:      forges,
		Processes:   OSProcesses(),
		Setup:       CheckoutSetup(),
		Runners:     FrozenRunners(),
		Sandbox:     Sandbox(),
		Environment: ProcessEnvironment(),
	}
}

var (
	_ engine.Repository   = gitrepo.Repository{}
	_ engine.Processes    = osProcesses{}
	_ engine.Runners      = frozenRunners{}
	_ engine.SetupCommand = checkoutSetup{}
)

// ProcessEnvironment returns the environment of this process.
func ProcessEnvironment() engine.Environment { return processEnvironment{} }

type processEnvironment struct{}

func (processEnvironment) LookupEnv(name string) (string, bool) { return os.LookupEnv(name) }
func (processEnvironment) Environ() []string                    { return os.Environ() }

// OSProcesses returns the processes of the operating system.
func OSProcesses() engine.Processes { return osProcesses{} }

// osProcesses are the processes of the operating system.
type osProcesses struct{}

func (osProcesses) Classify(pgid int, start, marker string) engine.ProcessStatus {
	switch proc.Classify(pgid, start, marker) {
	case proc.Gone:
		return engine.ProcessGone
	case proc.Ours:
		return engine.ProcessOurs
	}
	return engine.ProcessUnverified
}

func (osProcesses) KillGroup(pgid int, wait time.Duration) error { return proc.KillGroup(pgid, wait) }

// FrozenRunners returns the Runners that decodes the runner definition in
// a Config.
func FrozenRunners() engine.Runners { return frozenRunners{} }

// frozenRunners decodes the definition runner.Prepare stored.
type frozenRunners struct{}

func (frozenRunners) Facts(cfg map[string]string) (engine.RunnerFacts, bool) {
	spec, err := runner.SpecFromConfig(cfg)
	if err != nil {
		return engine.RunnerFacts{}, false
	}
	f := engine.RunnerFacts{Name: spec.Name, OwnSandbox: spec.OwnSandbox}
	if lu := spec.Output.LiveUsage; lu != nil {
		f.LiveUsage, f.LiveModel = true, lu.Model != ""
	}
	f.Model, f.ModelPassed = runner.PricedModel(spec, cfg[workflow.ConfigModel])
	return f, true
}

// CheckoutSetup returns the SetupCommand that runs a setup's command in
// the checkout (package setup).
func CheckoutSetup() engine.SetupCommand { return checkoutSetup{} }

// checkoutSetup runs a setup's command in the checkout.
type checkoutSetup struct{}

func (checkoutSetup) Begin(ctx context.Context, c engine.SetupCheckout, recorded *engine.SetupBase, commit, manifest string) (engine.SetupStart, error) {
	var base *setup.Base
	if recorded != nil {
		base = &setup.Base{Tree: recorded.Tree, Commit: recorded.Commit, Manifest: recorded.Manifest}
	}
	st, err := setup.Begin(ctx, setup.Checkout(c), base, commit, manifest)
	if err != nil {
		return engine.SetupStart{}, err
	}
	return engine.SetupStart{Base: engine.SetupBase(st.Base), RefusedPaths: st.RefusedPaths(), Handle: st}, nil
}

func (checkoutSetup) Run(ctx context.Context, r engine.SetupRequest, st engine.SetupStart) engine.SetupResult {
	start, ok := st.Handle.(setup.Start)
	if !ok {
		// Only this adapter's Begin makes a Handle: a start from anywhere
		// else would run the command with no base to compare against.
		now := time.Now()
		if r.Now != nil {
			now = r.Now()
		}
		return engine.SetupResult{Outcome: engine.SetupError, Started: now, Finished: now, NotStarted: true,
			Error: "setup start was not made by this setup's Begin"}
	}
	res := setup.Run(ctx, setup.Request{
		Setup: r.Setup, Checkout: setup.Checkout(r.Checkout), RunID: r.RunID, For: r.For, LaneTask: r.LaneTask,
		Environ: r.Environ, StdoutPath: r.StdoutPath, StderrPath: r.StderrPath,
		Started: r.Started, OnOutput: r.OnOutput, Now: r.Now,
	}, start)
	outcome, err := setupOutcome(res.Outcome)
	if err != nil {
		res.Error = join(err.Error(), res.Error)
	}
	return engine.SetupResult{Outcome: outcome, ExitCode: res.ExitCode, Started: res.Started, Finished: res.Finished,
		Tree: res.Tree, ChangedPaths: res.ChangedPaths(), ChangedTotal: res.ChangedTotal, Error: res.Error,
		NotStarted: res.NotStarted}
}

// setupOutcome is the engine's spelling of a result of package setup. A
// result the engine has no constant for is an error result, and err names
// it: the engine journals only the results it reads back.
func setupOutcome(o string) (engine.SetupOutcome, error) {
	switch o {
	case setup.OK:
		return engine.SetupOK, nil
	case setup.Failed:
		return engine.SetupFailed, nil
	case setup.Timeout:
		return engine.SetupTimeout, nil
	case setup.Changed:
		return engine.SetupChanged, nil
	case setup.Refused:
		return engine.SetupRefused, nil
	case setup.Cancelled:
		return engine.SetupCancelled, nil
	case setup.Error:
		return engine.SetupError, nil
	case setup.Interrupted:
		return engine.SetupInterrupted, nil
	}
	return engine.SetupError, fmt.Errorf("the setup ended with a result gogol does not know: %q", o)
}

// join is the non-empty ones of a and b, a first.
func join(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + ": " + b
}
