package workflow

import "strings"

// Capabilities are what an executor type does, as the engine, validation,
// reports and the cassette ask it: they ask these, never the executor's
// name, so that an executor type is added by declaring its capabilities
// here and registering its implementation (cli), not by editing every
// place that treats tasks differently.
type Capabilities struct {
	// Runner: the task's program is an agent CLI named by a runner and
	// given a prompt file (runner, prompt_file, model, effort and the
	// other agent keys), never a command. Its runner is resolved and
	// checked (runner.Prepare, doctor), and it acts on its own judgement
	// in the working directory.
	Runner bool
	// Metered: a provider meters its attempts. They report a cost, count
	// against the run budget and the live spend stop (max_budget_usd,
	// max_spend_usd), may wait on rate limits (max_rate_limit_wait), and
	// reports sum their cost.
	Metered bool
	// Session: an attempt runs in a session of its own. A new session is
	// told about the task's earlier attempts, and an iteration can continue
	// the previous one's session (followup_prompt).
	Session bool
	// Verdict: the reply can end with a verdict line (verdict), which also
	// carries the result, the reported assumptions (assumption_approval)
	// and what a reviewer judges (review). Without it the exit status is
	// the verdict and the result is the last line of standard output.
	Verdict bool
	// Sandboxed: execution.sandbox confines the attempt, unless its runner
	// confines itself.
	Sandboxed bool
	// Stall: the attempt streams activity, so stall_timeout can tell a
	// stalled one from a busy one.
	Stall bool
	// Rollback: an interrupted retry_safe attempt can be rolled back to
	// the tree it started from before it is retried.
	Rollback bool
	// Lanes: the task can run in a lane of its own (isolation: worktree).
	Lanes bool
	// Replay: attempts are recorded into a cassette and replayed from one.
	Replay bool
	// DoneIf: an interrupted task can be adopted by a probe (done_if)
	// instead of running again.
	DoneIf bool
}

// executors are the supported executor types, in the order messages name
// them, with their capabilities.
var executors = []struct {
	name string
	caps Capabilities
}{
	{ExecutorShell, Capabilities{DoneIf: true}},
	{ExecutorAgent, Capabilities{Runner: true, Metered: true, Session: true, Verdict: true,
		Sandboxed: true, Stall: true, Rollback: true, Lanes: true, Replay: true}},
}

// ExecutorCapabilities returns the capabilities of the executor type name;
// ok is false for an unknown one, whose capabilities are all off.
func ExecutorCapabilities(name string) (c Capabilities, ok bool) {
	for _, x := range executors {
		if x.name == name {
			return x.caps, true
		}
	}
	return Capabilities{}, false
}

// Executors returns the names of the supported executor types.
func Executors() []string {
	out := make([]string, len(executors))
	for i, x := range executors {
		out[i] = x.name
	}
	return out
}

// executorList names the supported executor types for a message: "shell
// or agent".
func executorList() string {
	names := Executors()
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// Caps returns the capabilities of t's executor type: all off for an
// executor type this build does not know.
func (t Task) Caps() Capabilities {
	c, _ := ExecutorCapabilities(t.Executor)
	return c
}
