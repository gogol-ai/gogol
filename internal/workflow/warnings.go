package workflow

import (
	"fmt"
	"strconv"
)

// Warnings returns problems that do not make w invalid but that a person
// should know about: agent tasks whose success rests on the agent's own
// word, because they have no checks or opt out of the verdict, and settings
// that have no effect.
func Warnings(w *Workflow) []string {
	var out []string
	for _, t := range w.Tasks {
		if t.RetrySafe && t.MaxAttempts < 2 {
			out = append(out, fmt.Sprintf("task %q: retry_safe has no effect with max_attempts %d: an interrupted attempt is retried automatically only if attempts are left", t.ID, t.MaxAttempts))
		}
		if t.TriggerRule == TriggerAllDone && !t.AlwaysRun && len(t.DependsOn) == 0 {
			// always_run still has an effect: the task survives a cancellation.
			out = append(out, fmt.Sprintf("task %q: trigger_rule: %s has no effect without depends_on: the task has no dependencies to wait for", t.ID, TriggerAllDone))
		}
		// A loop on a result alone has nothing in the working directory to
		// tamper with: its schema is frozen in the snapshot.
		if t.Iterations() > 1 && len(t.Checks) > 0 && len(t.ProtectedFiles) == 0 {
			out = append(out, fmt.Sprintf("task %q: max_iterations %d without protected_files: the work can change what its checks run", t.ID, t.MaxIterations))
		}
		// The same for one pass. writes states a boundary of its own, and
		// which files a check runs is not known here.
		if t.Caps().Runner && t.Iterations() == 1 && len(t.Checks) > 0 && len(t.ProtectedFiles) == 0 && len(t.Writes) == 0 {
			out = append(out, fmt.Sprintf("task %q: checks without protected_files or writes: the agent can change what its checks run", t.ID))
		}
		if msg := RollbackWorktreeWarning(w, t); msg != "" {
			out = append(out, msg)
		}
		caps := t.Caps()
		// Whether an attempt is rollback-eligible also depends on the run
		// (worktree, sandbox, ref store); run and status say. What the
		// workflow alone fixes is said here.
		if caps.Rollback && t.RetrySafe && !t.Exclusive() && !t.Lane() {
			out = append(out, fmt.Sprintf("task %q: retry_safe agent task that does not run alone (neither guarded, reviewed, rolling back nor a lane): an interrupted attempt is retried on top of the tree it left, never rolled back", t.ID))
		}
		if caps.Verdict && t.Verdict == VerdictNone {
			out = append(out, fmt.Sprintf("task %q: verdict: none, so a successful exit counts as a pass; success rests on the agent's word", t.ID))
			if w.AssumptionApproval == AssumptionTask {
				out = append(out, fmt.Sprintf("task %q: verdict: none keeps the task outside execution.assumption_approval: it has no verdict line to report assumptions on", t.ID))
			}
		}
		// A loop with a result schema ends on its result.
		if caps.Runner && len(t.Checks) == 0 && !(t.Iterations() > 1 && t.HasResult()) {
			out = append(out, fmt.Sprintf("task %q: agent task has no checks; nothing verifies its work", t.ID))
		}
		if r := t.Review; caps.Verdict && r != nil {
			// An unset model is the runner's default on both sides: the same.
			if r.Config[ConfigRunner] == t.Config[ConfigRunner] && r.Config[ConfigModel] == t.Config[ConfigModel] {
				model := "its default model"
				if m := t.Config[ConfigModel]; m != "" {
					model = "model " + strconv.Quote(m)
				}
				out = append(out, fmt.Sprintf("task %q: the reviewer is the same model as the worker (runner %q, %s); a different runner or model judges more independently",
					t.ID, t.Config[ConfigRunner], model))
			}
			if len(t.Checks) == 0 {
				out = append(out, fmt.Sprintf("task %q: reviewed task has no checks; the review is its only evidence besides the agent's verdict", t.ID))
			}
		}
		if caps.Metered && t.Iterations() > 1 && t.Config[ConfigMaxBudgetUSD] == "" && w.MaxSpendUSD == 0 {
			out = append(out, fmt.Sprintf("task %q: max_iterations %d without max_budget_usd: the loop multiplies spend (up to %d agent runs)", t.ID, t.MaxIterations, t.MaxIterations*t.MaxAttempts))
		}
	}
	return out
}

// RollbackWorktreeWarning is the warning for a task with rollback:
// task_start in a workflow that does not set execution.worktree: true, ""
// otherwise. validate gives it; run does not, since it either has a
// worktree or refuses to start.
func RollbackWorktreeWarning(w *Workflow, t Task) string {
	if !t.RollsBack() || w.Worktree {
		return ""
	}
	return fmt.Sprintf("task %q: rollback: %s rewrites the working tree, so it runs only in a run's own worktree: run with --worktree, or set execution.worktree: true", t.ID, RollbackTaskStart)
}
