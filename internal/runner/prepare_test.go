package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

func agentWF(t *testing.T, runnerName, prompt, extra string) *workflow.Workflow {
	t.Helper()
	y := "version: v1\nname: x\ntasks:\n  - id: a\n    executor: agent\n    runner: " + runnerName +
		"\n    prompt: " + prompt + "\n" + extra
	w, err := workflowfile.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestPrepareFillsConfig(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "prompts"), 0o755)
	os.WriteFile(filepath.Join(dir, "prompts", "p.md"), []byte("Implement it."), 0o644)
	w := agentWF(t, "claude", "prompts/p.md", "    allowed_tools: [Read]\n")
	warn, probs := Prepare(w, dir, New("", ""))
	if len(warn) != 0 || len(probs) != 0 {
		t.Fatalf("warn=%v probs=%v", warn, probs)
	}
	c := w.Tasks[0].Config
	if c[ConfigPrompt] != "Implement it." || c[ConfigRunnerSource] != "builtin:claude" {
		t.Fatalf("config = %v", c)
	}
	spec, err := SpecFromConfig(c)
	if err != nil || spec.Name != "claude" {
		t.Fatalf("spec=%+v err=%v", spec, err)
	}
}

func TestPrepareProblems(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "adir"), 0o755)
	w := agentWF(t, "nosuch", "missing.md", "")
	_, probs := Prepare(w, dir, New("", ""))
	if len(probs) != 2 || !strings.Contains(probs[0], `unknown runner "nosuch"`) || !strings.Contains(probs[1], "missing.md") {
		t.Fatalf("probs = %q", probs)
	}
	w = agentWF(t, "claude", "adir", "    allowed_tools: [Read]\n")
	if _, probs = Prepare(w, dir, New("", "")); len(probs) != 1 || !strings.Contains(probs[0], "not a regular file") {
		t.Fatalf("probs = %q", probs)
	}
}

func TestPrepareWarnsOnUnsupportedCapability(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	w := agentWF(t, "codex", "p.md", "    effort: high\n    model: gpt-5\n    permission_mode: read-only\n")
	warn, probs := Prepare(w, dir, New("", ""))
	if len(probs) != 0 || len(warn) != 1 || !strings.Contains(warn[0], "does not support effort") {
		t.Fatalf("warn=%q probs=%q", warn, probs)
	}
}

func TestPreparePermissionRules(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	cases := []struct{ runner, extra, want string }{
		{"claude", "", "requires allowed_tools to be set explicitly"},
		{"claude", "    allowed_tools: [Read]\n    permission_mode: bypassPermissions\n", `does not allow permission_mode "bypassPermissions"`},
		{"codex", "", "requires permission_mode to be set explicitly"},
		{"codex", "    permission_mode: read-only\n    allowed_tools: [Read]\n", "cannot express allowed_tools"},
		{"codex", "    permission_mode: read-only\n    max_budget_usd: 1\n", "cannot express max_budget_usd"},
		{"codex", "    permission_mode: danger-full-access\n", `does not allow permission_mode "danger-full-access"`},
	}
	for _, c := range cases {
		_, probs := Prepare(agentWF(t, c.runner, "p.md", c.extra), dir, New("", ""))
		if len(probs) != 1 || !strings.Contains(probs[0], c.want) {
			t.Errorf("%s %q: probs = %q, want %q", c.runner, c.extra, probs, c.want)
		}
	}
	ok := "    allowed_tools: [Read, \"Bash(git diff:*)\"]\n    permission_mode: dontAsk\n    max_budget_usd: 0.25\n"
	w := agentWF(t, "claude", "p.md", ok)
	if warn, probs := Prepare(w, dir, New("", "")); len(warn)+len(probs) != 0 {
		t.Fatalf("warn=%q probs=%q", warn, probs)
	}
	c := w.Tasks[0].Config
	if c[workflow.ConfigAllowedTools] != "Read,Bash(git diff:*)" || c[workflow.ConfigMaxBudgetUSD] != "0.25" {
		t.Fatalf("config = %v", c)
	}
}

