package engine

import (
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// progress is where a task stands in its attempts and loop iterations.
// The counters are derived from stored attempts (progressFrom), never
// stored on their own. They count only counted attempts: an attempt after
// which gogol waited for a rate-limit reset is not one.
type progress struct {
	attempts     int  // counted attempts started over the whole task
	iteration    int  // iteration of the current or next attempt, 1-based
	iterAttempts int  // counted attempts started in that iteration
	limit        *int // operator limit on attempts (resume --retry), nil if none
	// unpublished: the last attempt was judged but its run commit could
	// not be published; only the operator decides.
	unpublished bool
	// pendingRollback: the last attempt is an interrupted, rollback-eligible
	// one whose rollback has no outcome.
	pendingRollback bool
}

// canRetry reports whether a transient failure or a timeout may be retried:
// within the iteration's max_attempts, or, once an operator granted
// attempts, within that limit, which replaces max_attempts.
func (p progress) canRetry(t workflow.Task) bool {
	if p.limit != nil {
		return p.attempts < *p.limit
	}
	return p.iterAttempts < t.MaxAttempts
}

// canIterate reports whether an unmet attempt may start a new iteration:
// only for a loop task with iterations left, and never beyond attempts an
// operator granted.
func (p progress) canIterate(t workflow.Task) bool {
	if p.limit != nil && p.attempts >= *p.limit {
		return false
	}
	return t.Iterations() > 1 && p.iteration < t.Iterations()
}

// progressFrom derives a task's progress from its stored attempts, in
// order. An attempt that ended unmet or schema_unmet in a loop task ends
// its iteration, so the next attempt belongs to the next one. Attempts that
// waited for a rate-limit reset are not counted.
func progressFrom(t workflow.Task, atts []runmodel.AttemptRecord, limit *int) progress {
	p := progress{attempts: countedAttempts(atts), iteration: 1, limit: limit}
	if len(atts) == 0 {
		return p
	}
	last := atts[len(atts)-1]
	p.unpublished = last.ErrorClass == executor.ClassBranchMoved || last.ErrorClass == executor.ClassCommitMissing
	p.pendingRollback = rollbackPending(last)
	p.iteration = max(last.Iteration, 1)
	for _, a := range atts {
		if max(a.Iteration, 1) == p.iteration && !a.Uncounted() {
			p.iterAttempts++
		}
	}
	if t.Iterations() > 1 && last.Outcome != "" && last.ErrorClass.EndsIteration() {
		p.iteration++
		p.iterAttempts = 0
	}
	return p
}

// afterAttempt decides the next task state once an attempt has ended, and
// whether the task goes on in a new iteration. Only failure and timeout
// are retried automatically; cancellation, infrastructure errors and
// unknown outcomes never are. An unmet or schema_unmet failure starts a
// new iteration of a loop task with iterations left, and is otherwise
// final: it is never retried within max_attempts.
func afterAttempt(t workflow.Task, p progress, o executor.Outcome, class executor.ErrorClass) (runmodel.TaskState, bool) {
	switch o {
	case executor.OutcomeSucceeded:
		return runmodel.Succeeded, false
	case executor.OutcomeCancelled:
		return runmodel.Cancelled, false
	case executor.OutcomeFailed, executor.OutcomeTimeout:
		if class.EndsIteration() {
			if p.canIterate(t) {
				return runmodel.RetryWaiting, true
			}
			return runmodel.Failed, false
		}
		// A classified failure is retried only if it is transient or a
		// stall; an unclassified one keeps the Milestone
		// 1 rule.
		if p.canRetry(t) && class.Retryable() {
			return runmodel.RetryWaiting, false
		}
	}
	return runmodel.Failed, false
}

// decide derives a task's next state from an attempt's process result and
// its evidence, and whether a new iteration starts. A process
// that did not succeed keeps the rules of afterAttempt. Otherwise success
// must be earned (a write violation overrides everything, and is never
// retried): a pass verdict and passing checks make it Succeeded, a
// fail verdict or a failing check a failure of class unmet, a result that
// failed its check one of class schema_unmet (verify set both), and a
// human, missing or invalid verdict NeedsHuman, which ends a loop.
func decide(t workflow.Task, p progress, res executor.Result, v verification) (runmodel.TaskState, bool) {
	if len(v.violations) > 0 {
		// Whatever else happened: the operator decides. Neither a
		// retry nor a new iteration, which would redo the work the same way.
		return runmodel.Failed, false
	}
	if res.Outcome != executor.OutcomeSucceeded {
		return afterAttempt(t, p, res.Outcome, res.ErrorClass)
	}
	// A review that asks for a person keeps the work's own verdict in the
	// attempt; evidenceState is shared with the anchor step.
	if s := evidenceState(res, v); s != "" {
		return s, false
	}
	if v.verdict == runmodel.VerdictPass {
		// Checks, the result or an output did not pass.
		class := res.ErrorClass
		if !class.EndsIteration() {
			class = executor.ClassUnmet
		}
		return afterAttempt(t, p, executor.OutcomeFailed, class)
	}
	return afterAttempt(t, p, executor.OutcomeFailed, executor.ClassUnmet)
}

// canAutoRetryInterrupted reports whether an interrupted task may be
// retried without an operator decision: only if it is explicitly marked
// retry_safe and has attempts left, and never after a judged attempt whose
// run commit could not be published.
func canAutoRetryInterrupted(t workflow.Task, p progress) bool {
	return t.RetrySafe && !p.unpublished && !p.pendingRollback && p.canRetry(t)
}

// countedAttempts is the number of attempts that count against
// max_attempts and an operator's grant: all but those after which gogol
// waited for a rate-limit reset and those that ended in their
// lane's setup.
func countedAttempts(atts []runmodel.AttemptRecord) int {
	n := 0
	for _, a := range atts {
		if !a.Uncounted() {
			n++
		}
	}
	return n
}
