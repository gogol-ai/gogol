package workflowfile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

func parseTasks(t *testing.T, tasks string) (*workflow.Workflow, error) {
	t.Helper()
	return Parse(strings.NewReader("version: v1\nname: x\ntasks:\n" + tasks))
}

func problemsOf(err error) string {
	var ve *workflow.ValidationError
	if e, ok := err.(*workflow.ValidationError); ok {
		ve = e
	}
	if ve == nil {
		return ""
	}
	return strings.Join(ve.Problems, "\n")
}

func TestTriggerRuleDefaults(t *testing.T) {
	w, err := parseTasks(t, "  - {id: a, executor: shell, command: ls}\n")
	if err != nil {
		t.Fatal(err)
	}
	a := w.Tasks[0]
	if a.TriggerRule != "" || a.AlwaysRun || a.Rule() != workflow.TriggerAllSuccess {
		t.Errorf("defaults: rule %q always_run %v effective %q", a.TriggerRule, a.AlwaysRun, a.Rule())
	}
	if a.Timeout != workflow.DefaultTimeout || a.MaxAttempts != 1 || a.Iterations() != 1 {
		t.Errorf("other defaults: %+v", a)
	}
}

func TestTriggerRuleValues(t *testing.T) {
	w, err := parseTasks(t, `  - {id: implement, executor: shell, command: ls}
  - {id: s, executor: shell, command: ls, depends_on: [implement], trigger_rule: all_success}
  - {id: cleanup, executor: shell, command: ls, depends_on: [implement], trigger_rule: all_done}
  - {id: teardown, executor: shell, command: ls, depends_on: [implement], always_run: true}
  - {id: both, executor: shell, command: ls, depends_on: [implement], always_run: true, trigger_rule: all_done}
  - {id: off, executor: shell, command: ls, depends_on: [implement], always_run: false}
`)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]struct {
		rule, eff string
		always    bool
	}{
		"s":        {workflow.TriggerAllSuccess, workflow.TriggerAllSuccess, false},
		"cleanup":  {workflow.TriggerAllDone, workflow.TriggerAllDone, false},
		"teardown": {workflow.TriggerAllDone, workflow.TriggerAllDone, true}, // normalised
		"both":     {workflow.TriggerAllDone, workflow.TriggerAllDone, true},
		"off":      {"", workflow.TriggerAllSuccess, false},
	} {
		task, _ := w.Task(id)
		if task.TriggerRule != want.rule || task.Rule() != want.eff || task.AlwaysRun != want.always {
			t.Errorf("%s: rule %q effective %q always_run %v, want %+v", id, task.TriggerRule, task.Rule(), task.AlwaysRun, want)
		}
	}
}

func TestTriggerRuleProblems(t *testing.T) {
	for _, tc := range []struct{ task, want string }{
		{"{id: a, executor: shell, command: ls, trigger_rule: one_failed}",
			`task "a": trigger_rule must be "all_success" or "all_done", got "one_failed"`},
		{"{id: a, executor: shell, command: ls, always_run: true, trigger_rule: all_success}",
			`task "a": always_run: true`},
		{"{id: a, executor: shell, command: ls, always_run: yes-please}", `task "a": always_run must be true or false`},
		{`{id: a, executor: shell, command: ls, always_run: "true"}`, `task "a": always_run must be true or false`},
		{"{id: a, executor: shell, command: ls, always_run: [true]}", `task "a": always_run must be true or false`},
	} {
		_, err := parseTasks(t, "  - "+tc.task+"\n")
		if !strings.Contains(problemsOf(err), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.task, err, tc.want)
		}
	}
	// A snapshot is validated as well (resume).
	w := &workflow.Workflow{Version: workflow.Version, Name: "x", MaxParallel: 1, Tasks: []workflow.Task{{ID: "a", Executor: workflow.ExecutorShell,
		Config: map[string]string{workflow.ConfigCommand: "ls"}, Timeout: workflow.DefaultTimeout, MaxAttempts: 1,
		TriggerRule: workflow.TriggerAllSuccess, AlwaysRun: true}}}
	if p := strings.Join(workflow.Validate(w), "\n"); !strings.Contains(p, "always_run") {
		t.Errorf("Validate: %q", p)
	}
}

