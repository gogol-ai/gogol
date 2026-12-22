package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The completion probe of an interrupted task. A shell task may
// declare done_if, a command that answers whether the task's effect is
// already there. Resume asks it before it runs an interrupted attempt
// again: "done" adopts the task as Succeeded without another attempt,
// "not_done" leaves it to the rules of an interrupted task, and anything
// else (the probe could not look) keeps the task Interrupted.

// ProbeOutcome is what a resume reports about one done_if probe: the task
// and the attempt it probed, the result (one of the Probe constants) and,
// for an undetermined one, why. Skipped: no probe process ran, because
// processes of the attempt may still be running.
type ProbeOutcome struct {
	Task    string
	Attempt int
	Result  string
	Reason  string
	Skipped bool
}

// ProbeSkippedLive is the reason recorded for a probe that was not run
// because processes of its attempt may still be running.
const ProbeSkippedLive = "not probed: processes of the attempt may still be running"

// Reasons of the transitions a granted retry causes.
const (
	reasonGrantLapsed = "probed_retry_not_started"
	reasonGrantUnused = "probe_grant_unused"
)

// probeCandidate returns the attempt a resume would probe for a task in
// the given state: the task declares done_if, is Interrupted and its probed
// attempt has an unknown outcome. Whether an operator decided about the
// task, and whether the attempt's processes are gone, is the caller's to
// check.
func probeCandidate(t workflow.Task, state runmodel.TaskState, atts []runmodel.AttemptRecord) *runmodel.AttemptRecord {
	if t.DoneIf == nil || state != runmodel.Interrupted {
		return nil
	}
	if a := runmodel.ProbedAttempt(atts); a != nil && a.Outcome == executor.OutcomeUnknown {
		return a
	}
	return nil
}

// lapsedGrant returns the probed attempt of a task whose retry, granted
// after its probe answered not_done, did not start: the task is Pending,
// Cancelled or Blocked and no later attempt's program may have run. Such a
// task goes back to Interrupted and is probed again: the answer that
// granted the retry holds only within the resume that asked.
func lapsedGrant(t workflow.Task, state runmodel.TaskState, atts []runmodel.AttemptRecord) *runmodel.AttemptRecord {
	if t.DoneIf == nil || (state != runmodel.Pending && state != runmodel.Cancelled && state != runmodel.Blocked) {
		return nil
	}
	a := runmodel.ProbedAttempt(atts)
	if a == nil || a.Outcome != executor.OutcomeUnknown || a.Probe == nil || !a.Probe.RetryGranted {
		return nil
	}
	return a
}

// withGrant is the attempt's probe record with the grant set or cleared,
// for the transition that changes it.
func withGrant(a *runmodel.AttemptRecord, granted bool) *runmodel.AttemptProbe {
	rec := *a.Probe
	rec.RetryGranted = granted
	return &runmodel.AttemptProbe{N: a.N, Record: rec}
}

// newProbeID is the identifier of one physical start of a probe. It names
// the probe's log files, so no two starts share them, whether or not an
// earlier probe's result was ever stored.
func newProbeID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func probeLogPaths(runID, taskID string, attempt int, id string) (stdout, stderr string) {
	base := filepath.Join("runs", runID, "logs", fmt.Sprintf("%s.%d.done-if.%s", taskID, attempt, id))
	return base + ".stdout.log", base + ".stderr.log"
}

// probeResult maps how a probe's command ended to its result and, for an
// undetermined one, the reason. Only exit status 1 means "I looked and the
// effect is not there": a probe that failed to look (any other status, a
// signal, a timeout, a start error, a cancellation) has not seen that the
// effect is absent.
func probeResult(res executor.Result) (result, reason string) {
	switch res.Outcome {
	case executor.OutcomeSucceeded:
		return runmodel.ProbeDone, ""
	case executor.OutcomeFailed:
		switch {
		case res.ExitCode == nil:
			return runmodel.ProbeUndetermined, "failed without an exit status"
		case *res.ExitCode == 1:
			return runmodel.ProbeNotDone, ""
		case *res.ExitCode < 0:
			return runmodel.ProbeUndetermined, "killed by signal"
		}
		return runmodel.ProbeUndetermined, fmt.Sprintf("exit %d", *res.ExitCode)
	case executor.OutcomeTimeout:
		return runmodel.ProbeUndetermined, "timed out"
	case executor.OutcomeCancelled:
		return runmodel.ProbeUndetermined, "cancelled"
	}
	if res.Error != "" {
		return runmodel.ProbeUndetermined, res.Error
	}
	return runmodel.ProbeUndetermined, string(res.Outcome)
}

// skippedProbe is the record of a probe that was not run because processes
// of its attempt may still be running: undetermined, with no process and no
// log files.
func skippedProbe(t workflow.Task, id string, now time.Time) runmodel.ProbeRecord {
	return runmodel.ProbeRecord{ID: id, Command: t.DoneIf.Command, Result: runmodel.ProbeUndetermined, Error: ProbeSkippedLive,
		StartedAt: now, FinishedAt: now}
}

// probeDetail is the payload of a probe's event: the attempt and the
// record.
func probeDetail(n int, rec runmodel.ProbeRecord) map[string]any {
	return map[string]any{"attempt": n, "probe": rec.Payload()}
}

// outcomeOf is what a resume reports about a stored probe record.
func outcomeOf(taskID string, n int, rec runmodel.ProbeRecord) ProbeOutcome {
	return ProbeOutcome{Task: taskID, Attempt: n, Result: rec.Result, Reason: rec.Error, Skipped: rec.Error == ProbeSkippedLive}
}