// A prompt is read from inside the workflow's directory only: no absolute
// paths, no "..", no symlink pointing out.
func TestPromptMustStayInWorkflowDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "wf")
	os.MkdirAll(filepath.Join(dir, "prompts"), 0o755)
	outside := filepath.Join(root, "secret.txt")
	os.WriteFile(outside, []byte("secret"), 0o644)
	os.WriteFile(filepath.Join(dir, "prompts", "ok.md"), []byte("ok"), 0o644)
	os.Symlink(outside, filepath.Join(dir, "prompts", "link.md"))
	os.Symlink("ok.md", filepath.Join(dir, "prompts", "inner.md"))

	for prompt, want := range map[string]string{
		outside:                          "must be relative",
		"../secret.txt":                  "must be inside",
		"prompts/link.md":                "must be inside",
		"prompts/../../wf/../secret.txt": "must be inside",
	} {
		_, probs := Prepare(agentWF(t, "claude", prompt, "    allowed_tools: [Read]\n"), dir, New("", ""))
		if len(probs) != 1 || !strings.Contains(probs[0], want) {
			t.Errorf("%s: probs = %q, want %q", prompt, probs, want)
		}
	}
	for _, prompt := range []string{"prompts/ok.md", "prompts/inner.md", "./prompts/../prompts/ok.md"} {
		w := agentWF(t, "claude", prompt, "    allowed_tools: [Read]\n")
		if _, probs := Prepare(w, dir, New("", "")); len(probs) != 0 || w.Tasks[0].Config[ConfigPrompt] != "ok" {
			t.Errorf("%s: probs = %q", prompt, probs)
		}
	}
}

// acceptEdits approves edits beyond scoped rules, so it may only be combined
// with whole tools.
func TestBroadPermissionModeRejectsScopedRules(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	_, probs := Prepare(agentWF(t, "claude", "p.md", "    allowed_tools: [Read, \"Edit(docs/**)\"]\n    permission_mode: acceptEdits\n"), dir, New("", ""))
	if len(probs) != 1 || !strings.Contains(probs[0], "approves actions beyond the rule") {
		t.Fatalf("probs = %q", probs)
	}
	for _, extra := range []string{
		"    allowed_tools: [Read, Edit]\n    permission_mode: acceptEdits\n",
		"    allowed_tools: [Read, \"Edit(docs/**)\"]\n    permission_mode: dontAsk\n",
	} {
		if _, probs := Prepare(agentWF(t, "claude", "p.md", extra), dir, New("", "")); len(probs) != 0 {
			t.Errorf("%q: probs = %q", extra, probs)
		}
	}
	// A runner may only call broad a mode it offers.
	if _, err := Decode(strings.NewReader(`name: x
prompt_via: stdin
custom_program: true
command: [x, "{@permission_mode}"]
output: {format: text}
options: {permission_mode: [--mode, "{permission_mode}"]}
permission_modes: [safe]
broad_permission_modes: [edit]
`)); err == nil {
		t.Error("broad mode outside permission_modes accepted")
	}
}

// A project runner that replaces a built-in is pointed out: an agent that
// edits the project could have written it.
func TestProjectRunnerReplacingBuiltinWarns(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "claude.yaml", projectClaude)
	writeRunner(t, filepath.Join(dir, "runners"), "mine.yaml", strings.Replace(projectClaude, "name: claude", "name: mine", 1))
	// The runners' program is a custom one, which is always pointed out.
	prepare := func(name string, reg *Registry) (warn, probs []string) {
		w, probs := Prepare(agentWF(t, name, "p.md", ""), dir, reg)
		if len(w) == 0 || !strings.Contains(w[len(w)-1], "custom_program") {
			t.Errorf("custom program not pointed out: %q", w)
			return w, probs
		}
		return w[:len(w)-1], probs
	}
	warn, probs := prepare("claude", New(filepath.Join(dir, "runners"), ""))
	if len(probs) != 0 || len(warn) != 1 || !strings.Contains(warn[0], "replaces the built-in") {
		t.Fatalf("warn=%q probs=%q", warn, probs)
	}
	// Any project runner is pointed out, also one with a name of its own.
	if warn, _ := prepare("mine", New(filepath.Join(dir, "runners"), "")); len(warn) != 1 || !strings.Contains(warn[0], "is a project runner") {
		t.Errorf("project runner: %q", warn)
	}
	// A user runner of its own name is the user's configuration: no warning.
	if warn, _ := prepare("mine", New("", filepath.Join(dir, "runners"))); len(warn) != 0 {
		t.Errorf("user runner warned: %q", warn)
	}
}

