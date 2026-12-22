package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A prompt agy would read as one of its commands is refused at preparation,
// before any run starts: the task's prompt, its follow-up and a review's.
func TestPrepareAgyCommandPrompt(t *testing.T) {
	dir := t.TempDir()
	writeRunner(t, filepath.Join(dir, "runners"), "agy.yaml", strings.Replace(agyRunner, "name: a\n", "name: agy\n", 1))
	reg := New(filepath.Join(dir, "runners"), "")
	for name, body := range map[string]string{"ok.md": "Implement it; then run /config.", "slash.md": "\n  /config"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mode := "    permission_mode: accept-edits\n"
	loop := "    max_iterations: 3\n    checks: [{name: t, command: \"true\"}]\n"
	review := func(prompt string) string {
		return "    review:\n      runner: agy\n      permission_mode: plan\n      prompt: " + prompt + "\n"
	}
	cases := []struct{ name, prompt, extra, want string }{
		{"ok", "ok.md", review("ok.md") + loop + "    followup_prompt: ok.md\n", ""},
		{"prompt", "slash.md", "", `task "a": prompt "slash.md": the prompt starts with "/"`},
		{"followup", "ok.md", loop + "    followup_prompt: slash.md\n", `task "a": followup_prompt "slash.md": the prompt starts with "/"`},
		{"review", "ok.md", review("slash.md"), `task "a": review: review prompt "slash.md": the prompt starts with "/"`},
	}
	for _, c := range cases {
		_, probs := Prepare(agentWF(t, "agy", c.prompt, mode+c.extra), dir, reg)
		if c.want == "" {
			if len(probs) != 0 {
				t.Errorf("%s: probs = %q", c.name, probs)
			}
			continue
		}
		if len(probs) != 1 || !strings.Contains(probs[0], c.want) || !strings.Contains(probs[0], "agy would read") ||
			strings.Contains(probs[0], "not started") {
			t.Errorf("%s: probs = %q, want %q", c.name, probs, c.want)
		}
	}
}
