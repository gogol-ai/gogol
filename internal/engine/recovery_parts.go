package engine

import (
	"context"
	"log/slog"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// The parts of a resume that keep nothing of it: each is asked about a
// run and answers from the store, the repository or the operating system.
// The resumer holds what a resume has found and decided so far, and its
// methods are the steps that change that.

// orphanCheck finds the process groups a crashed orchestrator left
// running and, where a resume may, stops them.
type orphanCheck struct {
	store    AttemptReader
	procs    Processes
	stateDir string
	log      *slog.Logger
}

// decider checks an operator's decisions on assumptions against the run
// and its tree, and stores them.
type decider struct {
	store    deciderStore
	repo     deciderRepo
	stateDir string
	log      *slog.Logger
	clock    Clock
	anchors  *anchorer
	orphans  *orphanCheck
}

// deciderStore is what deciding assumptions reads and writes.
type deciderStore interface {
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error)
	DecideAssumptions(ctx context.Context, batch []runmodel.AssumptionDecisions) error
}

// deciderRepo is what comparing a tree with the anchor of a decided
// attempt needs.
type deciderRepo interface {
	snapshotLoader
	CheckWorkTree(ctx context.Context, workDir string) error
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
}

// driftReader reads the run's tree as its expected tree records it, for a
// run failed by a drift halt.
type driftReader struct {
	repo     treeRepo
	stateDir string
}

// treeRepo is what reading that tree needs.
type treeRepo interface {
	Excluder(workDir, stateDir string) func(string) bool
	Head(ctx context.Context, root, branch string) (string, error)
	Prefix(ctx context.Context, dir string) (string, error)
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	TreeDiff(ctx context.Context, dir, commit, prefix string, snap *snapshot.Snapshot, skip func(string) bool) ([]string, error)
}

// salvager compares the working tree with what an interrupted attempt
// saved of it (the snapshot of its guard, the tree its reviewer was
// given) and puts back what must not have changed.
type salvager struct {
	repo     salvageRepo
	stateDir string
	clock    Clock
}

// salvageRepo is what reading and putting back a saved tree needs.
type salvageRepo interface {
	Compare(ctx context.Context, workDir, stateDir, dir string, rules snapshot.Rules) ([]snapshot.Violation, error)
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
	LoadSnapshotDir(dir string) (*snapshot.Snapshot, error)
	Revert(ctx context.Context, workDir, stateDir string, snap *snapshot.Snapshot, source func(p string) string) ([]snapshot.Violation, error)
}

// prober runs a done_if probe.
type prober struct {
	checks   Executor
	clock    Clock
	requests *requester
}

// resumeParts are those parts, built for one resume.
type resumeParts struct {
	orphans     *orphanCheck
	assumptions *decider
	tree        *driftReader
	salvage     *salvager
	prober      *prober
}

func (e *Engine) resumeParts(p runParts) resumeParts {
	oc := &orphanCheck{store: e.store, procs: e.procs, stateDir: e.stateDir, log: e.log}
	return resumeParts{
		orphans: oc,
		assumptions: &decider{store: e.store, repo: e.repo, stateDir: e.stateDir, log: e.log, clock: e.clock,
			anchors: p.anchors, orphans: oc},
		tree:    &driftReader{repo: e.repo, stateDir: e.stateDir},
		salvage: &salvager{repo: e.repo, stateDir: e.stateDir, clock: e.clock},
		prober:  &prober{checks: e.checks, clock: e.clock, requests: p.requests},
	}
}