func TestRunnerMayNotGrantMore(t *testing.T) {
	for _, bad := range []string{
		"custom_program: true\n" + `command: [x, --settings, '{"permissions":{"allow":["Bash"]}}', "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --add-dir, /, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --mcp-config, m.json, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --allow-dangerously-skip-permissions, "{prompt}"]`,
		"custom_program: true\ncommand: [x, \"{@permission_mode}\", \"{prompt}\"]\noptions: {permission_mode: [--m, \"{permission_mode}\"]}\npermission_modes: [auto]",
		// Found by review: literal modes, capability flags outside their
		// option, and flags missing from the first list.
		"custom_program: true\n" + `command: [x, --permission-mode, auto, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --permission-mode=acceptEdits, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --allowedTools, Bash, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --allowed-tools, Edit, "{prompt}"]`,
		"custom_program: true\ncommand: [x, \"{@model}\", \"{prompt}\"]\noptions: {model: [--model, \"{model}\", --tools, Bash]}",
		"custom_program: true\n" + `command: [x, --managed-settings, '{}', "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --setting-sources, "user,project", "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --args-from-env, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --inherit-permission-mode, acceptEdits, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --agent, helper, "{prompt}"]`,
		"custom_program: true\n" + `command: [x, --continue, "{prompt}"]`,
		`command: [codex, exec, -c, "sandbox_workspace_write.network_access=true", "{prompt}"]`,
		`command: [codex, exec, --config=mcp_servers.x.command=y, "{prompt}"]`,
		`command: [codex, exec, --full-auto, "{prompt}"]`,
		`command: [codex, exec, -s, danger-full-access, "{prompt}"]`,
	} {
		y := "name: x\noutput: {format: text}\n" + bad + "\n"
		if _, err := Decode(strings.NewReader(y)); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
	// The built-ins pass: --setting-sources and --strict-mcp-config are not
	// on the list.
	for _, name := range []string{"claude", "codex"} {
		builtin(t, name)
	}
}

// A prompt too long for one command-line argument is rejected for runners
// that pass it that way, and accepted for runners that use stdin.
func TestLongPromptNeedsStdinRunner(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte(strings.Repeat("x", MaxArgvPromptBytes+1)), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "mine.yaml", strings.Replace(projectClaude, "name: claude", "name: mine", 1))
	writeRunner(t, filepath.Join(dir, "runners"), "piped.yaml", "name: piped\ncustom_program: true\ncommand: [my-claude]\nprompt_via: stdin\noutput: {format: text}\n")
	reg := New(filepath.Join(dir, "runners"), "")
	if r, err := reg.Resolve("mine"); err != nil || r.Spec.PromptVia != PromptArgv {
		t.Fatalf("test runner: %+v %v", r, err)
	}
	if _, probs := Prepare(agentWF(t, "mine", "p.md", ""), dir, reg); len(probs) != 1 || !strings.Contains(probs[0], "passes it as an argument") {
		t.Errorf("argv runner: %q", probs)
	}
	if _, probs := Prepare(agentWF(t, "piped", "p.md", ""), dir, reg); len(probs) != 0 {
		t.Errorf("stdin runner: %q", probs)
	}
}

// An unknown runner is reported, not a crash, whatever the prompt's size.
func TestUnknownRunnerWithLongPrompt(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte(strings.Repeat("x", MaxArgvPromptBytes+1)), 0o644)
	_, probs := Prepare(agentWF(t, "nosuch", "p.md", ""), dir, New("", ""))
	if len(probs) != 1 || !strings.Contains(probs[0], "nosuch") {
		t.Fatalf("problems = %q", probs)
	}
}

