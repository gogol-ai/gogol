//go:build unix

package cli

import (
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor/agent"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// executorSettings are what a command gives the executors it builds.
type executorSettings struct {
	// replay, if set, serves every recorded attempt from a cassette.
	replay agent.Replayer
}

// implementation is how one executor type is built and what the engine
// uses it for besides running that type's tasks.
type implementation struct {
	// name is the executor type, as a task's executor names it.
	name  string
	build func(executorSettings) engine.Executor
	// checks: it also runs the commands gogol runs itself (checks, done_if
	// probes, lane checks, notify commands).
	checks bool
	// reviews: it also runs the independent reviews of tasks.
	reviews bool
}

// implementations are the executor types this build can run: one row for
// each type workflow declares the capabilities of. A new type is a row
// here; nothing else in cli names it.
var implementations = []implementation{
	{
		name:   workflow.ExecutorShell,
		build:  func(executorSettings) engine.Executor { return &shell.Executor{} },
		checks: true,
	},
	{
		name:    workflow.ExecutorAgent,
		build:   func(s executorSettings) engine.Executor { return &agent.Executor{Replay: s.replay} },
		reviews: true,
	},
}

// builtExecutors are the executors of one engine.
type builtExecutors struct {
	// byType are the task executors, by executor type.
	byType map[string]engine.Executor
	// checks and reviewer are the executors of the rows that take those
	// roles: nil when no row does.
	checks, reviewer engine.Executor
}

// buildExecutors builds each row of impls once, so that a type's tasks and
// the role its row takes share one executor.
func buildExecutors(impls []implementation, s executorSettings) builtExecutors {
	b := builtExecutors{byType: make(map[string]engine.Executor, len(impls))}
	for _, im := range impls {
		ex := im.build(s)
		b.byType[im.name] = ex
		if im.checks {
			b.checks = ex
		}
		if im.reviews {
			b.reviewer = ex
		}
	}
	return b
}

// checksExecutor is the executor of the row that runs gogol's own
// commands, for the commands that re-run a run's checks without an engine
// (verify, land, push).
func checksExecutor() engine.Executor {
	return buildExecutors(implementations, executorSettings{}).checks
}
