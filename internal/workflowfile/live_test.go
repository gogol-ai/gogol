package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

func liveWorkflow(execution string) string {
	return "version: v1\nname: p\nexecution:\n" + execution + "tasks:\n  - id: a\n    executor: shell\n    command: echo a\n"
}

// "Live spend stop setting".
func TestLiveSpendStopSetting(t *testing.T) {
	w, err := Parse(strings.NewReader(liveWorkflow("  live_spend_stop: true\n  token_prices:\n    m-large: {input: 3, output: 15}\n")))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(w)
	if !w.LiveSpendStop || !strings.Contains(string(b), `"live_spend_stop":true`) {
		t.Fatalf("setting not in the snapshot: %s", b)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || !back.LiveSpendStop {
		t.Fatalf("round trip: %v %v", back.LiveSpendStop, err)
	}

	cases := map[string]struct{ execution, want string }{
		"no prices":  {"  live_spend_stop: true\n", "a running attempt's spending is measured with execution.token_prices"},
		"string":     {"  live_spend_stop: \"yes\"\n  token_prices:\n    m: {input: 1, output: 1}\n", "execution.live_spend_stop must be true or false"},
		"bare yes":   {"  live_spend_stop: yes\n  token_prices:\n    m: {input: 1, output: 1}\n", "execution.live_spend_stop must be true or false"},
		"a number":   {"  live_spend_stop: 1\n  token_prices:\n    m: {input: 1, output: 1}\n", "execution.live_spend_stop must be true or false"},
		"a sequence": {"  live_spend_stop: [true]\n  token_prices:\n    m: {input: 1, output: 1}\n", "execution.live_spend_stop must be true or false"},
	}
	for name, c := range cases {
		_, err := Parse(strings.NewReader(liveWorkflow(c.execution)))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// Without the setting (or with false) the snapshot has no trace of it, so
// it is byte for byte the one an older build stores.
func TestLiveSpendStopAbsent(t *testing.T) {
	for _, src := range []string{example, liveWorkflow("  live_spend_stop: false\n")} {
		w, err := Parse(strings.NewReader(src))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(w)
		if w.LiveSpendStop || strings.Contains(string(b), "live_spend_stop") {
			t.Fatalf("snapshot mentions the setting: %s", b)
		}
	}
}
