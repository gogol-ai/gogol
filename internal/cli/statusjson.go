//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

type statusReport struct {
	SchemaVersion      int                `json:"schema_version"`
	RunID              string             `json:"run_id"`
	Workflow           string             `json:"workflow"`
	Status             runmodel.RunStatus `json:"status"`
	StartedAt          time.Time          `json:"started_at"`
	FinishedAt         *time.Time         `json:"finished_at,omitempty"`
	OrchestratorActive *bool              `json:"orchestrator_active,omitempty"`
	Replayed           bool               `json:"replayed"`
	Journal            statusJournal      `json:"journal"`
	// Setup is the last setup of the run's own worktree (execution.setup);
	// absent when none was journaled.
	Setup *statusSetup `json:"setup,omitempty"`
	// Worktree, Cost and Budget are optional fields of version 1: absent
	// for a run without a worktree, without an agent task, without limits.
	Worktree *statusWorktree `json:"worktree,omitempty"`
	Cost     *statusCost     `json:"cost,omitempty"`
	Budget   *statusBudget   `json:"budget,omitempty"`
	Tasks    []statusTask    `json:"tasks"`
}

type statusWorktree struct {
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	BaseCommit string `json:"base_commit"`
}

// statusCost is what the run's agent tasks spent, as gogol report sums it.
type statusCost struct {
	// USD is the sum of the known and estimated costs; LowerBound: some
	// attempt or review reported none, so the spend is at least USD;
	// Estimated: some cost is estimated from execution.token_prices.
	USD        float64 `json:"usd"`
	LowerBound bool    `json:"lower_bound,omitempty"`
	Estimated  bool    `json:"estimated,omitempty"`
	// Text and Tokens are the report's Total and Tokens lines.
	Text   string `json:"text"`
	Tokens string `json:"tokens,omitempty"`
}

// statusBudget is the run budget (its effective limits) and what counts
// against it, as gogol report's Budget line.
type statusBudget struct {
	LimitUSD        float64 `json:"limit_usd,omitempty"`
	SpentUSD        float64 `json:"spent_usd"`
	SpentLowerBound bool    `json:"spent_lower_bound,omitempty"`
	ReservedUSD     float64 `json:"reserved_usd"`
	LimitAgentRuns  int     `json:"limit_agent_runs,omitempty"`
	AgentRuns       int     `json:"agent_runs"`
	Text            string  `json:"text"`
}

type statusJournal struct {
	Events          int    `json:"events"`
	UnchainedEvents int    `json:"unchained_events"`
	Head            string `json:"head"`
}

type statusTask struct {
	ID          string             `json:"id"`
	State       runmodel.TaskState `json:"state"`
	Attempts    int                `json:"attempts"`
	LastAttempt *statusAttempt     `json:"last_attempt,omitempty"`
	BlockedBy   []string           `json:"blocked_by,omitempty"`
	NextRetryAt *time.Time         `json:"next_retry_at,omitempty"`
	Decision    *statusDecision    `json:"decision,omitempty"`
	Refusal     *statusRefusal     `json:"refusal,omitempty"`
	Probe       *statusProbe       `json:"probe,omitempty"`
	Adopted     bool               `json:"adopted,omitempty"`
	// Cost is an agent task's cost per attempt, as gogol report's Cost
	// column (optional in version 1).
	Cost string `json:"cost,omitempty"`
}

type statusRefusal struct {
	Kind        string  `json:"kind"`
	LimitUSD    float64 `json:"limit_usd,omitempty"`
	SpentUSD    float64 `json:"spent_usd,omitempty"`
	ReservedUSD float64 `json:"reserved_usd,omitempty"`
	NeededUSD   float64 `json:"needed_usd,omitempty"`
	ExcessUSD   float64 `json:"excess_usd,omitempty"`
	Limit       int     `json:"limit,omitempty"`
	Used        int     `json:"used,omitempty"`
	Needed      int     `json:"needed,omitempty"`
}

type statusProbe struct {
	Attempt int    `json:"attempt"`
	Result  string `json:"result"`
	Reason  string `json:"reason"`
}

