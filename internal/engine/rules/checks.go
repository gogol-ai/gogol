package rules

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Executor runs a single command: the shell executor of checks.
type Executor interface {
	Execute(ctx context.Context, req executor.Request) (executor.Result, error)
}

// RunChecksIn runs checks with ex (the shell executor) on req, as a run
// runs a task's checks (process group, kill grace, each check's timeout,
// req's environment, inputs and sandbox), but runs every check, not
// stopping at the first that does not pass, and writes no notes: what
// gogol verify needs to re-run checks. logs gives each check's
// stdout and stderr log paths, absolute; they are stored as given.
func RunChecksIn(ctx context.Context, ex Executor, checks []workflow.Check, req executor.Request, logs func(workflow.Check) (stdout, stderr string)) []runmodel.CheckRecord {
	return CheckLoop(ctx, ex, checks, req, logs, "", time.Now, false)
}

// CheckLoop runs checks in order; log paths are relative to base when base
// is set. stop: stop after the first check that does not pass.
func CheckLoop(ctx context.Context, ex Executor, checks []workflow.Check, req executor.Request,
	logs func(workflow.Check) (string, string), base string, now func() time.Time, stop bool) []runmodel.CheckRecord {
	var out []runmodel.CheckRecord
	for i, c := range checks {
		outRel, errRel := logs(c)
		rec := runmodel.CheckRecord{N: i + 1, Name: c.Name, Command: c.Command, StdoutPath: outRel, StderrPath: errRel}
		creq := req
		creq.Config = map[string]string{workflow.ConfigCommand: c.Command}
		creq.StdoutPath, creq.StderrPath = outRel, errRel
		if base != "" {
			creq.StdoutPath, creq.StderrPath = filepath.Join(base, outRel), filepath.Join(base, errRel)
		}
		creq.ArtifactDir = ""
		// A check is a command of gogol's, not the agent: its request is
		// the attempt's without the agent part.
		creq.Agent = executor.AgentRequest{}
		r := RunCheck(ctx, ex, c, creq, now)
		rec.Outcome, rec.ExitCode, rec.Error = r.Outcome, r.ExitCode, r.Error
		rec.StartedAt, rec.FinishedAt = r.StartedAt, r.FinishedAt
		out = append(out, rec)
		if stop && !rec.Passed() {
			break
		}
	}
	return out
}

// RunCheck runs one check with ex, bounded by its timeout: a missing
// executor, a panic and an error are infrastructure errors.
func RunCheck(ctx context.Context, ex Executor, c workflow.Check, req executor.Request, now func() time.Time) (res executor.Result) {
	start := now()
	defer func() {
		if r := recover(); r != nil {
			res = executor.Result{Outcome: executor.OutcomeInfraError, Error: fmt.Sprintf("executor panic: %v", r)}
		}
		if res.StartedAt.IsZero() {
			res.StartedAt = start
		}
		if res.FinishedAt.IsZero() {
			res.FinishedAt = now()
		}
	}()
	if ex == nil {
		return executor.Result{Outcome: executor.OutcomeInfraError, Error: "no executor registered for checks"}
	}
	cctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	res, err := ex.Execute(cctx, req)
	if err != nil {
		res.Outcome, res.Error = executor.OutcomeInfraError, err.Error()
	}
	if res.Outcome == "" {
		res.Outcome, res.Error = executor.OutcomeInfraError, "executor returned no outcome"
	}
	return res
}
