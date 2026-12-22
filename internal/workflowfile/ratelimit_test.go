package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// max_rate_limit_wait: task value, execution default, built-in
// default, range, shell tasks and old snapshots.
func TestMaxRateLimitWait(t *testing.T) {
	doc := func(execution, tasks string) string {
		return "version: v1\nname: x\n" + execution + "tasks:\n" + tasks
	}
	const agentA = "  - {id: a, executor: agent, runner: codex, prompt: p.md"
	const agentB = "  - {id: b, executor: agent, runner: codex, prompt: p.md}\n"
	const shellC = "  - {id: c, executor: shell, command: ls}\n"

	w, err := Parse(strings.NewReader(doc("", agentA+"}\n"+shellC)))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].MaxRateLimitWait != 6*time.Hour || w.Tasks[1].MaxRateLimitWait != 0 {
		t.Fatalf("defaults = %s, %s", w.Tasks[0].MaxRateLimitWait, w.Tasks[1].MaxRateLimitWait)
	}

	w, err = Parse(strings.NewReader(doc("execution: {max_rate_limit_wait: 12h}\n", agentA+", max_rate_limit_wait: 1h}\n"+agentB)))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].MaxRateLimitWait != time.Hour || w.Tasks[1].MaxRateLimitWait != 12*time.Hour {
		t.Fatalf("task/execution = %s, %s", w.Tasks[0].MaxRateLimitWait, w.Tasks[1].MaxRateLimitWait)
	}
	w, err = Parse(strings.NewReader(doc("", agentA+", max_rate_limit_wait: 0s}\n")))
	if err != nil || w.Tasks[0].MaxRateLimitWait != 0 {
		t.Fatalf("0s: %v %v", err, w)
	}
	w, err = Parse(strings.NewReader(doc("", agentA+", max_rate_limit_wait: 168h}\n")))
	if err != nil || w.Tasks[0].MaxRateLimitWait != workflow.MaxRateLimitWait {
		t.Fatalf("168h: %v %v", err, w)
	}

	for name, c := range map[string]struct{ yaml, want string }{
		"too long":       {doc("", agentA+", max_rate_limit_wait: 200h}\n"), `task "a": max_rate_limit_wait must be a duration from 0s to 168h, got "200h"`},
		"negative":       {doc("", agentA+", max_rate_limit_wait: -1m}\n"), `task "a": max_rate_limit_wait must be a duration from 0s to 168h`},
		"not a duration": {doc("", agentA+", max_rate_limit_wait: soon}\n"), `"soon"`},
		"shell task":     {doc("", "  - {id: c, executor: shell, command: ls, max_rate_limit_wait: 1h}\n"), `task "c": max_rate_limit_wait applies to agent tasks only`},
		"execution":      {doc("execution: {max_rate_limit_wait: 300h}\n", agentB), "execution.max_rate_limit_wait must be a duration from 0s to 168h"},
	} {
		_, err := Parse(strings.NewReader(c.yaml))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
	}
}

// The value is frozen in the snapshot; a snapshot from before the setting
// decodes as zero: the task never waits.
func TestMaxRateLimitWaitSnapshot(t *testing.T) {
	w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: codex, prompt: p.md, max_rate_limit_wait: 2h}\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || back.Tasks[0].MaxRateLimitWait != 2*time.Hour {
		t.Fatalf("round trip: %v %v", err, back.Tasks[0].MaxRateLimitWait)
	}
	old := strings.Replace(string(b), `"max_rate_limit_wait":7200000000000,`, "", 1)
	if old == string(b) {
		t.Fatalf("snapshot has no max_rate_limit_wait: %s", b)
	}
	var prior workflow.Workflow
	if err := json.Unmarshal([]byte(old), &prior); err != nil || prior.Tasks[0].MaxRateLimitWait != 0 {
		t.Fatalf("old snapshot: %v %v", err, prior.Tasks[0].MaxRateLimitWait)
	}
	if problems := workflow.Validate(&prior); len(problems) != 0 {
		t.Fatalf("old snapshot invalid: %v", problems)
	}
}