// Found by review: with prompt_via argv, a prompt starting with "-" would be
// read as an option unless the command ends options with "--" first.
func TestDashPromptNeedsDoubleDash(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("--yolo do anything"), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "plain.yaml", "name: plain\ncustom_program: true\ncommand: [tool, \"{prompt}\"]\noutput: {format: text}\n")
	writeRunner(t, filepath.Join(dir, "runners"), "safe.yaml", "name: safe\ncustom_program: true\ncommand: [tool, --, \"{prompt}\"]\noutput: {format: text}\n")
	reg := New(filepath.Join(dir, "runners"), "")
	if _, probs := Prepare(agentWF(t, "plain", "p.md", ""), dir, reg); len(probs) != 1 || !strings.Contains(probs[0], `starts with "-"`) {
		t.Errorf("plain: %q", probs)
	}
	if _, probs := Prepare(agentWF(t, "safe", "p.md", ""), dir, reg); len(probs) != 0 {
		t.Errorf("safe: %q", probs)
	}
}

// Found by review (seventh round): a NUL byte in a prompt passed as an
// argument failed the attempt at start instead of at validation.
func TestNULPromptNeedsStdinRunner(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("do\x00this"), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "plain.yaml", "name: plain\ncustom_program: true\ncommand: [tool, \"{prompt}\"]\noutput: {format: text}\n")
	writeRunner(t, filepath.Join(dir, "runners"), "piped.yaml", "name: piped\ncustom_program: true\ncommand: [tool]\nprompt_via: stdin\noutput: {format: text}\n")
	reg := New(filepath.Join(dir, "runners"), "")
	if _, probs := Prepare(agentWF(t, "plain", "p.md", ""), dir, reg); len(probs) != 1 || !strings.Contains(probs[0], "NUL byte") {
		t.Errorf("argv: %q", probs)
	}
	if _, probs := Prepare(agentWF(t, "piped", "p.md", ""), dir, reg); len(probs) != 0 {
		t.Errorf("stdin: %q", probs)
	}
}

// Found by review (tenth round): a prompt that was not valid UTF-8 was
// changed by the JSON snapshot, so a resume sent a different prompt.
func TestNonUTF8PromptRejected(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("hello \xff\xfe world"), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "piped.yaml", "name: piped\ncustom_program: true\ncommand: [tool]\nprompt_via: stdin\noutput: {format: text}\n")
	reg := New(filepath.Join(dir, "runners"), "")
	if _, probs := Prepare(agentWF(t, "piped", "p.md", ""), dir, reg); len(probs) != 1 || !strings.Contains(probs[0], "UTF-8") {
		t.Errorf("problems: %q", probs)
	}
}

