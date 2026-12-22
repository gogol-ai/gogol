package rules

import (
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// DepStatus is what a task's dependencies allow.
type DepStatus int

const (
	DepsReady   DepStatus = iota // the task may start
	DepsBlocked                  // some dependency can never succeed (all_success only)
	DepsWaiting                  // otherwise
	// DepsNever: an always_run task during a cancellation whose dependency
	// waits for an operator (NeedsHuman, Interrupted) and so cannot settle
	// before the run ends; the task is cancelled.
	DepsNever
)

// DependencyStatus applies the task's trigger rule to its dependencies'
// states. all_success is ready once every dependency succeeded
// and blocked by one that failed, was blocked or cancelled. all_done is
// ready once every dependency settled (Succeeded, Failed or Blocked) and is
// never blocked: NeedsHuman, Interrupted and Cancelled may still change by
// an operator's decision or a resume, so it waits for them. cancelling is
// set while the run is being cancelled; it changes only always_run tasks,
// for which a Cancelled dependency then counts as settled and one that
// waits for an operator can never settle.
func DependencyStatus(t workflow.Task, states map[string]runmodel.TaskState, cancelling bool) DepStatus {
	if t.Rule() == workflow.TriggerAllDone {
		return settledStatus(t, states, cancelling && t.AlwaysRun)
	}
	ready := true
	for _, d := range t.DependsOn {
		switch states[d] {
		case runmodel.Succeeded:
		case runmodel.Failed, runmodel.Blocked, runmodel.Cancelled:
			return DepsBlocked
		default: // includes NeedsHuman: waiting, never blocked
			ready = false
		}
	}
	if ready {
		return DepsReady
	}
	return DepsWaiting
}

// settledStatus is DependencyStatus for trigger rule all_done; finalizing
// is set for an always_run task during a cancellation.
func settledStatus(t workflow.Task, states map[string]runmodel.TaskState, finalizing bool) DepStatus {
	ready := true
	for _, d := range t.DependsOn {
		switch states[d] {
		case runmodel.Succeeded, runmodel.Failed, runmodel.Blocked:
		case runmodel.Cancelled:
			ready = ready && finalizing
		case runmodel.NeedsHuman, runmodel.Interrupted:
			if finalizing {
				return DepsNever
			}
			ready = false
		default: // Pending, Running, RetryWaiting
			ready = false
		}
	}
	if ready {
		return DepsReady
	}
	return DepsWaiting
}

// Starts is not a stored state: PredictDownstream's mark for a task that
// starts, whose own result it does not predict.
const Starts runmodel.TaskState = "starts"

// PredictDownstream applies the trigger rules to the tasks that
// depend on task, directly or not, once task has ended in state. known are
// the final states of tasks the change did not touch. It returns, for each
// dependent task whose fate follows from these, Blocked, Pending (it waits
// for an operator's decision when the run ends) or Starts; a task whose
// fate depends on a result not predicted is left out. A run that is not
// cancelled is assumed.
func PredictDownstream(tasks []workflow.Task, task string, state runmodel.TaskState, known map[string]runmodel.TaskState) map[string]runmodel.TaskState {
	down := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, t := range tasks {
			if down[t.ID] {
				continue
			}
			for _, d := range t.DependsOn {
				if d == task || down[d] {
					down[t.ID], changed = true, true
					break
				}
			}
		}
	}
	// pred: a decided task's state; "" when its fate is not predicted.
	pred := map[string]runmodel.TaskState{task: state}
	for changed := true; changed; {
		changed = false
		for _, t := range tasks {
			if !down[t.ID] {
				continue
			}
			if _, done := pred[t.ID]; done {
				continue
			}
			deps := map[string]runmodel.TaskState{}
			undecided, unknown, blocks, awaits := false, false, false, false
			for _, d := range t.DependsOn {
				s, ok := pred[d]
				switch {
				case !ok && down[d]:
					undecided = true
					continue
				case !ok:
					s, ok = known[d]
				}
				if !ok || s == "" || s == Starts {
					unknown = true
					continue
				}
				deps[d] = s
				switch s {
				case runmodel.Failed, runmodel.Blocked, runmodel.Cancelled:
					blocks = true
				case runmodel.NeedsHuman, runmodel.Interrupted:
					awaits = true
				}
			}
			var s runmodel.TaskState
			switch {
			case t.Rule() != workflow.TriggerAllDone && blocks:
				s = runmodel.Blocked // one dependency that can never succeed is enough
			case t.Rule() == workflow.TriggerAllDone && awaits:
				s = runmodel.Pending // waits for the operator whatever the others do
			case undecided:
				continue
			case unknown:
				s = ""
			default:
				switch DependencyStatus(t, deps, false) {
				case DepsBlocked:
					s = runmodel.Blocked
				case DepsReady:
					s = Starts
				default:
					s = runmodel.Pending
				}
			}
			pred[t.ID], changed = s, true
		}
	}
	out := map[string]runmodel.TaskState{}
	for id, s := range pred {
		if id != task && s != "" {
			out[id] = s
		}
	}
	return out
}
