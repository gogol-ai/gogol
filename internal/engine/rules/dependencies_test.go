package rules

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func TestDependencyStatus(t *testing.T) {
	t.Parallel()
	task := workflow.Task{ID: "x", DependsOn: []string{"a", "b"}}
	tests := []struct {
		a, b runmodel.TaskState
		want DepStatus
	}{
		{runmodel.Succeeded, runmodel.Succeeded, DepsReady},
		{runmodel.Succeeded, runmodel.Running, DepsWaiting},
		{runmodel.Pending, runmodel.Succeeded, DepsWaiting},
		{runmodel.Succeeded, runmodel.Interrupted, DepsWaiting},
		{runmodel.Succeeded, runmodel.NeedsHuman, DepsWaiting},
		{runmodel.NeedsHuman, runmodel.Failed, DepsBlocked},
		{runmodel.Succeeded, runmodel.RetryWaiting, DepsWaiting},
		{runmodel.Failed, runmodel.Running, DepsBlocked},
		{runmodel.Succeeded, runmodel.Blocked, DepsBlocked},
		{runmodel.Cancelled, runmodel.Succeeded, DepsBlocked},
	}
	for _, tc := range tests {
		got := DependencyStatus(task, map[string]runmodel.TaskState{"a": tc.a, "b": tc.b}, false)
		if got != tc.want {
			t.Errorf("deps(%s,%s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	if DependencyStatus(workflow.Task{ID: "root"}, nil, false) != DepsReady {
		t.Error("task without dependencies must be ready")
	}
}

// The table of the trigger rules: one answer per rule, dependency state
// and cancellation. all_success is what it was before trigger rules.
func TestDependencyStatusByTriggerRule(t *testing.T) {
	t.Parallel()
	const (
		R = DepsReady
		B = DepsBlocked
		W = DepsWaiting
		N = DepsNever
	)
	all := []runmodel.TaskState{runmodel.Succeeded, runmodel.Failed, runmodel.Blocked, runmodel.Pending, runmodel.Running, runmodel.RetryWaiting, runmodel.NeedsHuman, runmodel.Interrupted, runmodel.Cancelled}
	want := map[runmodel.TaskState][5]DepStatus{
		// all_success (normal, cancelling), all_done (normal, cancelling),
		// always_run (normal); always_run while cancelling is checked below.
		runmodel.Succeeded:    {R, R, R, R, R},
		runmodel.Failed:       {B, B, R, R, R},
		runmodel.Blocked:      {B, B, R, R, R},
		runmodel.Pending:      {W, W, W, W, W},
		runmodel.Running:      {W, W, W, W, W},
		runmodel.RetryWaiting: {W, W, W, W, W},
		runmodel.NeedsHuman:   {W, W, W, W, W},
		runmodel.Interrupted:  {W, W, W, W, W},
		runmodel.Cancelled:    {B, B, W, W, W},
	}
	finalizing := map[runmodel.TaskState]DepStatus{
		runmodel.Succeeded: R, runmodel.Failed: R, runmodel.Blocked: R, runmodel.Pending: W, runmodel.Running: W, runmodel.RetryWaiting: W,
		runmodel.NeedsHuman: N, runmodel.Interrupted: N, runmodel.Cancelled: R,
	}
	success := workflow.Task{ID: "x", DependsOn: []string{"d"}}
	done := workflow.Task{ID: "x", DependsOn: []string{"d"}, TriggerRule: workflow.TriggerAllDone}
	always := workflow.Task{ID: "x", DependsOn: []string{"d"}, TriggerRule: workflow.TriggerAllDone, AlwaysRun: true}
	for _, s := range all {
		states := map[string]runmodel.TaskState{"d": s}
		got := [5]DepStatus{
			DependencyStatus(success, states, false), DependencyStatus(success, states, true),
			DependencyStatus(done, states, false), DependencyStatus(done, states, true),
			DependencyStatus(always, states, false),
		}
		if got != want[s] {
			t.Errorf("dependency %s: got %v, want %v", s, got, want[s])
		}
		if g := DependencyStatus(always, states, true); g != finalizing[s] {
			t.Errorf("always_run while cancelling, dependency %s: got %v, want %v", s, g, finalizing[s])
		}
	}
	// One unsettled dependency keeps all_done waiting; one that waits for an
	// operator cancels a finalizer whatever the others are.
	two := workflow.Task{ID: "x", DependsOn: []string{"d", "e"}, TriggerRule: workflow.TriggerAllDone, AlwaysRun: true}
	if g := DependencyStatus(two, map[string]runmodel.TaskState{"d": runmodel.Failed, "e": runmodel.Running}, false); g != DepsWaiting {
		t.Errorf("failed and running: %v", g)
	}
	if g := DependencyStatus(two, map[string]runmodel.TaskState{"d": runmodel.Running, "e": runmodel.NeedsHuman}, true); g != DepsNever {
		t.Errorf("running and needs_human while cancelling: %v", g)
	}
	if g := DependencyStatus(workflow.Task{ID: "x", TriggerRule: workflow.TriggerAllDone, AlwaysRun: true}, nil, true); g != DepsReady {
		t.Errorf("finalizer without dependencies: %v", g)
	}
}
