package engine

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/notify"
	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// notifyTuning changes the notifier's journal grace and batch when above
// zero; set only by tests (export_test.go).
var notifyTuning struct {
	journalGrace time.Duration
	batch        int
}

// startNotifier starts the notifications of a run whose snapshot sets
// execution.notify (package notify), and returns the function that
// delivers what is left and stops them. The caller must hold the run's
// lock, and call stop before giving it up.
func (e *Engine) startNotifier(runID, workDir string, wf *workflow.Workflow) (stop func()) {
	return notify.Start(notify.Config{
		Journal:      e.store,
		Commands:     checkCommands{ex: e.checks, now: e.clock.Now},
		Environ:      e.environ,
		StateDir:     e.stateDir,
		Log:          e.log,
		Clock:        e.clock,
		JournalGrace: notifyTuning.journalGrace,
		Batch:        notifyTuning.batch,
	}, runID, workDir, wf)
}

// checkCommands runs a notification command as the engine runs a check:
// through the executor of checks, with runCheck's handling of a missing
// executor, a panic and a missing outcome.
type checkCommands struct {
	ex  Executor
	now func() time.Time
}

func (c checkCommands) Run(ctx context.Context, chk workflow.Check, req executor.Request) executor.Result {
	return rules.RunCheck(ctx, c.ex, chk, req, c.now)
}