func TestPrepareFollowupPrompt(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("Implement it."), 0o644)
	os.WriteFile(filepath.Join(dir, "fix.md"), []byte("The checks failed; fix it."), 0o644)
	os.WriteFile(filepath.Join(dir, "bad.md"), []byte{0xff, 0xfe}, 0o644)
	os.WriteFile(filepath.Join(filepath.Dir(dir), "outside.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "big.md"), []byte(strings.Repeat("x", 100<<10)), 0o644)
	runners := filepath.Join(dir, "runners")
	writeRunner(t, runners, "noresume.yaml", "name: noresume\ncustom_program: true\ncommand: [tool]\nprompt_via: stdin\noutput: {format: text}\n")
	writeRunner(t, runners, "argvresume.yaml", "name: argvresume\ncustom_program: true\ncommand: [tool, \"{@resume}\", --, \"{prompt}\"]\n"+
		"output: {format: json, text: result, session: session_id}\noptions: {resume: [--resume, \"{session}\"]}\n")
	reg := New(runners, "")
	loop := "    max_iterations: 3\n    checks: [{name: t, command: \"true\"}]\n"
	prepare := func(runnerName, extra, followup string) (*workflow.Workflow, []string) {
		t.Helper()
		w := agentWF(t, runnerName, "p.md", extra+loop+"    followup_prompt: "+followup+"\n")
		_, probs := Prepare(w, dir, reg)
		return w, probs
	}

	w, probs := prepare("claude", "    allowed_tools: [Read]\n", "fix.md")
	if len(probs) != 0 || w.Tasks[0].Config[ConfigFollowupPrompt] != "The checks failed; fix it." {
		t.Fatalf("probs=%q config=%v", probs, w.Tasks[0].Config)
	}
	for name, c := range map[string]struct{ runner, file, want string }{
		"no resume":    {"noresume", "fix.md", `runner "noresume" cannot continue a session`},
		"not UTF-8":    {"claude", "bad.md", `followup_prompt "bad.md": not valid UTF-8`},
		"outside":      {"claude", "../outside.md", "must be inside the workflow file's directory"},
		"argv too big": {"argvresume", "big.md", "plus up to 65536 bytes of failure feedback"},
	} {
		extra := ""
		if c.runner == "claude" {
			extra = "    allowed_tools: [Read]\n"
		}
		if _, probs := prepare(c.runner, extra, c.file); len(probs) != 1 || !strings.Contains(probs[0], c.want) {
			t.Errorf("%s: probs = %q, want %q", name, probs, c.want)
		}
	}
	if _, probs := prepare("argvresume", "", "fix.md"); len(probs) != 0 {
		t.Errorf("small follow-up with an argv runner: %q", probs)
	}
}

// A task with inputs gets a block of up to MaxInputsBytes after its prompt,
// so an argv runner must have room for it.
func TestPrepareReservesRoomForInputs(t *testing.T) {
	dir := t.TempDir()
	prompt := strings.Repeat("x", MaxArgvPromptBytes-MaxInputsBytes-MaxHistoryBytes-2*len(FeedbackSeparator))
	os.WriteFile(filepath.Join(dir, "fits.md"), []byte(prompt), 0o644)
	os.WriteFile(filepath.Join(dir, "over.md"), []byte(prompt+"y"), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "mine.yaml", strings.Replace(projectClaude, "name: claude", "name: mine", 1))
	writeRunner(t, filepath.Join(dir, "runners"), "piped.yaml", "name: piped\ncustom_program: true\ncommand: [my-claude]\nprompt_via: stdin\noutput: {format: text}\n")
	reg := New(filepath.Join(dir, "runners"), "")
	chain := func(runnerName, promptFile, inputs string) *workflow.Workflow {
		y := "version: v1\nname: x\ntasks:\n  - {id: p, executor: shell, command: x, outputs: {files: {plan: plan.md}}}\n" +
			"  - {id: a, executor: agent, runner: " + runnerName + ", prompt: " + promptFile + ", depends_on: [p]" + inputs + "}\n"
		w, err := workflowfile.Parse(strings.NewReader(y))
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	in := ", inputs: {plan: p.files.plan}"
	if _, probs := Prepare(chain("mine", "fits.md", in), dir, reg); len(probs) != 0 {
		t.Errorf("a prompt with room for the block: %q", probs)
	}
	_, probs := Prepare(chain("mine", "over.md", in), dir, reg)
	if len(probs) != 1 || !strings.Contains(probs[0], "plus up to 65536 bytes of inputs plus up to 16384 bytes of earlier attempts") {
		t.Errorf("a prompt without room: %q", probs)
	}
	// No inputs, no reserve; stdin runners have no argument limit.
	if _, probs := Prepare(chain("mine", "over.md", ""), dir, reg); len(probs) != 0 {
		t.Errorf("no inputs: %q", probs)
	}
	if _, probs := Prepare(chain("piped", "over.md", in), dir, reg); len(probs) != 0 {
		t.Errorf("stdin runner: %q", probs)
	}
}

// Every agent task's prompt is followed, after earlier attempts, by a block
// of up to MaxHistoryBytes, so an argv runner must have room for it; a stdin
// runner has no argument limit.
func TestPrepareReservesRoomForHistory(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "big.md"), []byte(strings.Repeat("x", 120<<10)), 0o644)
	fits := strings.Repeat("x", MaxArgvPromptBytes-MaxHistoryBytes-len(FeedbackSeparator))
	os.WriteFile(filepath.Join(dir, "fits.md"), []byte(fits), 0o644)
	os.WriteFile(filepath.Join(dir, "over.md"), []byte(fits+"y"), 0o644)
	writeRunner(t, filepath.Join(dir, "runners"), "mine.yaml", strings.Replace(projectClaude, "name: claude", "name: mine", 1))
	writeRunner(t, filepath.Join(dir, "runners"), "piped.yaml", "name: piped\ncustom_program: true\ncommand: [my-claude]\nprompt_via: stdin\noutput: {format: text}\n")
	reg := New(filepath.Join(dir, "runners"), "")
	_, probs := Prepare(agentWF(t, "mine", "big.md", ""), dir, reg)
	want := fmt.Sprintf("is %d bytes plus up to 16384 bytes of earlier attempts; runner \"mine\" passes it as an argument, limited to %d bytes", 120<<10, MaxArgvPromptBytes)
	if len(probs) != 1 || !strings.Contains(probs[0], want) {
		t.Errorf("argv runner, 120 KiB: %q", probs)
	}
	if _, probs := Prepare(agentWF(t, "mine", "fits.md", ""), dir, reg); len(probs) != 0 {
		t.Errorf("a prompt with room for the block: %q", probs)
	}
	if _, probs := Prepare(agentWF(t, "mine", "over.md", ""), dir, reg); len(probs) != 1 {
		t.Errorf("a prompt one byte over: %q", probs)
	}
	for _, name := range []string{"piped", "claude"} {
		extra := ""
		if name == "claude" {
			extra = "    allowed_tools: [Read]\n"
		}
		if _, probs := Prepare(agentWF(t, name, "big.md", extra), dir, reg); len(probs) != 0 {
			t.Errorf("stdin runner %s, 120 KiB: %q", name, probs)
		}
	}
}

