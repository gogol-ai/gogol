package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// The assumption_approval setting.

const (
	asmAgent = `{id: a, executor: agent, runner: claude, prompt: p.md, checks: [{name: t, command: "true"}]%s}`
	asmShell = `{id: s, executor: shell, command: x%s}`
)

func parseAssumption(t *testing.T, execution string, tasks ...string) (*workflow.Workflow, error) {
	t.Helper()
	src := "version: v1\nname: x\n" + execution + "tasks:\n"
	for _, task := range tasks {
		src += "  - " + task + "\n"
	}
	return Parse(strings.NewReader(src))
}

func asm(tmpl, extra string) string { return strings.Replace(tmpl, "%s", extra, 1) }

func TestAssumptionApprovalValues(t *testing.T) {
	for _, c := range []struct {
		name, execution, task string
		want                  bool
		problem               string
	}{
		{"nothing set", "", "", false, ""},
		{"file default", "execution: {assumption_approval: task}\n", "", true, ""},
		{"file off", "execution: {assumption_approval: off}\n", "", false, ""},
		{"task on", "", ", assumption_approval: task", true, ""},
		{"task off wins", "execution: {assumption_approval: task}\n", ", assumption_approval: off", false, ""},
		{"task on, file off", "execution: {assumption_approval: off}\n", ", assumption_approval: task", true, ""},
		{"reserved in execution", "execution: {assumption_approval: run}\n", "", false,
			`execution.assumption_approval: "run" is not available`},
		{"reserved in a task", "", ", assumption_approval: run", false,
			`task "a": assumption_approval: "run" is not available`},
		{"unknown in execution", "execution: {assumption_approval: always}\n", "", false,
			`execution.assumption_approval must be "off" or "task", got "always"`},
		{"unknown in a task", "", ", assumption_approval: always", false,
			`task "a": assumption_approval must be "off" or "task", got "always"`},
	} {
		w, err := parseAssumption(t, c.execution, asm(asmAgent, c.task))
		if c.problem != "" {
			if err == nil || !strings.Contains(err.Error(), c.problem) {
				t.Errorf("%s: err = %v, want %q", c.name, err, c.problem)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := w.Tasks[0].UnderAssumptionApproval(); got != c.want {
			t.Errorf("%s: under assumption approval = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAssumptionApprovalReservedNamesTheAcceptedValues(t *testing.T) {
	_, err := parseAssumption(t, "", asm(asmAgent, ", assumption_approval: run"))
	if err == nil || !strings.Contains(err.Error(), `"off" and "task" are accepted`) {
		t.Fatalf("err = %v", err)
	}
}

func TestAssumptionApprovalMixedWorkflow(t *testing.T) {
	w, err := parseAssumption(t, "execution: {assumption_approval: task}\n", asm(asmAgent, ""), asm(asmShell, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !w.Tasks[0].UnderAssumptionApproval() || w.Tasks[1].UnderAssumptionApproval() {
		t.Fatalf("agent %q, shell %q", w.Tasks[0].AssumptionApproval, w.Tasks[1].AssumptionApproval)
	}
	for _, msg := range workflow.Warnings(w) {
		if strings.Contains(msg, "assumption_approval") {
			t.Fatalf("unexpected warning: %s", msg)
		}
	}
}

func TestAssumptionApprovalVerdictNoneUnderTheDefault(t *testing.T) {
	w, err := parseAssumption(t, "execution: {assumption_approval: task}\n", asm(asmAgent, ", verdict: none"))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].UnderAssumptionApproval() {
		t.Fatal("a task without a verdict line inherited the default")
	}
	found := false
	for _, msg := range workflow.Warnings(w) {
		found = found || strings.Contains(msg, `task "a": verdict: none keeps the task outside execution.assumption_approval`)
	}
	if !found {
		t.Fatalf("no warning: %q", workflow.Warnings(w))
	}
}

func TestAssumptionApprovalRefusedWhereThereIsNoVerdictLine(t *testing.T) {
	for task, want := range map[string]string{
		asm(asmShell, ", assumption_approval: task"):                `task "s": assumption_approval: task applies to agent tasks only`,
		asm(asmAgent, ", verdict: none, assumption_approval: task"): `task "a": assumption_approval: task and verdict: none exclude each other`,
	} {
		if _, err := parseAssumption(t, "", task); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", task, err, want)
		}
	}
	// Turning it off explicitly is allowed anywhere.
	if _, err := parseAssumption(t, "", asm(asmShell, ", assumption_approval: off")); err != nil {
		t.Fatal(err)
	}
}

func TestAssumptionApprovalInTheSnapshot(t *testing.T) {
	w, err := parseAssumption(t, "execution: {assumption_approval: task}\n", asm(asmAgent, ""), asm(asmShell, ""))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !back.Tasks[0].UnderAssumptionApproval() || back.Tasks[1].UnderAssumptionApproval() || back.AssumptionApproval != workflow.AssumptionTask {
		t.Fatalf("snapshot round trip: %s", b)
	}
	// A workflow without the setting keeps the snapshot it had.
	plain, err := parseAssumption(t, "", asm(asmAgent, ""))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(plain); strings.Contains(string(b), "assumption_approval") {
		t.Fatalf("the snapshot of a workflow without the setting names it: %s", b)
	}
}
