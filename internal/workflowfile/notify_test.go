package workflowfile

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// "Notification setting".
func TestNotifySetting(t *testing.T) {
	w, err := Parse(strings.NewReader(liveWorkflow("  notify: ./notify.sh\n")))
	if err != nil {
		t.Fatal(err)
	}
	n := w.Notify
	if n == nil || n.Command != "./notify.sh" || n.Timeout != workflow.DefaultNotifyTimeout || !slices.Equal(n.On, workflow.NotifyDefault) {
		t.Fatalf("notify = %+v", n)
	}
	w, err = Parse(strings.NewReader(liveWorkflow("  notify:\n    command: notify-send gogol\n    on: [needs_human, run.succeeded, task.failed]\n    timeout: 5s\n")))
	if err != nil {
		t.Fatal(err)
	}
	n = w.Notify
	if n.Command != "notify-send gogol" || n.Timeout != 5*time.Second {
		t.Fatalf("notify = %+v", n)
	}
	for _, c := range []struct {
		subject, state string
		want           bool
	}{
		{workflow.NotifyTask, "needs_human", true}, {workflow.NotifyRun, "needs_human", true},
		{workflow.NotifyRun, "succeeded", true}, {workflow.NotifyTask, "succeeded", false},
		{workflow.NotifyTask, "failed", true}, {workflow.NotifyRun, "failed", false},
		{workflow.NotifyRun, "interrupted", false},
	} {
		if got := n.Wants(c.subject, c.state); got != c.want {
			t.Errorf("Wants(%s, %s) = %v", c.subject, c.state, got)
		}
	}
	// Frozen in the snapshot with the list that applies.
	b, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || back.Notify == nil || !slices.Equal(back.Notify.On, n.On) || back.Notify.Timeout != n.Timeout {
		t.Fatalf("round trip: %+v %v", back.Notify, err)
	}
	if p := workflow.Validate(&back); len(p) > 0 {
		t.Fatalf("stored setting invalid: %v", p)
	}

	cases := map[string]struct{ execution, want string }{
		"empty command":  {"  notify: {command: \"  \"}\n", "execution.notify requires a non-empty command"},
		"no command":     {"  notify: {on: [failed]}\n", "execution.notify requires a non-empty command"},
		"number":         {"  notify: 1\n", "execution.notify must be a command or a mapping"},
		"sequence":       {"  notify: [a]\n", "execution.notify must be a command or a mapping"},
		"unknown key":    {"  notify: {command: x, when: [failed]}\n", `unknown key "when"`},
		"unknown state":  {"  notify: {command: x, on: [done]}\n", `unknown state "done"`},
		"bad prefix":     {"  notify: {command: x, on: [lane.failed]}\n", "the prefix must be task. or run."},
		"duplicate":      {"  notify: {command: x, on: [failed, failed]}\n", "listed more than once"},
		"empty on":       {"  notify: {command: x, on: []}\n", "must list at least one state"},
		"on not a list":  {"  notify: {command: x, on: failed}\n", "execution.notify.on must be a list of states"},
		"bad timeout":    {"  notify: {command: x, timeout: soon}\n", "invalid timeout"},
		"zero timeout":   {"  notify: {command: x, timeout: 0s}\n", "execution.notify.timeout must be positive"},
		"long timeout":   {"  notify: {command: x, timeout: 11m}\n", "at most 10m0s"},
		"command number": {"  notify: {command: 5}\n", "execution.notify.command must be a string"},
	}
	for name, c := range cases {
		_, err := Parse(strings.NewReader(liveWorkflow(c.execution)))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// Without the setting the snapshot has no trace of it.
func TestNotifyAbsent(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(w); w.Notify != nil || strings.Contains(string(b), "notify") {
		t.Fatalf("snapshot mentions the setting: %s", b)
	}
}
