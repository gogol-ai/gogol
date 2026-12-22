//go:build unix

package engine

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Each condition of eligibility, the first missing one named.
func TestRollbackEligible(t *testing.T) {
	t.Parallel()
	wt := &runmodel.Worktree{Root: "/r", Branch: "b"}
	own := &RunnerFacts{Name: "codex", OwnSandbox: true}
	plain := &RunnerFacts{Name: "plain"}
	guarded := workflow.Task{ID: "g", Executor: workflow.ExecutorAgent, RetrySafe: true, ProtectedFiles: []string{"*_test.go"}}
	with := func(f func(*workflow.Task)) workflow.Task { c := guarded; f(&c); return c }
	for _, c := range []struct {
		name     string
		run      runmodel.RunRecord
		sandbox  bool
		task     workflow.Task
		spec     *RunnerFacts
		format   string
		missing  string
		eligible bool
		trusted  bool
	}{
		{name: "shell", run: runmodel.RunRecord{Worktree: wt}, task: with(func(t *workflow.Task) { t.Executor = workflow.ExecutorShell }), spec: own, format: "files", missing: "not an agent task"},
		{name: "no worktree", run: runmodel.RunRecord{}, task: guarded, spec: own, format: "files", missing: "no worktree"},
		{name: "runner unreadable", run: runmodel.RunRecord{Worktree: wt}, task: guarded, format: "files", missing: "cannot be read"},
		{name: "no sandbox", run: runmodel.RunRecord{Worktree: wt}, task: guarded, spec: plain, format: "files", missing: "own_sandbox"},
		{name: "shared", run: runmodel.RunRecord{Worktree: wt}, task: with(func(t *workflow.Task) { t.ProtectedFiles = nil }), spec: own, format: "files", missing: "does not run alone"},
		{name: "not retry_safe", run: runmodel.RunRecord{Worktree: wt}, task: with(func(t *workflow.Task) { t.RetrySafe = false }), spec: own, format: "files", missing: "not retry_safe"},
		{name: "reftable", run: runmodel.RunRecord{Worktree: wt}, task: guarded, spec: own, format: "reftable", missing: "reftable"},
		{name: "ref store unknown", run: runmodel.RunRecord{Worktree: wt}, task: guarded, spec: own, missing: "ref store"},
		{name: "own_sandbox without the run's sandbox", run: runmodel.RunRecord{Worktree: wt}, task: guarded, spec: own, format: "files", eligible: true, trusted: true},
		{name: "run's sandbox", run: runmodel.RunRecord{Worktree: wt}, sandbox: true, task: guarded, spec: plain, format: "files", eligible: true},
		{name: "lane", run: runmodel.RunRecord{Worktree: wt}, sandbox: true, task: with(func(t *workflow.Task) { t.ProtectedFiles = nil; t.Isolation = workflow.IsolationWorktree }), spec: plain, format: "files", eligible: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			wf := &workflow.Workflow{Sandbox: c.sandbox}
			el := rollbackEligible(c.run, wf, c.task, c.spec, c.format)
			if el.Eligible != c.eligible || el.Trusted != c.trusted || (c.missing == "") != (el.Missing == "") ||
				(c.missing != "" && !strings.Contains(el.Missing, c.missing)) {
				t.Fatalf("got %+v", el)
			}
		})
	}
}