type statusAttempt struct {
	Number        int                 `json:"number"`
	Iteration     int                 `json:"iteration"`
	StartedAt     time.Time           `json:"started_at"`
	FinishedAt    *time.Time          `json:"finished_at,omitempty"`
	Outcome       executor.Outcome    `json:"outcome,omitempty"`
	ExitCode      *int                `json:"exit_code,omitempty"`
	Error         string              `json:"error,omitempty"`
	ErrorClass    executor.ErrorClass `json:"error_class,omitempty"`
	Verdict       runmodel.Verdict    `json:"verdict,omitempty"`
	VerdictReason string              `json:"verdict_reason,omitempty"`
	Checks        []statusCheck       `json:"checks"`
	// Review is the attempt's review (optional in version 1); its logs are
	// review/stdout and review/stderr.
	Review *statusReview `json:"review,omitempty"`
}

type statusReview struct {
	Runner     string              `json:"runner,omitempty"`
	Model      string              `json:"model,omitempty"`
	Outcome    executor.Outcome    `json:"outcome,omitempty"`
	ExitCode   *int                `json:"exit_code,omitempty"`
	Error      string              `json:"error,omitempty"`
	ErrorClass executor.ErrorClass `json:"error_class,omitempty"`
	// Verdict is empty when the reviewer did not finish.
	Verdict    runmodel.Verdict `json:"verdict,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Violations int              `json:"violations,omitempty"`
}

type statusCheck struct {
	Name     string           `json:"name"`
	Outcome  executor.Outcome `json:"outcome"`
	ExitCode *int             `json:"exit_code,omitempty"`
	Error    string           `json:"error,omitempty"`
}

type statusDecision struct {
	Cause       string             `json:"cause"`
	Reason      string             `json:"reason"`
	Actions     []string           `json:"actions"`
	Assumptions []statusAssumption `json:"assumptions,omitempty"`
}

type statusAssumption struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Impact   string `json:"impact"`
}

func (e *env) printStatusJSON(ctx context.Context, s runReader, stateDir, runID string) int {
	report, err := buildStatus(ctx, s, stateDir, runID)
	if err != nil {
		return e.fail("%v", err)
	}
	if err := json.NewEncoder(e.stdout).Encode(report); err != nil {
		return e.fail("write JSON status: %v", err)
	}
	return ExitOK
}

// buildStatus is the JSON status of a run (schema version 1), read from one
// snapshot of the database. gogol status --json and the console's API
// encode the same value.
func buildStatus(ctx context.Context, s runReader, stateDir, runID string) (statusReport, error) {
	records, err := s.ReadStatus(ctx, runID)
	if err != nil {
		return statusReport{}, err
	}
	run := records.Run
	var wf workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &wf); err != nil {
		return statusReport{}, fmt.Errorf("decode workflow snapshot: %w", err)
	}
	report := statusReport{
		SchemaVersion: 1,
		RunID:         run.ID, Workflow: run.Name, Status: run.Status,
		StartedAt: run.CreatedAt, FinishedAt: run.FinishedAt,
		Replayed: run.Replay != nil,
		Journal:  statusJournal{Events: records.JournalEvents, UnchainedEvents: records.JournalOld, Head: records.JournalHead},
		Tasks:    make([]statusTask, 0, len(records.Tasks)),
	}
	if wf.Setup != nil && run.Worktree != nil {
		// Read after the snapshot above: a setup that ends in between
		// shows with a run status from just before it.
		evs, err := s.Events(ctx, runID)
		if err != nil {
			return statusReport{}, err
		}
		report.Setup = jsonSetup(evs)
	}
	if run.Status == runmodel.RunRunning {
		report.OrchestratorActive = new(rundir.IsOwned(stateDir, run.ID))
	}
	if wt := run.Worktree; wt != nil {
		report.Worktree = &statusWorktree{Path: wt.Root, Branch: wt.Branch, BaseCommit: wt.BaseCommit}
	}
	// Cost and budget as gogol report sums them: over the agent tasks.
	var total costTotal
	agentAtts := map[string][]runmodel.AttemptRecord{}
	taskCost := map[string]string{}
	for _, def := range wf.Tasks {
		if !def.Caps().Metered {
			continue
		}
		for _, record := range records.Tasks {
			if record.Task.TaskID == def.ID {
				agentAtts[def.ID] = record.Attempts
				taskCost[def.ID] = total.add(record.Attempts)
			}
		}
	}
	if len(agentAtts) > 0 {
		report.Cost = &statusCost{USD: total.sum, LowerBound: total.unknown, Estimated: total.estimated, Text: total.String(), Tokens: total.tokens.String()}
	}
	limits, used := engine.EffectiveLimits(run, &wf), engine.BudgetFrom(&wf, agentAtts)
	if line := budgetLine(limits, used); line != "" {
		report.Budget = &statusBudget{
			LimitUSD: limits.SpendUSD, SpentUSD: used.Spent(), SpentLowerBound: used.Unknown(), ReservedUSD: used.Reserved(),
			LimitAgentRuns: limits.AgentRuns, AgentRuns: used.AgentRuns(), Text: line,
		}
	}
	states := make(map[string]runmodel.TaskState, len(records.Tasks))
	for _, record := range records.Tasks {
		states[record.Task.TaskID] = record.Task.State
	}
	for _, record := range records.Tasks {
		t := record.Task
		def, _ := wf.Task(t.TaskID)
		task := statusTask{
			ID: t.TaskID, State: t.State, Attempts: t.Attempts, NextRetryAt: t.NextRetryAt,
			LastAttempt: statusLastAttempt(record),
			Decision:    taskDecision(record, def, report.Replayed),
			Refusal:     (*statusRefusal)(t.Refusal),
			Cost:        taskCost[t.TaskID],
		}
		if a := record.ProbedAttempt; def.DoneIf != nil && a != nil {
			task.Probe = &statusProbe{Attempt: a.N, Result: a.Probe.Result, Reason: probeText(*a.Probe)}
			task.Adopted = t.State == runmodel.Succeeded && probeAdopted(a)
		}
		if t.State == runmodel.Blocked {
			task.BlockedBy = blockingDependencies(def, states)
		}
		report.Tasks = append(report.Tasks, task)
	}
	return report, nil
}

func blockingDependencies(def workflow.Task, states map[string]runmodel.TaskState) []string {
	var blocked []string
	for _, id := range def.DependsOn {
		switch states[id] {
		case runmodel.Failed, runmodel.Blocked, runmodel.Cancelled:
			blocked = append(blocked, id)
		}
	}
	return blocked
}

func statusLastAttempt(record runmodel.TaskStatusRecords) *statusAttempt {
	a := record.LastAttempt
	if a == nil {
		return nil
	}
	out := &statusAttempt{
		Number: a.N, Iteration: a.Iteration, StartedAt: a.StartedAt, FinishedAt: a.FinishedAt,
		Outcome: a.Outcome, ExitCode: a.ExitCode, Error: a.Error, ErrorClass: a.ErrorClass,
		Verdict: a.Verdict, VerdictReason: a.VerdictReason,
		Checks: make([]statusCheck, 0, len(record.Checks)),
	}
	for _, c := range record.Checks {
		out.Checks = append(out.Checks, statusCheck{Name: c.Name, Outcome: c.Outcome, ExitCode: c.ExitCode, Error: c.Error})
	}
	if r := a.Review; r != nil {
		out.Review = &statusReview{Runner: r.Runner, Model: r.Model, Outcome: r.Outcome, ExitCode: r.ExitCode, Error: r.Error,
			ErrorClass: r.ErrorClass, Verdict: r.Verdict, Reason: r.Reason, Violations: len(r.Violations)}
	}
	return out
}

func taskDecision(record runmodel.TaskStatusRecords, def workflow.Task, replayed bool) *statusDecision {
	switch record.Task.State {
	case runmodel.Interrupted:
		d := &statusDecision{Cause: "interrupted", Reason: "outcome unknown", Actions: []string{}}
		if !replayed {
			d.Actions = append(d.Actions, "retry", "fail")
		}
		return d
	case runmodel.NeedsHuman:
		d := &statusDecision{Cause: "needs_human", Reason: "operator decision required", Actions: []string{}}
		a := record.LastAttempt
		if a != nil {
			if a.WaitCause != "" {
				d.Cause = a.WaitCause
			}
			d.Reason = waitingReason(*a)
			if a.WaitCause == runmodel.WaitAssumptions {
				d.Reason = "waiting for decisions on reported assumptions"
				for _, item := range openAssumptions(record.Assumptions, a.N) {
					d.Assumptions = append(d.Assumptions, statusAssumption{
						ID: item.ID, Source: item.Source, Decision: item.Decision, Reason: item.Reason, Impact: item.Impact,
					})
				}
			}
		}
		if !replayed {
			d.Actions = append(d.Actions, "retry", "reject")
			if len(d.Assumptions) != 0 {
				d.Actions = append(d.Actions, "assumption-decisions")
			} else if !def.UnderAssumptionApproval() {
				d.Actions = append(d.Actions, "approve")
			}
		}
		return d
	default:
		return nil
	}
}
