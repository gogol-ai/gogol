package engine

import (
	"context"
	"io"
	"log/slog"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// worker does the work of one attempt, in the attempt's own goroutine: the
// task's program inside its write boundary and after its checkpoint, then
// the evidence (verdict, checks, captured outputs, the review), and the
// tree the attempt left. It decides nothing about the run and records
// nothing in the journal: the coordinator does, from what it returns. It
// holds only what it uses of the engine; e.worker() builds it.
type worker struct {
	// execs are the task executors by type; checks runs check commands
	// and reviewer the independent reviews (nil: an infrastructure error).
	execs    map[string]Executor
	checks   Executor
	reviewer Executor
	store    workerStore
	repo     workerRepo
	stateDir string
	log      *slog.Logger
	clock    Clock
	// hist renders what an attempt is told of the earlier ones; rollbacks
	// puts the tree back before an attempt that starts with a rollback.
	hist      historian
	rollbacks *rollbacker
}

// workerStore is what an attempt's review reads of the store; an attempt's
// work writes nothing to it.
type workerStore interface {
	AttemptReader
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
}

// workerRepo is what an attempt's work reads and changes of the
// repository: the write boundary's snapshots and copies, the checkpoint
// under git's locks, and the scans of the tree it left.
type workerRepo interface {
	snapshotDirLoader
	linkResolver
	copyVerifier
	Compare(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) ([]snapshot.Violation, error)
	CopyFiles(workDir, dir string, snap *snapshot.Snapshot, paths []string) error
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
	LockGit(ctx context.Context, root, branch string, owner gitmodel.LockOwner, hook func(point string)) (gitmodel.Locks, error)
	ReadBranch(ctx context.Context, root, branch string) (gitmodel.BranchState, error)
	ResetIndex(ctx context.Context, root, head, run string) error
	Revert(ctx context.Context, workDir, stateDir string, snap *snapshot.Snapshot, source func(p string) string) ([]snapshot.Violation, error)
	SaveSnapshot(snap *snapshot.Snapshot, path string) error
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	Take(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) error
	TakeAll(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) error
	WriteDiff(ctx context.Context, dir, beforeDir, afterDir string, before, after *snapshot.Snapshot, changes []snapshot.Change, w io.Writer) error
}

func (e *Engine) worker() *worker {
	return &worker{execs: e.execs, checks: e.checks, reviewer: e.reviewer, store: e.store, repo: e.repo,
		stateDir: e.stateDir, log: e.log, clock: e.clock, hist: e.history(), rollbacks: e.rollbacks()}
}
