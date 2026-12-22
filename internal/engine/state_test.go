package engine

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func TestTransitions(t *testing.T) {
	t.Parallel()
	all := []runmodel.TaskState{runmodel.Pending, runmodel.Running, runmodel.RetryWaiting, runmodel.Succeeded, runmodel.Failed, runmodel.Blocked, runmodel.Cancelled, runmodel.Interrupted, runmodel.NeedsHuman}
	allowed := map[[2]runmodel.TaskState]bool{
		{runmodel.Pending, runmodel.Running}: true, {runmodel.Pending, runmodel.Blocked}: true, {runmodel.Pending, runmodel.Cancelled}: true,
		{runmodel.Pending, runmodel.Failed}: true, {runmodel.RetryWaiting, runmodel.Failed}: true, // a refused agent attempt
		{runmodel.Running, runmodel.Succeeded}: true, {runmodel.Running, runmodel.Failed}: true, {runmodel.Running, runmodel.RetryWaiting}: true,
		{runmodel.Running, runmodel.Cancelled}: true, {runmodel.Running, runmodel.Interrupted}: true, {runmodel.Running, runmodel.NeedsHuman}: true, {runmodel.Running, runmodel.Pending}: true,
		{runmodel.RetryWaiting, runmodel.Running}: true, {runmodel.RetryWaiting, runmodel.Cancelled}: true,
		{runmodel.Interrupted, runmodel.Pending}: true, {runmodel.Interrupted, runmodel.Failed}: true,
		{runmodel.NeedsHuman, runmodel.Succeeded}: true, {runmodel.NeedsHuman, runmodel.Failed}: true, {runmodel.NeedsHuman, runmodel.Pending}: true,
		{runmodel.Failed, runmodel.Pending}: true, {runmodel.Blocked, runmodel.Pending}: true, {runmodel.Cancelled, runmodel.Pending}: true, {runmodel.Cancelled, runmodel.Failed}: true,
		// An adoption by a done_if probe, and a granted retry that never
		// started, taken back.
		{runmodel.Interrupted, runmodel.Succeeded}: true, {runmodel.Pending, runmodel.Interrupted}: true, {runmodel.Cancelled, runmodel.Interrupted}: true, {runmodel.Blocked, runmodel.Interrupted}: true,
	}
	for _, from := range all {
		for _, to := range all {
			if got := runmodel.CanTransition(from, to); got != allowed[[2]runmodel.TaskState{from, to}] {
				t.Errorf("CanTransition(%s,%s) = %v", from, to, got)
			}
		}
	}
	for _, s := range []runmodel.TaskState{runmodel.Succeeded} {
		if !s.Terminal() {
			t.Errorf("%s should be terminal", s)
		}
	}
	for _, s := range []runmodel.TaskState{runmodel.Pending, runmodel.Interrupted, runmodel.NeedsHuman, runmodel.Failed, runmodel.Blocked, runmodel.Cancelled} {
		if s.Terminal() {
			t.Errorf("%s should not be terminal (an operator can move it on)", s)
		}
	}
}

func TestAfterAttempt(t *testing.T) {
	t.Parallel()
	task := workflow.Task{MaxAttempts: 2}
	tests := []struct {
		attempt int
		o       executor.Outcome
		class   executor.ErrorClass
		want    runmodel.TaskState
	}{
		{1, executor.OutcomeSucceeded, "", runmodel.Succeeded},
		{1, executor.OutcomeFailed, "", runmodel.RetryWaiting},
		{2, executor.OutcomeFailed, "", runmodel.Failed},
		{1, executor.OutcomeTimeout, "", runmodel.RetryWaiting},
		{2, executor.OutcomeTimeout, "", runmodel.Failed},
		{1, executor.OutcomeCancelled, "", runmodel.Cancelled},
		{1, executor.OutcomeInfraError, "", runmodel.Failed},
		{1, executor.OutcomeUnknown, "", runmodel.Failed},
		// Classified failures: only transient is retried.
		{1, executor.OutcomeFailed, executor.ClassTransient, runmodel.RetryWaiting},
		{2, executor.OutcomeFailed, executor.ClassTransient, runmodel.Failed},
		{1, executor.OutcomeFailed, executor.ClassUnmet, runmodel.Failed},
		{1, executor.OutcomeFailed, executor.ClassFatal, runmodel.Failed},
		{1, executor.OutcomeFailed, executor.ClassBudget, runmodel.Failed},
		{1, executor.OutcomeFailed, executor.ClassUnknown, runmodel.Failed},
		// A stall is a timeout retried like transient.
		{1, executor.OutcomeTimeout, executor.ClassStalled, runmodel.RetryWaiting},
		{2, executor.OutcomeTimeout, executor.ClassStalled, runmodel.Failed},
	}
	for _, tc := range tests {
		// Without a loop, attempts within the iteration are all attempts.
		p := progress{attempts: tc.attempt, iteration: 1, iterAttempts: tc.attempt}
		if got, iter := afterAttempt(task, p, tc.o, tc.class); got != tc.want || iter {
			t.Errorf("afterAttempt(%d,%s,%q) = %s, %v, want %s", tc.attempt, tc.o, tc.class, got, iter, tc.want)
		}
	}
}