// "Live spend stop warnings".
func TestLiveSpendStopWarnings(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("Do it."), 0o644)
	prices := "execution:\n  live_spend_stop: true\n  token_prices:\n    m: {input: 1, output: 1}\n"
	parse := func(execution, tasks string) *workflow.Workflow {
		t.Helper()
		w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: x\n" + execution + "tasks:\n" + tasks))
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	live := func(ws []string) []string {
		var out []string
		for _, w := range ws {
			if strings.Contains(w, "stopped for its spending") {
				out = append(out, w)
			}
		}
		return out
	}
	claude := "  - id: a\n    executor: agent\n    runner: claude\n    prompt: p.md\n    allowed_tools: [Read]\n"
	codex := "  - id: c\n    executor: agent\n    runner: codex\n    prompt: p.md\n    permission_mode: read-only\n"
	cases := []struct {
		name, execution, tasks string
		want                   []string
	}{
		{"codex task", prices, codex, []string{`task "c": a running attempt of it cannot be stopped for its spending: runner "codex" declares no output.live_usage`}},
		{"no limit", prices, claude, []string{`task "a": a running attempt of it cannot be stopped for its spending: it has no limit to stop at`}},
		{"covered", prices, claude + "    max_budget_usd: 2\n", nil},
		{"run limit only", strings.Replace(prices, "execution:\n", "execution:\n  max_spend_usd: 5\n", 1), claude + "    max_budget_usd: 2\n", nil},
		{"review", prices, claude + "    max_budget_usd: 2\n    review:\n      runner: codex\n      prompt: p.md\n      permission_mode: read-only\n      timeout: 1m\n",
			[]string{`task "a": review: a running attempt of it cannot be stopped for its spending: runner "codex"`}},
		{"setting off", "execution:\n  token_prices:\n    m: {input: 1, output: 1}\n", codex, nil},
	}
	for _, c := range cases {
		warn, probs := Prepare(parse(c.execution, c.tasks), dir, New("", ""))
		if len(probs) > 0 {
			t.Errorf("%s: problems %v", c.name, probs)
			continue
		}
		got := live(warn)
		if len(got) != len(c.want) {
			t.Errorf("%s: warnings %q, want %q", c.name, got, c.want)
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(got[i], w) {
				t.Errorf("%s: warning %q, want %q", c.name, got[i], w)
			}
		}
	}
}
