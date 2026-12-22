package engine

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// SetAttemptHook sets the function called at each point of an attempt's
// end and of its completion by resume ("attempt:anchored:<task>",
// "attempt:prepared:<task>", ...); nil removes it.
func SetAttemptHook(fn func(point string)) { testAttemptHook = fn }

// SetLandHook sets the function Land calls at its named stages
// ("before-commit", "before-fast-forward", "before-record"); nil removes it.
func SetLandHook(fn func(stage string)) { landHook = fn }

// SetRollbackHook sets the function a rollback calls at its stages
// ("evidence": after changes.json, before any restore; "restored": after
// the restore, before the hash check and the event); when it returns true
// the rollback stops there, as if gogol had died. nil removes it.
func SetRollbackHook(fn func(stage string) bool) { rollbackHook = fn }

// RollbackForTest runs the rollback of attempt from before attempt.
func (e *Engine) RollbackForTest(ctx context.Context, runID, workDir string, t workflow.Task, attempt, from int) (*runmodel.RollbackRecord, string) {
	return e.rollbacks().rollback(ctx, runID, workDir, t, attempt, from, false)
}

// SetPushHook sets the function Push calls at its named stages
// ("before-verify", "after-verify", "before-transfer", "before-record");
// nil removes it.
func SetPushHook(fn func(stage string)) { pushHook = fn }

// MetersMade is the number of agent attempts given the live spend stop's
// figures.
func (e *Engine) MetersMade() int64 { return e.metersMade.Load() }

// SetNotifyJournalGrace sets how long the notifier may use the journal after
// its drain budget, and returns the previous value (0: the default).
func SetNotifyJournalGrace(d time.Duration) time.Duration {
	old := notifyTuning.journalGrace
	notifyTuning.journalGrace = d
	return old
}

// SetNotifyBatch sets how many events one read of the notifier takes in,
// and returns the previous value (0: the default).
func SetNotifyBatch(n int) int {
	old := notifyTuning.batch
	notifyTuning.batch = n
	return old
}

// SetLocalCollaborators sets the collaborators of this machine that the
// engine's own test files use (package adapters/local).
func SetLocalCollaborators(f func() Collaborators) { localCollaborators = f }

// What a test replaces of an engine that New made whole. No command does:
// it names every part when it makes the engine.

func (e *Engine) UseRepository(r Repository)     { e.repo = r }
func (e *Engine) UseForges(f Forges)             { e.forges = f }
func (e *Engine) UseProcesses(p Processes)       { e.procs = p }
func (e *Engine) UseSetupCommand(c SetupCommand) { e.setupCmd = c }
func (e *Engine) UseRunners(r Runners)           { e.runners = r }
func (e *Engine) UseSandboxCheck(c SandboxCheck) { e.sandbox = c }

// SetClock makes the engine use c instead of the real clock. It must be
// called before the engine runs anything.
func (e *Engine) SetClock(c Clock) { e.clock = c }
