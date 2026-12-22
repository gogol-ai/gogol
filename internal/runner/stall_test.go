package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const plainRunner = "name: x\nprompt_via: stdin\noutput: {format: text}\ncustom_program: true\ncommand: [/bin/true]\n"

// claudeRunner is a project claude runner with the given output flags,
// output section and extra fields.
func claudeRunner(name, flags, output, extra string) string {
	return "name: " + name + "\nprompt_via: stdin\npermission_modes: [dontAsk]\noutput: " + output +
		"\ncommand: [claude, -p, --restricted, --strict-mcp-config, " + flags + ", \"{@permission_mode}\", \"{@tools}\"]\n" +
		"options:\n  permission_mode: [--permission-mode, \"{permission_mode}\"]\n  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tools}\"]\n" + extra
}

const (
	stallJSONL = "{format: jsonl, text: {path: result, where: {type: result}}}"
	stallJSON  = "{format: json, text: result}"
)

func TestProgressFields(t *testing.T) {
	s, err := decode(t, plainRunner+"progress: output\nmin_stall_timeout: 2m\n")
	if err != nil {
		t.Fatal(err)
	}
	if s.Progress != ProgressOutput || time.Duration(s.MinStallTimeout) != 2*time.Minute {
		t.Fatalf("spec = %+v", s)
	}
	if _, err := decode(t, plainRunner+"progress: output\n"); err != nil {
		t.Errorf("progress without a minimum: %v", err)
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"unknown signal", plainRunner + "progress: events\n", `progress must be "output"`},
		{"minimum without signal", plainRunner + "min_stall_timeout: 2m\n", "min_stall_timeout requires progress"},
		{"minimum too short", plainRunner + "progress: output\nmin_stall_timeout: 1s\n", "min_stall_timeout must be between 10s"},
		{"not a duration", plainRunner + "progress: output\nmin_stall_timeout: soon\n", "invalid duration"},
		{"number", plainRunner + "progress: output\nmin_stall_timeout: [1]\n", "a duration"},
		{"json claude with progress", claudeRunner("claude", "--output-format, json", stallJSON, "progress: output\n"), "--output-format stream-json"},
		{"text claude with progress", claudeRunner("claude", "--output-format, text", "{format: text}", "progress: output\n"), "progress: a claude runner"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	for _, c := range []struct{ name, yaml string }{
		{"json claude without progress", claudeRunner("claude", "--output-format, json", stallJSON, "")},
		{"stream claude with progress", claudeRunner("claude", "--output-format, stream-json, --verbose", stallJSONL, "progress: output\nmin_stall_timeout: 5m\n")},
		{"joined stream claude with progress", claudeRunner("claude", "--output-format=stream-json, --verbose", stallJSONL, "progress: output\n")},
	} {
		if _, err := decode(t, c.yaml); err != nil {
			t.Errorf("%s rejected: %v", c.name, err)
		}
	}
}

// The progress fields are frozen in the snapshot as JSON, and left out
// when unset so that runners without them serialise as before.
func TestProgressFieldsJSON(t *testing.T) {
	s, err := decode(t, plainRunner+"progress: output\nmin_stall_timeout: 2m\n")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"progress":"output","min_stall_timeout":120000000000`) {
		t.Fatalf("json = %s", b)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil || back.Progress != ProgressOutput || time.Duration(back.MinStallTimeout) != 2*time.Minute {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	s, _ = decode(t, plainRunner)
	b, _ = json.Marshal(s)
	if strings.Contains(string(b), "progress") || strings.Contains(string(b), "stall") {
		t.Fatalf("unset fields serialised: %s", b)
	}
}

func TestBuiltinProgressFields(t *testing.T) {
	reg := New("", "")
	for _, name := range []string{"codex", "claude"} {
		res, err := reg.Resolve(name)
		if err != nil {
			t.Fatal(err)
		}
		if res.Spec.Progress != ProgressOutput || time.Duration(res.Spec.MinStallTimeout) != 5*time.Minute {
			t.Errorf("%s: progress %q, min_stall_timeout %s", name, res.Spec.Progress, time.Duration(res.Spec.MinStallTimeout))
		}
	}
}

func TestPrepareStallTimeout(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	project := filepath.Join(dir, "runners")
	os.Mkdir(project, 0o755)
	os.WriteFile(filepath.Join(project, "claude.yaml"), []byte(claudeRunner("claude", "--output-format, json", stallJSON, "")), 0o644)
	os.WriteFile(filepath.Join(project, "quiet.yaml"), []byte(strings.Replace(plainRunner, "name: x", "name: quiet", 1)), 0o644)
	const claudeTask = "    allowed_tools: [Read]\n    timeout: 1h\n"
	const codexTask = "    permission_mode: read-only\n    timeout: 1h\n"
	for _, c := range []struct {
		name, runner, extra string
		reg                 *Registry
		want                string // "" means valid
	}{
		{"project claude with json output", "claude", claudeTask + "    stall_timeout: 10m\n", New(project, ""), `runner "claude" declares no progress signal`},
		{"project runner without progress", "quiet", "    timeout: 1h\n    stall_timeout: 10m\n", New(project, ""), `runner "quiet" declares no progress signal`},
		{"built-in claude", "claude", claudeTask + "    stall_timeout: 10m\n", New("", ""), ""},
		{"built-in claude below its minimum", "claude", claudeTask + "    stall_timeout: 1m\n", New("", ""), `below runner "claude"'s min_stall_timeout of 5m0s`},
		{"built-in codex", "codex", codexTask + "    stall_timeout: 10m\n", New("", ""), ""},
		{"built-in codex below its minimum", "codex", codexTask + "    stall_timeout: 1m\n", New("", ""), `below runner "codex"'s min_stall_timeout of 5m0s`},
		{"project claude without stall_timeout", "claude", claudeTask, New(project, ""), ""},
	} {
		w := agentWF(t, c.runner, "p.md", c.extra)
		_, probs := Prepare(w, dir, c.reg)
		got := strings.Join(probs, "; ")
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: problems %q, want %q", c.name, got, c.want)
		}
	}

}
