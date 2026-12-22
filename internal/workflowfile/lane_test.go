package workflowfile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// laneWorkflow is a workflow file with one task, the given lines added to
// an agent task that would be a valid lane.
func laneWorkflow(execution, task string) string {
	return "version: v1\nname: x\nexecution:\n  worktree: true\n" + execution +
		"tasks:\n  - id: impl\n    executor: agent\n    runner: claude\n    prompt: p.md\n    writes: [internal/**]\n" + task
}

func TestLaneParsed(t *testing.T) {
	w, err := Parse(strings.NewReader(laneWorkflow("", "    isolation: worktree\n    checks:\n      - {name: scope, command: 'true', lane_only: true}\n      - {name: tests, command: 'true'}\n")))
	if err != nil {
		t.Fatal(err)
	}
	task := w.Tasks[0]
	if !task.Lane() || task.Isolation != workflow.IsolationWorktree {
		t.Fatalf("not a lane: %+v", task)
	}
	if !task.Checks[0].LaneOnly || task.Checks[1].LaneOnly {
		t.Fatalf("lane_only: %+v", task.Checks)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"isolation":"worktree"`, `"lane_only":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("snapshot lacks %s: %s", want, b)
		}
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if problems := workflow.Validate(&back); len(problems) > 0 {
		t.Errorf("decoded snapshot is not valid: %v", problems)
	}
	if b2, _ := json.Marshal(&back); string(b2) != string(b) {
		t.Errorf("round trip changed the snapshot:\n%s\n%s", b, b2)
	}
}

func TestLaneRefused(t *testing.T) {
	for name, c := range map[string]struct{ file, want string }{
		"other value": {laneWorkflow("", "    isolation: container\n"),
			`task "impl": isolation must be "worktree", got "container"`},
		"shell task": {"version: v1\nname: x\nexecution:\n  worktree: true\ntasks:\n  - {id: s, executor: shell, command: ls, writes: [a/**], isolation: worktree}\n",
			`task "s": isolation: worktree is for agent tasks`},
		"no writes": {strings.Replace(laneWorkflow("", "    isolation: worktree\n"), "    writes: [internal/**]\n", "", 1),
			`task "impl": isolation: worktree needs writes`},
		"rollback": {laneWorkflow("", "    isolation: worktree\n    max_iterations: 2\n    rollback: task_start\n    checks: [{name: t, command: 'true'}]\n"),
			`task "impl": isolation: worktree and rollback exclude each other`},
		"always_run": {laneWorkflow("", "    isolation: worktree\n    always_run: true\n"),
			`task "impl": isolation: worktree and always_run exclude each other`},
		"assumption approval on the task": {laneWorkflow("", "    isolation: worktree\n    assumption_approval: task\n"),
			`task "impl": isolation: worktree and assumption_approval exclude each other`},
		"assumption approval in execution": {laneWorkflow("  assumption_approval: task\n", "    isolation: worktree\n"),
			`task "impl": isolation: worktree and assumption_approval exclude each other`},
		"without a worktree": {strings.Replace(laneWorkflow("", "    isolation: worktree\n"), "  worktree: true\n", "  worktree: false\n", 1),
			`task "impl": isolation: worktree needs execution.worktree: true`},
		"lane_only outside a lane": {"version: v1\nname: x\ntasks:\n  - id: s\n    executor: shell\n    command: ls\n    checks: [{name: scope, command: 'true', lane_only: true}]\n",
			`task "s": check "scope": lane_only applies to checks of a task with isolation: worktree`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(c.file))
			if got := problemsOf(err); !strings.Contains(got, c.want) {
				t.Errorf("problems lack %q:\n%s", c.want, got)
			}
		})
	}
}

func TestLaneDependencies(t *testing.T) {
	head := "version: v1\nname: x\nexecution:\n  worktree: true\ntasks:\n"
	lane := "  - {id: b, executor: agent, runner: claude, prompt: p.md, writes: [b/**], isolation: worktree, depends_on: [a]}\n"
	for name, c := range map[string]struct {
		dep string
		ok  bool
	}{
		"shell task in the run's tree": {"  - {id: a, executor: shell, command: ls}\n", false},
		"guarded shell task":           {"  - {id: a, executor: shell, command: ls, writes: [a/**]}\n", true},
		"another lane":                 {"  - {id: a, executor: agent, runner: claude, prompt: p.md, writes: [a/**], isolation: worktree}\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(head + c.dep + lane))
			got := problemsOf(err)
			bad := strings.Contains(got, `task "b": isolation: worktree depends on task "a"`)
			if bad == c.ok {
				t.Errorf("ok %v, problems:\n%s", c.ok, got)
			}
		})
	}
}

// Both fields are omitted when unset: the snapshot of a workflow without
// them, and its SHA-256, are what they were before they existed.
func TestSnapshotWithoutLaneUnchanged(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	// The value of TestSnapshotWithoutDoneIfUnchanged, from before either
	// field existed.
	const before = "7f69ddadd4271f02956e2d6cf633a4817d9fa26a0fb37c97ceb52d813d619c80"
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != before {
		t.Errorf("snapshot changed:\n%s", b)
	}
	for _, field := range []string{"isolation", "lane_only"} {
		if strings.Contains(string(b), field) {
			t.Errorf("snapshot carries the unset field %s: %s", field, b)
		}
	}
}
