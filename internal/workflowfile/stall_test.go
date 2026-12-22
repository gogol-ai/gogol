package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

func TestStallTimeoutField(t *testing.T) {
	agent := func(extra string) string {
		return "version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: codex, prompt: p.md" + extra + "}\n"
	}
	w, err := Parse(strings.NewReader(agent(", timeout: 1h, stall_timeout: 10m")))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].StallTimeout != 10*time.Minute {
		t.Fatalf("stall_timeout = %s", w.Tasks[0].StallTimeout)
	}
	if w, err = Parse(strings.NewReader(agent(""))); err != nil || w.Tasks[0].StallTimeout != 0 {
		t.Fatalf("default: %v %v", err, w)
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"equal to timeout": {agent(", timeout: 10m, stall_timeout: 10m"), "stall_timeout 10m0s must be below timeout 10m0s"},
		"above timeout":    {agent(", stall_timeout: 20m"), "must be below timeout"},
		"shell task":       {"version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, stall_timeout: 1m}\n", "stall_timeout applies to agent tasks only"},
		"too short":        {agent(", stall_timeout: 5s"), "stall_timeout must be at least 10s"},
		"zero":             {agent(", stall_timeout: 0s"), "stall_timeout must be positive"},
		"negative":         {agent(", stall_timeout: -1m"), "stall_timeout must be positive"},
		"not a duration":   {agent(", stall_timeout: soon"), `invalid stall_timeout "soon"`},
		"on a review":      {agent(", timeout: 1h, review: {runner: codex, prompt: r.md, stall_timeout: 10m}"), "stall_timeout"},
	} {
		_, err := Parse(strings.NewReader(c.yaml))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
	}
}

// stall_timeout is frozen into the snapshot when set and left out when not,
// so a workflow without it has the snapshot it had before.
func TestStallTimeoutSnapshot(t *testing.T) {
	w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: codex, prompt: p.md}\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(w)
	if strings.Contains(string(b), "stall") {
		t.Fatalf("unset stall_timeout in snapshot: %s", b)
	}
	w.Tasks[0].StallTimeout = 6 * time.Minute
	b, _ = json.Marshal(w)
	if !strings.Contains(string(b), `"stall_timeout":360000000000`) {
		t.Fatalf("snapshot: %s", b)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || back.Tasks[0].StallTimeout != 6*time.Minute {
		t.Fatalf("round trip: %v %+v", err, back.Tasks[0])
	}
}