func TestTriggerRuleWarning(t *testing.T) {
	w, err := parseTasks(t, `  - {id: lone, executor: shell, command: ls, trigger_rule: all_done}
  - {id: fin, executor: shell, command: ls, always_run: true}
  - {id: cleanup, executor: shell, command: ls, depends_on: [lone], trigger_rule: all_done}
`)
	if err != nil {
		t.Fatal(err)
	}
	ws := strings.Join(workflow.Warnings(w), "\n")
	if !strings.Contains(ws, `task "lone": trigger_rule: all_done has no effect without depends_on`) {
		t.Errorf("warnings: %q", ws)
	}
	if strings.Contains(ws, `"fin"`) || strings.Contains(ws, `"cleanup"`) {
		t.Errorf("unexpected warnings: %q", ws)
	}
}

// The fields are omitted from the snapshot when unset, so the snapshot of
// a workflow that does not use them, and its SHA-256, are what
// they were before trigger rules existed.
func TestSnapshotWithoutTriggerRulesUnchanged(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	// Computed with the build before trigger rules were added.
	const before = "7f69ddadd4271f02956e2d6cf633a4817d9fa26a0fb37c97ceb52d813d619c80"
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != before {
		t.Errorf("snapshot changed:\n%s", b)
	}
	if strings.Contains(string(b), "trigger_rule") || strings.Contains(string(b), "always_run") {
		t.Errorf("snapshot carries unset fields: %s", b)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if b2, _ := json.Marshal(&back); string(b2) != string(b) {
		t.Errorf("round trip changed the snapshot:\n%s\n%s", b, b2)
	}
}

func TestSnapshotKeepsTriggerRules(t *testing.T) {
	w, err := parseTasks(t, `  - {id: a, executor: shell, command: ls}
  - {id: c, executor: shell, command: ls, depends_on: [a], trigger_rule: all_done}
  - {id: f, executor: shell, command: ls, depends_on: [a], always_run: true}
`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if p := workflow.Validate(&back); len(p) > 0 {
		t.Fatal(p)
	}
	c, _ := back.Task("c")
	f, _ := back.Task("f")
	if c.Rule() != workflow.TriggerAllDone || c.AlwaysRun || f.Rule() != workflow.TriggerAllDone || !f.AlwaysRun {
		t.Errorf("after round trip: c %+v f %+v", c, f)
	}
}

func TestInputsNeedSuccessPath(t *testing.T) {
	const review = `  - id: review
    executor: shell
    command: ls
    outputs: {result: {schema: s.json}}
`
	const build = `  - id: build
    executor: shell
    command: ls
    outputs: {files: {bin: out/bin}}
  - {id: cleanup, executor: shell, command: ls, depends_on: [build], trigger_rule: all_done}
`
	for _, tc := range []struct {
		name, tasks, want string
	}{
		{"report reads an upstream result", review + `  - id: report
    executor: shell
    command: ls
    depends_on: [review]
    trigger_rule: all_done
    inputs: {review: review.result}
`, `task "report": input "review" refers to "review.result", but the task itself has trigger_rule all_done`},
		{"finalizer reads an upstream result", review + `  - id: report
    executor: shell
    command: ls
    depends_on: [review]
    always_run: true
    inputs: {review: review.result}
`, `task "report": input "review" refers to "review.result", but the task itself has trigger_rule all_done`},
		{"input through a cleanup task", build + `  - id: publish
    executor: shell
    command: ls
    depends_on: [cleanup]
    inputs: {bin: build.files.bin}
`, `task "publish": input "bin" refers to "build.files.bin", but task "cleanup" has trigger_rule all_done and may start after "build" failed`},
		{"another path guarantees success", build + `  - id: publish
    executor: shell
    command: ls
    depends_on: [cleanup, build]
    inputs: {bin: build.files.bin}
`, ""},
		{"a longer all_success path guarantees success", build + `  - {id: mid, executor: shell, command: ls, depends_on: [build]}
  - id: publish
    executor: shell
    command: ls
    depends_on: [cleanup, mid]
    inputs: {bin: build.files.bin}
`, ""},
	} {
		_, err := parseTasks(t, tc.tasks)
		got := problemsOf(err)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: problems %q, want %q", tc.name, got, tc.want)
		}
	}
}
