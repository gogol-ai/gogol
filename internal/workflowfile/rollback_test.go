package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// The rollback field.

func parseRollback(t *testing.T, execution, task string) (*workflow.Workflow, error) {
	t.Helper()
	return Parse(strings.NewReader("version: v1\nname: x\n" + execution + "tasks:\n  - " + task + "\n"))
}

func TestRollbackValid(t *testing.T) {
	w, err := parseRollback(t, "execution: {worktree: true}\n",
		`{id: fix, executor: shell, command: x, max_iterations: 3, rollback: task_start, checks: [{name: tests, command: "true"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	task := w.Tasks[0]
	if task.Rollback != workflow.RollbackTaskStart || !task.RollsBack() || !task.Exclusive() {
		t.Fatalf("task = %+v", task)
	}
	b, err := json.Marshal(w)
	if err != nil || !strings.Contains(string(b), `"rollback":"task_start"`) {
		t.Fatalf("snapshot lacks the field: %s, %v", b, err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || !back.Tasks[0].RollsBack() {
		t.Fatalf("snapshot round trip: %+v, %v", back.Tasks[0], err)
	}
	// An agent task too.
	if _, err := parseRollback(t, "", `{id: fix, executor: agent, runner: claude, prompt: p.md, max_iterations: 2, rollback: task_start, checks: [{name: t, command: "true"}]}`); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackNoneIsDefault(t *testing.T) {
	for _, v := range []string{"rollback: none, ", ""} {
		w, err := parseRollback(t, "", `{id: fix, executor: shell, command: x, `+v+`checks: [{name: t, command: "true"}]}`)
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if task := w.Tasks[0]; task.RollsBack() || task.Exclusive() {
			t.Errorf("%q: task = %+v", v, task)
		}
		for _, msg := range workflow.Warnings(w) {
			if strings.Contains(msg, "rollback") {
				t.Errorf("%q: warning %q", v, msg)
			}
		}
	}
}

func TestRollbackProblems(t *testing.T) {
	for name, c := range map[string]struct{ task, want string }{
		"unknown value": {`{id: fix, executor: shell, command: x, max_iterations: 2, rollback: to_last_commit, checks: [{name: t, command: "true"}]}`,
			`task "fix": rollback must be "task_start" or "none", got "to_last_commit"`},
		"no loop": {`{id: fix, executor: shell, command: x, rollback: task_start, checks: [{name: t, command: "true"}]}`,
			`task "fix": rollback: task_start needs max_iterations above 1`},
		"loop of one": {`{id: fix, executor: shell, command: x, max_iterations: 1, rollback: task_start, checks: [{name: t, command: "true"}]}`,
			`task "fix": rollback: task_start needs max_iterations above 1`},
		"followup": {`{id: fix, executor: agent, runner: claude, prompt: p.md, followup_prompt: prompts/fix.md, max_iterations: 3, rollback: task_start, checks: [{name: t, command: "true"}]}`,
			`task "fix": rollback: task_start and followup_prompt exclude each other`},
	} {
		_, err := parseRollback(t, "", c.task)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestRollbackWorktreeWarning(t *testing.T) {
	const task = `{id: fix, executor: shell, command: x, max_iterations: 3, rollback: task_start, protected_files: [t], checks: [{name: t, command: "true"}]}`
	w, err := parseRollback(t, "", task)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(workflow.Warnings(w), "\n")
	if !strings.Contains(got, `task "fix": rollback: task_start`) || !strings.Contains(got, "--worktree") {
		t.Errorf("warnings = %q", got)
	}
	if workflow.RollbackWorktreeWarning(w, w.Tasks[0]) == "" {
		t.Error("no warning for the task")
	}
	w, err = parseRollback(t, "execution: {worktree: true}\n", task)
	if err != nil {
		t.Fatal(err)
	}
	if got := workflow.Warnings(w); len(got) != 0 {
		t.Errorf("warnings with execution.worktree: %q", got)
	}
}
