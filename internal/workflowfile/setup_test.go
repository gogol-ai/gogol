package workflowfile

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// "Setup configuration", scenario "Valid setup".
func TestSetupSetting(t *testing.T) {
	w, err := Parse(strings.NewReader(liveWorkflow("  setup: {command: \"npm ci\", timeout: 15m, env: [PATH, HOME]}\n")))
	if err != nil {
		t.Fatal(err)
	}
	s := w.Setup
	if s == nil || s.Command != "npm ci" || s.Timeout != 15*time.Minute || !slices.Equal(s.Env, []string{"PATH", "HOME"}) {
		t.Fatalf("setup = %+v", s)
	}
	// Frozen in the snapshot.
	b, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || !back.Setup.Same(s) {
		t.Fatalf("round trip: %+v %v", back.Setup, err)
	}
	if p := workflow.Validate(&back); len(p) > 0 {
		t.Fatalf("stored setting invalid: %v", p)
	}

	// Defaults: 10m, and the inherited environment (no allowlist).
	w, err = Parse(strings.NewReader(liveWorkflow("  setup:\n    command: make deps\n")))
	if err != nil {
		t.Fatal(err)
	}
	if s := w.Setup; s.Timeout != workflow.DefaultSetupTimeout || s.Env != nil {
		t.Fatalf("defaults = %+v", s)
	}
	// An empty allowlist is kept apart from none, also in the snapshot.
	w, err = Parse(strings.NewReader(liveWorkflow("  setup: {command: make deps, env: []}\n")))
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(w)
	back = workflow.Workflow{}
	if err := json.Unmarshal(b, &back); err != nil || back.Setup.Env == nil || len(back.Setup.Env) != 0 {
		t.Fatalf("empty allowlist after a round trip: %+v %v", back.Setup, err)
	}
}

// "Setup configuration", scenarios "Missing command"
// and "Unknown key", and the other rejected values.
func TestSetupRejected(t *testing.T) {
	cases := map[string]struct{ execution, want string }{
		"missing command": {"  setup: {timeout: 5m}\n", "execution.setup.command is required"},
		"empty command":   {"  setup: {command: \"  \"}\n", "execution.setup.command is required"},
		"command number":  {"  setup: {command: 5}\n", "execution.setup.command must be a string"},
		"unknown key":     {"  setup: {command: make deps, cache: true}\n", "execution.setup.cache: unknown key"},
		"scalar":          {"  setup: npm ci\n", "execution.setup must be a mapping"},
		"sequence":        {"  setup: [npm ci]\n", "execution.setup must be a mapping"},
		"bad timeout":     {"  setup: {command: x, timeout: soon}\n", "execution.setup.timeout: invalid duration"},
		"short timeout":   {"  setup: {command: x, timeout: 500ms}\n", "execution.setup.timeout must be a duration from 1s to 24h"},
		"long timeout":    {"  setup: {command: x, timeout: 25h}\n", "execution.setup.timeout must be a duration from 1s to 24h"},
		"env not a list":  {"  setup: {command: x, env: PATH}\n", "execution.setup.env must be a list"},
		"env no value":    {"  setup:\n    command: x\n    env:\n", "execution.setup.env must be a list"},
		"env bad name":    {"  setup: {command: x, env: [\"A B\"]}\n", `invalid env name "A B"`},
		"env reserved":    {"  setup: {command: x, env: [GOGOL_RUN_ID]}\n", "is reserved"},
		"env duplicate":   {"  setup: {command: x, env: [PATH, PATH]}\n", "listed more than once"},
		"duplicate key":   {"  setup:\n    command: x\n    command: y\n", "more than once"},
	}
	for name, c := range cases {
		_, err := Parse(strings.NewReader(liveWorkflow(c.execution)))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// "Setup configuration", scenario "Unset": the
// snapshot of a workflow without the field is, byte for byte, the one taken
// before the field existed.
func TestSetupAbsentSnapshot(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(w)
	want, err := os.ReadFile("testdata/snapshot-without-setup.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if w.Setup != nil || !bytes.Equal(got, bytes.TrimSuffix(want, []byte("\n"))) {
		t.Fatalf("snapshot changed:\n got %s\nwant %s", got, want)
	}
}

func TestSetupSame(t *testing.T) {
	a := &workflow.Setup{Command: "npm ci", Timeout: time.Minute, Env: []string{"PATH"}}
	for name, b := range map[string]*workflow.Setup{
		"command": {Command: "npm install", Timeout: time.Minute, Env: []string{"PATH"}},
		"timeout": {Command: "npm ci", Timeout: time.Hour, Env: []string{"PATH"}},
		"env":     {Command: "npm ci", Timeout: time.Minute, Env: []string{"HOME"}},
		"no env":  {Command: "npm ci", Timeout: time.Minute},
		"none":    nil,
	} {
		if a.Same(b) {
			t.Errorf("%s: reported the same", name)
		}
	}
	if !a.Same(&workflow.Setup{Command: "npm ci", Timeout: time.Minute, Env: []string{"PATH"}}) || !(*workflow.Setup)(nil).Same(nil) {
		t.Error("equal setups reported different")
	}
	if (&workflow.Setup{Command: "x", Env: []string{}}).Same(&workflow.Setup{Command: "x"}) {
		t.Error("an empty allowlist is not no allowlist")
	}
}
