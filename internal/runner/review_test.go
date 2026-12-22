package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const modeRunner = "name: x\ncustom_program: true\ncommand: [x, \"{@tools}\", \"{@permission_mode}\", --, \"{prompt}\"]\noutput: {format: text}\n" +
	"options: {permission_mode: [--mode, \"{permission_mode}\"], tools: [--tools, \"{tools}\"]}\npermission_modes: [safe, edit, all]\nbroad_permission_modes: [all]\n"

func TestReadOnlyDeclaration(t *testing.T) {
	s, err := decode(t, modeRunner+"read_only: {permission_modes: [safe], tools: [Read, mcp__fs.read]}\n")
	if err != nil {
		t.Fatal(err)
	}
	if s.ReadOnly == nil || s.ReadOnly.PermissionModes[0] != "safe" || len(s.ReadOnly.Tools) != 2 {
		t.Fatalf("read_only = %+v", s.ReadOnly)
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"empty":            {modeRunner + "read_only: {}\n", "read_only must list permission_modes, tools or both"},
		"unknown mode":     {modeRunner + "read_only: {permission_modes: [nosuch]}\n", "is not one of permission_modes"},
		"broad mode":       {modeRunner + "read_only: {permission_modes: [all]}\n", "is a broad permission mode"},
		"tool rule":        {modeRunner + "read_only: {tools: [\"Bash(ls:*)\"]}\n", "must be a tool name"},
		"wildcard":         {modeRunner + "read_only: {tools: [\"*\"]}\n", "must be a tool name"},
		"unknown key":      {modeRunner + "read_only: {modes: [safe]}\n", "modes"},
		"modes, no option": {"name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\nread_only: {permission_modes: [safe]}\n", "read_only.permission_modes requires options.permission_mode"},
		"tools, no option": {"name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\nread_only: {tools: [Read]}\n", "read_only.tools requires options.tools"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestBuiltinReadOnly(t *testing.T) {
	reg := New("", "")
	claude, err := reg.Resolve("claude")
	if err != nil {
		t.Fatal(err)
	}
	if ro := claude.Spec.ReadOnly; ro == nil || strings.Join(ro.PermissionModes, ",") != "dontAsk,plan" || strings.Join(ro.Tools, ",") != "Read,Grep,Glob" {
		t.Errorf("claude read_only = %+v", claude.Spec.ReadOnly)
	}
	codex, err := reg.Resolve("codex")
	if err != nil {
		t.Fatal(err)
	}
	if ro := codex.Spec.ReadOnly; ro == nil || strings.Join(ro.PermissionModes, ",") != "read-only" || len(ro.Tools) != 0 {
		t.Errorf("codex read_only = %+v", codex.Spec.ReadOnly)
	}
}

func reviewWF(t *testing.T, review string) (dir string, problems, warnings []string, cfg map[string]string) {
	t.Helper()
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "r.md"), []byte("Review the change."), 0o644)
	w := agentWF(t, "codex", "p.md", "    permission_mode: workspace-write\n    review: "+review+"\n")
	warnings, problems = Prepare(w, dir, New(filepath.Join(dir, "runners"), ""))
	if w.Tasks[0].Review != nil {
		cfg = w.Tasks[0].Review.Config
	}
	return dir, problems, warnings, cfg
}

// A review whose runner, mode and tools are read-only is prepared: its
// prompt text and frozen runner are in its config. Anything that could
// write is refused, as an error.
func TestPrepareReview(t *testing.T) {
	_, probs, _, cfg := reviewWF(t, "{runner: claude, prompt: r.md, permission_mode: plan, allowed_tools: [Read, Grep]}")
	if len(probs) != 0 || cfg[ConfigPrompt] != "Review the change." || cfg[ConfigRunnerSource] != "builtin:claude" {
		t.Fatalf("probs=%q cfg=%v", probs, cfg)
	}
	if spec, err := SpecFromConfig(cfg); err != nil || spec.Name != "claude" {
		t.Fatalf("frozen spec: %v %v", spec, err)
	}
	if _, probs, _, _ := reviewWF(t, "{runner: codex, prompt: r.md, permission_mode: read-only}"); len(probs) != 0 {
		t.Errorf("codex read-only: %q", probs)
	}

	for name, c := range map[string]struct{ review, want string }{
		"no mode":         {"{runner: codex, prompt: r.md}", `permission_mode is required; runner "codex" is read-only only in read-only`},
		"writing mode":    {"{runner: codex, prompt: r.md, permission_mode: workspace-write}", `permission_mode "workspace-write" can change files`},
		"claude edits":    {"{runner: claude, prompt: r.md, permission_mode: acceptEdits, allowed_tools: [Read]}", `permission_mode "acceptEdits" can change files`},
		"writing tool":    {"{runner: claude, prompt: r.md, permission_mode: plan, allowed_tools: [Read, Edit]}", `tool "Edit" in allowed_tools can change files`},
		"tool rule":       {"{runner: claude, prompt: r.md, permission_mode: plan, allowed_tools: [\"Bash(git diff:*)\"]}", `tool "Bash" in allowed_tools`},
		"no tools":        {"{runner: claude, prompt: r.md, permission_mode: plan}", "allowed_tools is required"},
		"unknown runner":  {"{runner: nosuch, prompt: r.md}", `review: unknown runner "nosuch"`},
		"missing prompt":  {"{runner: codex, prompt: nope.md, permission_mode: read-only}", `review: prompt "nope.md"`},
		"undeclared ro":   {"{runner: plain, prompt: r.md}", `runner "plain" declares no read_only, so it cannot review`},
		"argv too narrow": {"{runner: argv, prompt: r.md, permission_mode: safe}", "review prompt"},
	} {
		d := t.TempDir()
		os.WriteFile(filepath.Join(d, "p.md"), []byte("x"), 0o644)
		os.WriteFile(filepath.Join(d, "r.md"), []byte("Review."), 0o644)
		os.MkdirAll(filepath.Join(d, "runners"), 0o755)
		os.WriteFile(filepath.Join(d, "runners", "plain.yaml"), []byte("name: plain\nprompt_via: stdin\ncustom_program: true\ncommand: [plain]\noutput: {format: text}\n"), 0o644)
		os.WriteFile(filepath.Join(d, "runners", "argv.yaml"), []byte("name: argv\ncustom_program: true\ncommand: [x, \"{@permission_mode}\", \"{prompt}\"]\noutput: {format: text}\n"+
			"options: {permission_mode: [--mode, \"{permission_mode}\"]}\npermission_modes: [safe]\nread_only: {permission_modes: [safe]}\n"), 0o644)
		w := agentWF(t, "codex", "p.md", "    permission_mode: workspace-write\n    review: "+c.review+"\n")
		_, probs := Prepare(w, d, New(filepath.Join(d, "runners"), ""))
		if !strings.Contains(strings.Join(probs, "\n"), c.want) {
			t.Errorf("%s: problems = %q, want %q", name, probs, c.want)
		}
	}
}
