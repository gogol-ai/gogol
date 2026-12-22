package engine

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Store is the persistence the engine needs, in four roles. Parts of the
// engine that need less take one role, and packages outside it, or below it,
// declare their own smaller interfaces.
type Store interface {
	RunStore
	AttemptReader
	Journal
	StateWriter
}

// RunStore creates runs and reads and sets their run-level state.
type RunStore interface {
	RunReader
	CreateRun(ctx context.Context, r runmodel.NewRun) error
	// SetRunStatus updates the run status and appends a "run.<status>" event.
	SetRunStatus(ctx context.Context, runID string, status runmodel.RunStatus, at time.Time) error
	// SetRunLimits stores the limits an operator gave on resume (nil: leave
	// as is) and appends a "run.limits" event with detail, in one
	// transaction.
	SetRunLimits(ctx context.Context, runID string, spend *float64, agentRuns *int, detail map[string]any, at time.Time) error
}

// RunReader reads runs and the states of their tasks.
type RunReader interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error)
}

// AttemptReader reads what the attempts of a run recorded.
type AttemptReader interface {
	// Attempts returns the attempts of a task in order.
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	// Checks returns the checks recorded for an attempt, in order.
	Checks(ctx context.Context, attemptID int64) ([]runmodel.CheckRecord, error)
	// Outputs returns the outputs captured by an attempt, in insertion order.
	Outputs(ctx context.Context, attemptID int64) ([]runmodel.OutputRecord, error)
	// Inputs returns the inputs an attempt received, by name.
	Inputs(ctx context.Context, attemptID int64) ([]runmodel.InputRecord, error)
	// LatestOutputs returns the outputs of the task's latest attempt that
	// captured any; ok is false when no attempt did.
	LatestOutputs(ctx context.Context, runID, taskID string) (out runmodel.LatestOutputs, ok bool, err error)
	// OpenAttempts returns the attempts of the run that have no outcome yet.
	OpenAttempts(ctx context.Context, runID string) ([]runmodel.AttemptRecord, error)
	// Assumptions returns every stored assumption of a task, by attempt,
	// the worker's before the reviewer's, in the order reported.
	Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error)
	// Lanes returns the run's lanes, by task and generation.
	Lanes(ctx context.Context, runID string) ([]runmodel.LaneRecord, error)
}

// Journal reads a run's event journal and appends events that change no
// task state.
type Journal interface {
	// Events returns the run's event journal in order.
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	// EventsAfter returns the run's first limit events with a sequence
	// number above after, by ascending sequence number; every such event
	// when limit < 1. A batch shorter than limit holds every such event:
	// run notifications read the journal in batches as it grows and stop
	// at the first short one.
	EventsAfter(ctx context.Context, runID string, after int64, limit int) ([]runmodel.EventRecord, error)
	// ChainEntries returns the run's events as stored, for verifying its
	// chain: a landing's and a push's journal checks.
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
	// JournalSummary returns the run's number of events, how many of the
	// first were written before chaining, and the stored hash of the last
	// event ("" when it has none), without verifying anything.
	JournalSummary(ctx context.Context, runID string) (total, old int, head string, err error)
	// LastEvent returns the run's latest event of a type; ok is false when
	// there is none.
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
	// JournalHead returns the sequence number and hash of the run's latest
	// event (0 and "" when it has none).
	JournalHead(ctx context.Context, runID string) (seq int64, head string, err error)
	// AppendRunEvent appends a run-level event in its own transaction;
	// ErrNotFound for an unknown run (a landing).
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
	// AppendTaskEvent appends an event of a task in its own transaction,
	// chained like every event, without changing any state (a rollback);
	// ErrNotFound for an unknown run or task.
	AppendTaskEvent(ctx context.Context, runID, taskID, typ string, detail map[string]any, at time.Time) error
	// RecordSetup appends an event of a checkout's setup (execution.setup)
	// in its own transaction and returns its sequence number; taskID is
	// the lane task it belongs to, "" for the run's own worktree. An
	// EventSetupProcess or EventSetupFinished whose detail's setup_id names
	// no EventSetupStarted of the run, and a second EventSetupFinished for
	// one setup_id, are refused, changing nothing.
	RecordSetup(ctx context.Context, runID, taskID, typ string, detail map[string]any, at time.Time) (int64, error)
}

// StateWriter changes the state of tasks and their attempts, each change
// with its chained events in one transaction.
type StateWriter interface {
	// Transition applies t atomically and returns the id of the attempt
	// started by it (0 if none).
	Transition(ctx context.Context, t runmodel.Transition) (int64, error)
	// SetAttemptProcess records the process group of a started attempt. It
	// touches only the attempt's process fields, never task state.
	SetAttemptProcess(ctx context.Context, attemptID int64, pgid int, start, marker string) error
	// RecordProbe stores p as the probe record of a finished attempt and
	// appends a chained "task.probed" event with detail, in one transaction
	// and without changing the task's row.
	RecordProbe(ctx context.Context, runID, taskID string, p runmodel.AttemptProbe, detail map[string]any, at time.Time) error
	// RecordJudgement stores record as the judgement of the task's open
	// attempt n and appends a chained "task.judged" event with detail, in
	// one transaction and without changing the task's row. It
	// fails, changing nothing, when attempt n is not open or already has a
	// judgement.
	RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error
	// DecideAssumptions applies the decisions of one resume in a single
	// transaction: for each task the decided rows, its
	// task.assumptions_decided event and the transition that follows. A
	// decision on an assumption that is not open fails the whole batch.
	DecideAssumptions(ctx context.Context, batch []runmodel.AssumptionDecisions) error
	// RecordRollbackIntent stores rec as the interrupted rollback of the
	// task's finished attempt n and appends task.rollback_intent, in one
	// transaction and without changing the task's row (the
	// branch was put back after a branch_moved interruption). It fails,
	// changing nothing, when the attempt is not finished or already has a
	// rollback record. It returns the intent's sequence number.
	RecordRollbackIntent(ctx context.Context, runID, taskID string, n int, rec runmodel.RollbackRecord, at time.Time) (int64, error)
	// RecordLaneStep applies one step of a lane atomically and
	// returns the id of the attempt its transition started, if any.
	RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error)
}
