//go:build unix

// Package shell implements an executor that runs commands with /bin/sh -c.
//
// The command string is interpreted by the POSIX shell: pipes, redirects,
// expansion and anything else the shell supports apply. The package builds
// on Unix only (process groups). Workflow files are trusted executable
// configuration: commands run with the privileges of gogol process. A
// run never confines them; only gogol verify asks for the OS
// sandbox when it re-runs checks, through Request.Sandbox.
package shell

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/sandbox"
)

// DefaultMaxLogBytes is the per-stream log size limit.
const DefaultMaxLogBytes = procrun.DefaultMaxLogBytes

// Executor runs shell commands.
type Executor struct {
	// MaxLogBytes caps each of stdout and stderr; 0 means DefaultMaxLogBytes.
	// Output beyond the cap is discarded (the command is never blocked).
	MaxLogBytes int64
}

// Execute runs req.Config["command"] in req.WorkDir. The environment is
// req.Environ (or the inherited one if nil) plus GOGOL_RUN_ID,
// GOGOL_TASK_ID and GOGOL_ATTEMPT. The command is held back until
// req.Started has recorded the process group. On timeout or cancellation the whole process group receives SIGTERM and, if anything
// remains after req.KillGrace, SIGKILL. With req.Sandbox the command runs
// under the OS sandbox, writable only in req.WorkDir (and what git needs
// there), scratch space, req.NotesDir and req.Sandbox.Write; an invalid
// policy is an infrastructure error and the command does not run.
func (e *Executor) Execute(ctx context.Context, req executor.Request) (executor.Result, error) {
	command := req.Config["command"]
	if command == "" {
		now := time.Now()
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: "shell executor: empty command",
			StartedAt: now, FinishedAt: now}, nil
	}
	cmd := procrun.Command{
		Argv:        []string{"/bin/sh", "-c", command},
		MaxLogBytes: e.MaxLogBytes,
	}
	if req.Sandbox != nil {
		pol, err := policy(ctx, req)
		if err != nil {
			now := time.Now()
			return executor.Result{Outcome: executor.OutcomeInfraError, Error: "shell executor: " + err.Error(),
				StartedAt: now, FinishedAt: now}, nil
		}
		cmd.Sandbox = pol
	}
	return procrun.Run(ctx, req, cmd), nil
}

// policy is the policy of a sandboxed command.
func policy(ctx context.Context, req executor.Request) (*sandbox.Policy, error) {
	pol := &sandbox.Policy{WorkDir: req.WorkDir, StateDir: req.Sandbox.StateDir, NotesDir: req.NotesDir,
		ReadOnlyWorkDir: req.Sandbox.ReadOnlyWorkDir}
	for _, path := range req.Sandbox.Write {
		p, err := sandbox.ExpandHome(path)
		if err != nil {
			return nil, err
		}
		pol.Write = append(pol.Write, p)
	}
	for _, path := range req.Sandbox.DenyRead {
		p, err := sandbox.ExpandHome(path)
		if err != nil {
			return nil, err
		}
		pol.DenyRead = append(pol.DenyRead, p)
	}
	if !pol.ReadOnlyWorkDir {
		pol.Git = sandbox.FindGit(ctx, req.WorkDir)
	}
	return pol, nil
}