func TestAfterAttemptInLoop(t *testing.T) {
	t.Parallel()
	task := workflow.Task{MaxAttempts: 2, MaxIterations: 3}
	limit := func(n int) *int { return &n }
	tests := []struct {
		name    string
		p       progress
		o       executor.Outcome
		class   executor.ErrorClass
		want    runmodel.TaskState
		iterate bool
	}{
		{"unmet starts the next iteration", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassUnmet, runmodel.RetryWaiting, true},
		{"unmet after retries in the iteration", progress{attempts: 4, iteration: 2, iterAttempts: 2}, executor.OutcomeFailed, executor.ClassUnmet, runmodel.RetryWaiting, true},
		{"unmet in the last iteration", progress{attempts: 3, iteration: 3, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassUnmet, runmodel.Failed, false},
		{"transient counted per iteration", progress{attempts: 3, iteration: 2, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassTransient, runmodel.RetryWaiting, false},
		{"transient with the iteration's attempts used", progress{attempts: 3, iteration: 2, iterAttempts: 2}, executor.OutcomeFailed, executor.ClassTransient, runmodel.Failed, false},
		{"timeout counted per iteration", progress{attempts: 5, iteration: 3, iterAttempts: 1}, executor.OutcomeTimeout, "", runmodel.RetryWaiting, false},
		{"fatal ends the loop", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassFatal, runmodel.Failed, false},
		{"budget ends the loop", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassBudget, runmodel.Failed, false},
		{"unknown class ends the loop", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassUnknown, runmodel.Failed, false},
		{"infra error ends the loop", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeInfraError, "", runmodel.Failed, false},
		{"cancellation", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeCancelled, "", runmodel.Cancelled, false},
		{"schema_unmet starts the next iteration", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassSchemaUnmet, runmodel.RetryWaiting, true},
		{"schema_unmet in the last iteration", progress{attempts: 3, iteration: 3, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassSchemaUnmet, runmodel.Failed, false},
		{"violation ends the loop", progress{attempts: 1, iteration: 1, iterAttempts: 1}, executor.OutcomeFailed, executor.ClassViolation, runmodel.Failed, false},
		// An operator granted one attempt (resume --retry): nothing automatic follows.
		{"granted attempt unmet", progress{attempts: 2, iteration: 1, iterAttempts: 2, limit: limit(2)}, executor.OutcomeFailed, executor.ClassUnmet, runmodel.Failed, false},
		{"granted attempt transient", progress{attempts: 2, iteration: 2, iterAttempts: 1, limit: limit(2)}, executor.OutcomeFailed, executor.ClassTransient, runmodel.Failed, false},
		// A stall keeps the iteration and is retried within it.
		{"stall keeps the iteration", progress{attempts: 2, iteration: 2, iterAttempts: 1}, executor.OutcomeTimeout, executor.ClassStalled, runmodel.RetryWaiting, false},
		{"stall with the iteration's attempts used", progress{attempts: 3, iteration: 2, iterAttempts: 2}, executor.OutcomeTimeout, executor.ClassStalled, runmodel.Failed, false},
		{"granted attempt after a final stall", progress{attempts: 2, iteration: 1, iterAttempts: 2, limit: limit(3)}, executor.OutcomeTimeout, executor.ClassStalled, runmodel.RetryWaiting, false},
		{"granted attempt stalls", progress{attempts: 3, iteration: 1, iterAttempts: 3, limit: limit(3)}, executor.OutcomeTimeout, executor.ClassStalled, runmodel.Failed, false},
	}
	for _, tc := range tests {
		got, iter := afterAttempt(task, tc.p, tc.o, tc.class)
		if got != tc.want || iter != tc.iterate {
			t.Errorf("%s: afterAttempt = %s, %v, want %s, %v", tc.name, got, iter, tc.want, tc.iterate)
		}
	}
}

// schema_unmet is never retried within max_attempts; in a loop it ends
// the iteration like unmet.
func TestSchemaUnmetRules(t *testing.T) {
	t.Parallel()
	plain := workflow.Task{MaxAttempts: 3, MaxIterations: 1}
	loop := workflow.Task{MaxAttempts: 3, MaxIterations: 3}
	failedAtt := func(iter int) runmodel.AttemptRecord {
		return runmodel.AttemptRecord{Iteration: iter, Outcome: executor.OutcomeSucceeded, ErrorClass: executor.ClassSchemaUnmet}
	}
	res := executor.Result{Outcome: executor.OutcomeSucceeded, ErrorClass: executor.ClassSchemaUnmet}
	v := verification{verdict: runmodel.VerdictPass, unmet: true, resultCheck: &runmodel.ResultCheck{Kind: runmodel.ResultMissing}}

	// max_attempts 3, max_iterations 1: Failed after one attempt.
	if got, iter := decide(plain, progressFrom(plain, []runmodel.AttemptRecord{{Iteration: 1}}, nil), res, v); got != runmodel.Failed || iter {
		t.Errorf("no loop: %s, %v", got, iter)
	}
	// max_iterations 3: iteration 2 starts, and its attempt belongs to it.
	if got, iter := decide(loop, progressFrom(loop, []runmodel.AttemptRecord{{Iteration: 1}}, nil), res, v); got != runmodel.RetryWaiting || !iter {
		t.Errorf("iteration 1: %s, %v", got, iter)
	}
	if p := progressFrom(loop, []runmodel.AttemptRecord{failedAtt(1)}, nil); p.iteration != 2 || p.iterAttempts != 0 {
		t.Errorf("after iteration 1: %+v", p)
	}
	// In the last iteration: Failed.
	atts := []runmodel.AttemptRecord{failedAtt(1), failedAtt(2), {Iteration: 3}}
	if got, iter := decide(loop, progressFrom(loop, atts, nil), res, v); got != runmodel.Failed || iter {
		t.Errorf("last iteration: %s, %v", got, iter)
	}
	// An operator's --retry after it: the granted attempt starts iteration 4.
	limit := 4
	if p := progressFrom(loop, []runmodel.AttemptRecord{failedAtt(1), failedAtt(2), failedAtt(3)}, &limit); p.iteration != 4 || p.iterAttempts != 0 {
		t.Errorf("after --retry: %+v", p)
	}
	// A pass verdict whose evidence failed without a class keeps unmet.
	if got, _ := decide(plain, progress{attempts: 1, iteration: 1, iterAttempts: 1},
		executor.Result{Outcome: executor.OutcomeSucceeded}, verification{verdict: runmodel.VerdictPass, unmet: true}); got != runmodel.Failed {
		t.Errorf("unmet: %s", got)
	}
}

func TestDecideHumanEndsLoop(t *testing.T) {
	t.Parallel()
	task := workflow.Task{MaxAttempts: 1, MaxIterations: 3, Executor: workflow.ExecutorAgent, Verdict: workflow.VerdictRequired}
	p := progress{attempts: 1, iteration: 1, iterAttempts: 1}
	res := executor.Result{Outcome: executor.OutcomeSucceeded}
	if got, iter := decide(task, p, res, verification{verdict: runmodel.VerdictHuman}); got != runmodel.NeedsHuman || iter {
		t.Errorf("human verdict: %s, %v", got, iter)
	}
	if got, iter := decide(task, p, res, verification{verdict: runmodel.VerdictFail}); got != runmodel.RetryWaiting || !iter {
		t.Errorf("fail verdict: %s, %v", got, iter)
	}
	failed := runmodel.CheckRecord{Outcome: executor.OutcomeFailed}
	if got, iter := decide(task, p, res, verification{verdict: runmodel.VerdictPass, checks: []runmodel.CheckRecord{failed}}); got != runmodel.RetryWaiting || !iter {
		t.Errorf("failed check: %s, %v", got, iter)
	}
	if got, iter := decide(task, p, res, verification{verdict: runmodel.VerdictPass}); got != runmodel.Succeeded || iter {
		t.Errorf("pass: %s, %v", got, iter)
	}
}

func TestProgressFrom(t *testing.T) {
	t.Parallel()
	loop := workflow.Task{MaxAttempts: 2, MaxIterations: 3}
	plain := workflow.Task{MaxAttempts: 2}
	att := func(iter int, o executor.Outcome, c executor.ErrorClass) runmodel.AttemptRecord {
		return runmodel.AttemptRecord{Iteration: iter, Outcome: o, ErrorClass: c}
	}
	unmet := att(1, executor.OutcomeFailed, executor.ClassUnmet)
	tests := []struct {
		name string
		t    workflow.Task
		atts []runmodel.AttemptRecord
		want progress
	}{
		{"no attempts", loop, nil, progress{iteration: 1}},
		{"after unmet", loop, []runmodel.AttemptRecord{unmet}, progress{attempts: 1, iteration: 2}},
		{"transient in iteration 2", loop, []runmodel.AttemptRecord{unmet, att(2, executor.OutcomeFailed, executor.ClassTransient)}, progress{attempts: 2, iteration: 2, iterAttempts: 1}},
		{"interrupted keeps its iteration", loop, []runmodel.AttemptRecord{unmet, att(2, executor.OutcomeUnknown, "")}, progress{attempts: 2, iteration: 2, iterAttempts: 1}},
		{"open attempt", loop, []runmodel.AttemptRecord{unmet, att(2, "", "")}, progress{attempts: 2, iteration: 2, iterAttempts: 1}},
		{"no loop: unmet keeps iteration 1", plain, []runmodel.AttemptRecord{unmet, att(1, executor.OutcomeFailed, "")}, progress{attempts: 2, iteration: 1, iterAttempts: 2}},
		{"stall keeps iteration 2", loop, []runmodel.AttemptRecord{unmet, att(2, executor.OutcomeTimeout, executor.ClassStalled)}, progress{attempts: 2, iteration: 2, iterAttempts: 1}},
		{"old attempts read as iteration 1", loop, []runmodel.AttemptRecord{att(0, executor.OutcomeFailed, executor.ClassTransient)}, progress{attempts: 1, iteration: 1, iterAttempts: 1}},
	}
	for _, tc := range tests {
		if got := progressFrom(tc.t, tc.atts, nil); got != tc.want {
			t.Errorf("%s: progress = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestAutoRetryInterrupted(t *testing.T) {
	t.Parallel()
	one := progress{attempts: 1, iteration: 1, iterAttempts: 1}
	two := progress{attempts: 2, iteration: 1, iterAttempts: 2}
	if canAutoRetryInterrupted(workflow.Task{MaxAttempts: 3}, one) {
		t.Error("task without retry_safe must not be retried automatically")
	}
	safe := workflow.Task{MaxAttempts: 2, RetrySafe: true}
	if !canAutoRetryInterrupted(safe, one) {
		t.Error("retry_safe task with attempts left must be retried")
	}
	if canAutoRetryInterrupted(safe, two) {
		t.Error("retry_safe task without attempts left must not be retried")
	}
	// In a loop, attempts are counted within the iteration.
	loop := workflow.Task{MaxAttempts: 2, MaxIterations: 3, RetrySafe: true}
	if !canAutoRetryInterrupted(loop, progress{attempts: 4, iteration: 3, iterAttempts: 1}) {
		t.Error("retry_safe loop task with attempts left in its iteration must be retried")
	}
}

func TestFinalStatusPrecedence(t *testing.T) {
	t.Parallel()
	w := &workflow.Workflow{Tasks: []workflow.Task{{ID: "a"}, {ID: "b"}, {ID: "c"}}}
	tests := []struct {
		a, b, c runmodel.TaskState
		want    runmodel.RunStatus
	}{
		{runmodel.Succeeded, runmodel.Succeeded, runmodel.Succeeded, runmodel.RunSucceeded},
		{runmodel.Failed, runmodel.Succeeded, runmodel.Blocked, runmodel.RunFailed},
		{runmodel.Cancelled, runmodel.Failed, runmodel.Succeeded, runmodel.RunCancelled},
		{runmodel.NeedsHuman, runmodel.Cancelled, runmodel.Failed, runmodel.RunNeedsHuman},
		{runmodel.NeedsHuman, runmodel.Pending, runmodel.Succeeded, runmodel.RunNeedsHuman}, // the pending task waits on it
		{runmodel.NeedsHuman, runmodel.Interrupted, runmodel.Succeeded, runmodel.RunInterrupted},
	}
	for _, tc := range tests {
		info := map[string]*taskInfo{"a": {state: tc.a}, "b": {state: tc.b}, "c": {state: tc.c}}
		got, _, waiting := finalStatus(w, info)
		if got != tc.want {
			t.Errorf("finalStatus(%s,%s,%s) = %s, want %s", tc.a, tc.b, tc.c, got, tc.want)
		}
		if tc.a == runmodel.NeedsHuman && (len(waiting) != 1 || waiting[0] != "a") {
			t.Errorf("waiting = %v, want [a]", waiting)
		}
	}
}

// anchor_failed: never retried, never starts an iteration, also
// in a loop with attempts and iterations left.
func TestAnchorFailedIsFinal(t *testing.T) {
	t.Parallel()
	loop := workflow.Task{ID: "a", MaxAttempts: 3, MaxIterations: 3}
	p := progress{attempts: 1, iteration: 1, iterAttempts: 1}
	res := executor.Result{Outcome: executor.OutcomeInfraError, ErrorClass: executor.ClassAnchorFailed}
	if got, iter := decide(loop, p, res, verification{verdict: runmodel.VerdictPass}); got != runmodel.Failed || iter {
		t.Errorf("decide = %s, %v; want failed without an iteration", got, iter)
	}
}

// evidenceState agrees with decide on Succeeded and NeedsHuman.
func TestEvidenceState(t *testing.T) {
	t.Parallel()
	okRes := executor.Result{Outcome: executor.OutcomeSucceeded}
	failed := runmodel.CheckRecord{Outcome: executor.OutcomeFailed}
	for _, c := range []struct {
		name string
		res  executor.Result
		v    verification
		want runmodel.TaskState
	}{
		{"pass", okRes, verification{verdict: runmodel.VerdictPass}, runmodel.Succeeded},
		{"human", okRes, verification{verdict: runmodel.VerdictHuman}, runmodel.NeedsHuman},
		{"missing verdict", okRes, verification{}, runmodel.NeedsHuman},
		{"review human", okRes, verification{verdict: runmodel.VerdictPass, reviewHuman: true}, runmodel.NeedsHuman},
		{"fail", okRes, verification{verdict: runmodel.VerdictFail}, ""},
		{"failed check", okRes, verification{verdict: runmodel.VerdictPass, checks: []runmodel.CheckRecord{failed}}, ""},
		{"unmet", okRes, verification{verdict: runmodel.VerdictPass, unmet: true}, ""},
		{"violation", okRes, verification{verdict: runmodel.VerdictPass, violations: []guard.Violation{{Path: "x"}}}, ""},
		{"process failed", executor.Result{Outcome: executor.OutcomeFailed}, verification{verdict: runmodel.VerdictPass}, ""},
	} {
		if got := evidenceState(c.res, c.v); got != c.want {
			t.Errorf("%s: evidenceState = %q, want %q", c.name, got, c.want)
		}
		task := workflow.Task{ID: "a", MaxAttempts: 1}
		if got, _ := decide(task, progress{attempts: 1, iteration: 1, iterAttempts: 1}, c.res, c.v); c.want != "" && got != c.want {
			t.Errorf("%s: decide = %s, want %s", c.name, got, c.want)
		}
	}
}
