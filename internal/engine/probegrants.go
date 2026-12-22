package engine

import "github.com/gogol-ai/gogol/internal/runmodel"

// probeGrants is what an orchestration keeps of the retries its resume
// granted after a done_if probe answered not_done: which grants
// are still unused, and which tasks an unused grant left Cancelled for the
// next resume to probe again. Only the coordinator's goroutine uses it.
type probeGrants struct {
	// granted names the tasks whose retry this resume granted after their
	// done_if probe answered not_done; nil for a new run.
	granted map[string]bool
	// awaitsProbe holds the tasks left Cancelled because an attempt on a
	// retry granted after a done_if probe did not start its program. The
	// next resume makes such a task Interrupted and probes it again, so
	// while the run is not being cancelled its dependents see it as
	// Interrupted: they wait, are not blocked, and a task with trigger rule
	// all_done does not take what depends on it for settled.
	awaitsProbe map[string]bool
}

// onGrant reports whether the next attempt of task runs on a retry
// granted after its done_if probe, not used yet.
func (g *probeGrants) onGrant(task string) bool { return g.granted[task] }

// seenAs is the state s of task as its dependents see it; cancelled: the
// run is being cancelled.
func (g *probeGrants) seenAs(task string, s runmodel.TaskState, cancelled bool) runmodel.TaskState {
	if !cancelled && s == runmodel.Cancelled && g.awaitsProbe[task] {
		return runmodel.Interrupted
	}
	return s
}

// use settles the grant of task, if any, by the end wr of its attempt and
// reports whether the attempt left it unused. A retry granted after a
// done_if probe is used once the program of an attempt may have run. An
// attempt whose program certainly did not run leaves the grant unused,
// however it ended (refused at its start, cancelled before the release,
// or a start error). The rule looks only at the result, not at whether the
// coordinator has seen the cancellation yet.
func (g *probeGrants) use(task string, wr workerResult) (unused bool) {
	switch {
	case wr.grantUnused, g.granted[task] && wr.res.NotStarted:
		return true
	case !wr.res.NotStarted:
		delete(g.granted, task)
	}
	return false
}

// leftUnused records that an attempt left the grant of task unused: the
// task is cancelled, and the next resume probes it again.
func (g *probeGrants) leftUnused(task string) { g.awaitsProbe[task] = true }
