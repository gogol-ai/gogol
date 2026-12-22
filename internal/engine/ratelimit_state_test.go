package engine

import (
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Attempts after which gogol waited for a rate-limit reset are not counted:
// max_attempts 1 stays retryable, the iteration is kept, and an
// operator's grant is not used.
func TestProgressSkipsWaitedAttempts(t *testing.T) {
	t.Parallel()
	until := time.Date(2026, 12, 11, 16, 0, 30, 0, time.UTC)
	waited := runmodel.AttemptRecord{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassRateLimited, Iteration: 2, WaitUntil: &until}
	task := workflow.Task{MaxAttempts: 1, MaxIterations: 3}

	p := progressFrom(task, []runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, ErrorClass: executor.ClassUnmet, Iteration: 1}, waited}, nil)
	if p.attempts != 1 || p.iteration != 2 || p.iterAttempts != 0 || !p.canRetry(task) {
		t.Fatalf("progress = %+v", p)
	}
	limit := 2
	p = progressFrom(task, []runmodel.AttemptRecord{{Outcome: executor.OutcomeFailed, Iteration: 2}, waited}, &limit)
	if p.attempts != 1 || !p.canRetry(task) {
		t.Fatalf("grant used by a wait: %+v", p)
	}
	if n := countedAttempts([]runmodel.AttemptRecord{waited, {}, waited, {}}); n != 2 {
		t.Fatalf("counted = %d", n)
	}
	// rate_limited is retried like transient and does not end an iteration.
	to, iterate := afterAttempt(task, progress{iteration: 2}, executor.OutcomeFailed, executor.ClassRateLimited)
	if to != runmodel.RetryWaiting || iterate {
		t.Fatalf("afterAttempt = %s %v", to, iterate)
	}
}
