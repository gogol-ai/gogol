package engine

import (
	"context"
	"log/slog"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// runParts is what an orchestration and a resume both use of the engine
// besides its store and repository: where state is kept, the log and the
// clock, and the parts that do one thing each. A coordinator and a resumer
// embed it and hold no reference to the engine; e.runParts() builds it.
type runParts struct {
	stateDir string
	log      *slog.Logger
	clock    Clock
	// requests builds what an attempt is given; hist tells it of the
	// earlier ones; worker does its work; anchors saves and commits the
	// judged tree; rollbacks puts a tree back; setups prepares checkouts.
	requests  *requester
	hist      historian
	worker    *worker
	anchors   *anchorer
	rollbacks *rollbacker
	setups    *setupRunner
}

func (e *Engine) runParts() runParts {
	return runParts{stateDir: e.stateDir, log: e.log, clock: e.clock, requests: e.requester(), hist: e.history(),
		worker: e.worker(), anchors: e.anchors(), rollbacks: e.rollbacks(), setups: e.setups()}
}

// coordStore is what an orchestration itself reads and records: the
// attempts it completes from their judgement, the assumptions of a task it
// starts, the journal, and the changes of the run, its tasks and their
// attempts, a lane's start and end with them. What integrating the lanes
// records goes through laneStore.
type coordStore interface {
	Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error)
	OpenAttempts(ctx context.Context, runID string) ([]runmodel.AttemptRecord, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
	SetRunStatus(ctx context.Context, runID string, status runmodel.RunStatus, at time.Time) error
	Transition(ctx context.Context, t runmodel.Transition) (int64, error)
	SetAttemptProcess(ctx context.Context, attemptID int64, pgid int, start, marker string) error
	RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error
	RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error)
}

// coordRepo is what an orchestration itself reads and changes of the
// repository: the ref store, the tree a recovered judgement is compared
// with, and the move of the run's branch to a prepared commit.
type coordRepo interface {
	snapshotLoader
	EligibilityRepository
	Excluder(workDir, stateDir string) func(string) bool
	Prefix(ctx context.Context, dir string) (string, error)
	Publish(ctx context.Context, root, branch string, p gitmodel.Prepared, reflog string) error
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	TreeDiff(ctx context.Context, dir, commit, prefix string, snap *snapshot.Snapshot, skip func(string) bool) ([]string, error)
}

// resumeStore is what a resume itself reads and records before it
// orchestrates: the run, its tasks and attempts, the journal, and what the
// reconciliation, the probes and the operator's decisions change. Decisions
// on assumptions and rollbacks are stored by their own parts (deciderStore,
// rollbackStore).
type resumeStore interface {
	RunReader
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	OpenAttempts(ctx context.Context, runID string) ([]runmodel.AttemptRecord, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
	JournalHead(ctx context.Context, runID string) (seq int64, head string, err error)
	SetRunStatus(ctx context.Context, runID string, status runmodel.RunStatus, at time.Time) error
	SetRunLimits(ctx context.Context, runID string, spend *float64, agentRuns *int, detail map[string]any, at time.Time) error
	Transition(ctx context.Context, t runmodel.Transition) (int64, error)
	RecordProbe(ctx context.Context, runID, taskID string, p runmodel.AttemptProbe, detail map[string]any, at time.Time) error
	RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error)
}

// resumeRepo is what a resume itself asks of git: whether it is new
// enough. Drift, salvage and decisions read the tree through their own
// parts (resumeParts).
type resumeRepo interface {
	GitVersionAtLeast(ctx context.Context, major, minor int) error
}

// requester builds what an attempt is given and names what it left in the
// state directory: its request, the inputs it receives, the session and
// feedback it continues from, and its log and artifact records. It holds
// only what it uses of the engine; e.requester() builds it.
type requester struct {
	store     AttemptReader
	stateDir  string
	log       *slog.Logger
	lookupEnv func(string) (string, bool)
}

func (e *Engine) requester() *requester {
	return &requester{store: e.store, stateDir: e.stateDir, log: e.log, lookupEnv: e.lookupEnv}
}
