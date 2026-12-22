//go:build unix

package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/setup"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The setup of a run's checkouts (execution.setup) in status, logs and the
// end of run and resume.

// statusSetup is the last setup of the run's own worktree in the JSON
// status.
type statusSetup struct {
	// For is the kind of checkout: "run", or "replay" for a replayed run.
	For        string     `json:"for"`
	Result     string     `json:"result"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	DurationMS int64      `json:"duration_ms"`
	Changed    []string   `json:"changed,omitempty"`
	Refused    []string   `json:"refused,omitempty"`
	Error      string     `json:"error,omitempty"`
	ErrorClass string     `json:"error_class,omitempty"`
	Stdout     string     `json:"stdout,omitempty"`
	Stderr     string     `json:"stderr,omitempty"`
}

// setupRunning is the result shown for a setup whose end is not journaled.
const setupRunning = "running"

// setupResult is how a setup record reads: its result, or "running" while
// its end is not journaled.
func setupResult(r engine.SetupRecord) string {
	if !r.Finished {
		return setupRunning
	}
	return string(r.Result)
}

// setupDuration shows a setup's time: whole seconds from one second on.
func setupDuration(d time.Duration) string {
	if d >= time.Second {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Millisecond).String()
}

// setupSummary is a setup's result in a few words: "ok (42s)", "failed
// (exit 1)", "failed (changed: package-lock.json)".
func setupSummary(r engine.SetupRecord) string {
	paths := func(ps []string) string { return printable(strings.Join(ps, ", ")) }
	switch setupResult(r) {
	case setupRunning:
		return "running"
	case setup.OK:
		return fmt.Sprintf("ok (%s)", setupDuration(r.Duration()))
	case setup.Refused:
		return fmt.Sprintf("failed (refused, the checkout is not as made: %s)", paths(r.Refused))
	case setup.Timeout:
		return "failed (timeout)"
	case setup.Cancelled:
		return "cancelled"
	case setup.Interrupted:
		return "interrupted"
	}
	if len(r.Changed) > 0 {
		return fmt.Sprintf("failed (changed: %s)", paths(r.Changed))
	}
	if r.ExitCode != nil && *r.ExitCode >= 0 {
		return fmt.Sprintf("failed (exit %d)", *r.ExitCode)
	}
	return "failed (" + printable(clipText(r.Error, 120)) + ")"
}

// setupLine is the Setup: line of status for a run with a worktree whose
// workflow sets execution.setup; "" when there is nothing to show.
func setupLine(run runmodel.RunRecord, wf *workflow.Workflow, evs []runmodel.EventRecord) string {
	if wf.Setup == nil || run.Worktree == nil {
		return ""
	}
	r, ok := engine.RunSetup(engine.Setups(evs))
	if !ok {
		return "Setup:    not run yet"
	}
	return "Setup:    " + setupSummary(r)
}

// jsonSetup is the setup of the run's worktree for status --json; nil when
// none was journaled.
func jsonSetup(evs []runmodel.EventRecord) *statusSetup {
	r, ok := engine.RunSetup(engine.Setups(evs))
	if !ok {
		return nil
	}
	out := &statusSetup{For: r.For, Result: setupResult(r), StartedAt: r.At, ExitCode: r.ExitCode, DurationMS: r.DurationMS,
		Changed: r.Changed, Refused: r.Refused, Error: r.Error, Stdout: r.Stdout, Stderr: r.Stderr}
	if r.Finished {
		end := r.At.Add(r.Duration())
		out.FinishedAt = &end
		if !r.OK() {
			out.ErrorClass = string(executor.ClassSetupFailed)
		}
	}
	return out
}

// setupTitle names the checkout of a setup record.
func setupTitle(r engine.SetupRecord) string {
	switch {
	case r.LaneTask != "" && r.Candidate != "":
		return fmt.Sprintf("%s of task %s (generation %d, commit %s)", r.For, r.LaneTask, r.Generation, short(r.Candidate))
	case r.LaneTask != "":
		return fmt.Sprintf("%s of task %s (generation %d)", r.For, r.LaneTask, r.Generation)
	}
	return "the run's worktree"
}

// logsSetup is gogol logs <run> [task] --setup: the output of the last
// setup of the run, or of the last one in a checkout of the lane task.
func (e *env) logsSetup(ctx context.Context, s interface {
	GetRun(context.Context, string) (runmodel.RunRecord, error)
	Events(context.Context, string) ([]runmodel.EventRecord, error)
}, stateDir, runID, taskID string) int {
	if _, err := s.GetRun(ctx, runID); err != nil {
		return e.fail("%v", err)
	}
	evs, err := s.Events(ctx, runID)
	if err != nil {
		return e.fail("%v", err)
	}
	recs := engine.Setups(evs)
	var last *engine.SetupRecord
	for i := range recs {
		if taskID == "" || recs[i].LaneTask == taskID {
			last = &recs[i]
		}
	}
	if last == nil {
		if taskID != "" {
			return e.fail("run %s has no setup for task %q", runID, taskID)
		}
		return e.fail("run %s has no setup (its workflow sets no execution.setup, it has no worktree, or it has not started)", runID)
	}
	r := *last
	fmt.Fprintf(e.stdout, "# %s setup, %s: %s\n", runID, setupTitle(r), setupSummary(r))
	fmt.Fprintf(e.stdout, "# checkout: %s\n", printable(r.Checkout))
	if r.Error != "" {
		fmt.Fprintf(e.stdout, "# %s\n", printable(r.Error))
	}
	for _, f := range []struct{ name, rel string }{{"stdout", r.Stdout}, {"stderr", r.Stderr}} {
		fmt.Fprintf(e.stdout, "==> %s <==\n", f.name)
		if err := copyLog(e.stdout, stateDir, f.rel); err != nil {
			fmt.Fprintf(e.stdout, "(unavailable: %v)\n", err)
		}
	}
	return ExitOK
}

// printSetupFailure says, at the end of run or resume, that the run ended
// in the setup of its worktree: what happened, where the logs and the
// worktree are, and what to do.
func printSetupFailure(out io.Writer, runID string, f *engine.SetupFailure) {
	what := "Setup failed"
	if f.Result == setup.Cancelled {
		what = "Setup cancelled"
	}
	fmt.Fprintf(out, "\n%s before any task started (error class %s): %s\n", what, executor.ClassSetupFailed, printable(f.Error))
	if f.Stdout != "" {
		fmt.Fprintf(out, "  logs:     %s\n            %s\n", f.Stdout, f.Stderr)
	}
	fmt.Fprintf(out, "  worktree: %s (kept as the setup left it)\n", f.Worktree)
	if f.For == workflow.SetupForReplay {
		fmt.Fprintf(out, "A replayed run is not resumed: fix the cause and replay the cassette again.\n")
		return
	}
	fmt.Fprintf(out, "Fix the cause, then run the setup again (it runs only on a worktree that still is as it was made):\n  gogol resume %s\n", runID)
}
