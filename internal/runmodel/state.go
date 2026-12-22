package runmodel

// TaskState is the state of a task within a run.
type TaskState string

const (
	Pending      TaskState = "pending"
	Running      TaskState = "running"
	RetryWaiting TaskState = "retry_waiting"
	Succeeded    TaskState = "succeeded"
	Failed       TaskState = "failed"
	Blocked      TaskState = "blocked"
	Cancelled    TaskState = "cancelled"
	Interrupted  TaskState = "interrupted"
	// NeedsHuman waits for a person: the task's verdict was "human", missing
	// or unreadable. Only an operator decision moves it on.
	NeedsHuman TaskState = "needs_human"
)

var transitions = map[TaskState][]TaskState{
	// Failed from Pending or RetryWaiting is only for an agent attempt the
	// run budget refuses: no attempt is involved.
	//
	// Interrupted from Pending, Cancelled or Blocked is only for a task
	// with a done_if probe whose granted retry never started: the next
	// resume takes it back and probes it again. Succeeded from Interrupted
	// is only for a task adopted by its probe.
	Pending:      {Running, Blocked, Cancelled, Failed, Interrupted},
	Running:      {Succeeded, Failed, RetryWaiting, Cancelled, Interrupted, NeedsHuman, Pending}, // Pending: never started (resume)
	RetryWaiting: {Running, Cancelled, Failed},
	Interrupted:  {Pending, Failed, Succeeded},
	NeedsHuman:   {Succeeded, Failed, Pending},
	// An operator may run a failed task again (resume --retry); its
	// dependents that were blocked by it then wait again.
	Failed:  {Pending},
	Blocked: {Pending, Interrupted},
	// resume runs tasks again whose cancellation did not end the run.
	Cancelled: {Pending, Failed, Interrupted}, // Failed: an operator's --fail
}

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to TaskState) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Terminal reports whether no further transition is possible.
func (s TaskState) Terminal() bool { return len(transitions[s]) == 0 }

// RunStatus is the status of a workflow run.
type RunStatus string

const (
	RunRunning     RunStatus = "running"
	RunSucceeded   RunStatus = "succeeded"
	RunFailed      RunStatus = "failed"
	RunCancelled   RunStatus = "cancelled"
	RunInterrupted RunStatus = "interrupted" // waiting for an operator decision
	RunNeedsHuman  RunStatus = "needs_human" // waiting for a person to judge a task
)
