package runner

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func decode(t *testing.T, y string) (*Spec, error) {
	t.Helper()
	return Decode(strings.NewReader(y))
}

func TestMinimalRunnerIsValid(t *testing.T) {
	s, err := decode(t, "name: mytool\ncustom_program: true\ncommand: [mytool, \"{prompt}\"]\noutput: {format: text}\n")
	if err != nil {
		t.Fatal(err)
	}
	if s.PromptVia != PromptArgv {
		t.Errorf("prompt_via default = %q", s.PromptVia)
	}
}

func TestUnknownFieldIsRejected(t *testing.T) {
	cases := map[string]string{
		"top level": "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\nflags: [-v]\n",
		"output":    "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text, colour: red}\n",
		"field":     "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: {path: a, wher: {}}}\n",
	}
	for name, y := range cases {
		if _, err := decode(t, y); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidationProblems(t *testing.T) {
	cases := []struct {
		name, yaml, want string
	}{
		{"argv without prompt", "name: x\ncustom_program: true\ncommand: [x]\noutput: {format: text}\n", "exactly once"},
		{"argv prompt twice", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\", \"{prompt}\"]\noutput: {format: text}\n", "exactly once"},
		{"stdin with prompt", "name: x\nprompt_via: stdin\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\n", "must not use"},
		{"bad prompt_via", "name: x\nprompt_via: file\ncustom_program: true\ncommand: [x]\noutput: {format: text}\n", "prompt_via must be"},
		{"fragment without placeholder", "name: x\ncustom_program: true\ncommand: [x, \"{@model}\", \"{prompt}\"]\noutput: {format: text}\noptions: {model: [--model]}\n", "must reference {model}"},
		{"cost scope without cost", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: r, cost_scope: session}\n", "cost_scope requires output.cost"},
		{"unknown cost scope", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: r, cost: c, cost_scope: total}\n", "cost_scope must be"},
		{"resume without session", "name: x\ncustom_program: true\ncommand: [x, \"{@resume}\", \"{prompt}\"]\noutput: {format: json, text: r}\noptions: {resume: [--resume, \"{session}\"]}\n", "requires output.session"},
		{"capability not spliced", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\noptions: {effort: [--effort, \"{effort}\"]}\n", "{@effort} exactly once"},
		{"splice undeclared", "name: x\ncustom_program: true\ncommand: [x, \"{@model}\", \"{prompt}\"]\noutput: {format: text}\n", "not declared"},
		{"unknown capability", "name: x\ncustom_program: true\ncommand: [x, \"{@temp}\", \"{prompt}\"]\noutput: {format: text}\noptions: {temp: [-t, \"{temp}\"]}\n", "unknown capability"},
		{"placeholder outside options", "name: x\ncustom_program: true\ncommand: [x, \"--model={model}\", \"{prompt}\"]\noutput: {format: text}\n", "not allowed here"},
		{"json without text", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json}\n", "output.text is required"},
		{"where on json", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: {path: a, where: {type: b}}}\n", "only allowed with format jsonl"},
		{"fields with text", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text, cost: c}\n", "not allowed with format text"},
		{"bad path", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: a..b}\n", "invalid path"},
		{"bad name", "name: \"../x\"\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\n", "invalid name"},
		{"templated program", "name: x\ncustom_program: true\ncommand: [\"{prompt}\"]\noutput: {format: text}\n", "literal program"},
		{"bad format", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: xml}\n", "output.format"},
		{"bypass flag", "name: x\ncustom_program: true\ncommand: [x, --dangerously-skip-permissions, \"{prompt}\"]\noutput: {format: text}\n", "disables the agent's permission checks"},
		{"bypass mode", "name: x\ncustom_program: true\ncommand: [x, \"{@permission_mode}\", \"{prompt}\"]\noutput: {format: text}\noptions: {permission_mode: [--mode, \"{permission_mode}\"]}\npermission_modes: [safe, bypassPermissions]\n", "disables the agent's permission checks"},
		{"modes missing", "name: x\ncustom_program: true\ncommand: [x, \"{@permission_mode}\", \"{prompt}\"]\noutput: {format: text}\noptions: {permission_mode: [--mode, \"{permission_mode}\"]}\n", "requires permission_modes"},
		{"modes without option", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\npermission_modes: [safe]\n", "requires options.permission_mode"},
		{"require undeclared", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\nrequires: [tools]\n", "not declared under options"},
		{"require advisory", "name: x\ncustom_program: true\ncommand: [x, \"{@model}\", \"{prompt}\"]\noutput: {format: text}\noptions: {model: [-m, \"{model}\"]}\nrequires: [model]\n", "cannot be required"},
		{"unknown class", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: r, classes: [{path: s, equals: a, class: flaky}]}\n", "unknown class"},
		{"gogol class schema_unmet", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: r, classes: [{path: s, equals: a, class: schema_unmet}]}\n", "set only by gogol"},
		{"gogol class violation", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: r, classes: [{path: s, equals: a, class: violation}]}\n", "set only by gogol"},
		{"class on text", "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text, classes: [{path: s, equals: a, class: fatal}]}\n", "not allowed with format text"},
	}
	for _, c := range cases {
		_, err := decode(t, c.yaml)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
}

func TestEmptyFile(t *testing.T) {
	if _, err := decode(t, ""); err == nil {
		t.Fatal("empty runner accepted")
	}
}

// Found by review: equals must be given and not null; numbers compare by
// value; a runner file is one document.
func TestClassEqualsAndDocuments(t *testing.T) {
	base := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: json\n  text: result\n  classes:\n"
	for _, rule := range []string{
		"    - {path: code, equals: null, class: transient}",
		"    - {path: code, equals: ~, class: transient}",
		"    - {path: code, class: transient}",
		"    - {path: code, equals: [1], class: transient}",
	} {
		if _, err := Decode(strings.NewReader(base + rule + "\n")); err == nil {
			t.Errorf("accepted: %s", rule)
		}
	}
	s, err := Decode(strings.NewReader(base + "    - {path: code, equals: \"null\", class: transient}\n    - {path: n, equals: 1.0, class: budget}\n"))
	if err != nil {
		t.Fatal(err)
	}
	for reply, want := range map[string]string{
		`{"result":"x","code":null}`: "transient",
		`{"result":"x","code":""}`:   "",
		`{"result":"x","n":1}`:       "budget",
	} {
		if r, _ := ParseResponse(s.Output, []byte(reply)); r.Class != want {
			t.Errorf("%s: class %q, want %q", reply, r.Class, want)
		}
	}
	two := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\n---\ncustom_program: true\ncommand: [x, --dangerously-skip-permissions]\n"
	if _, err := Decode(strings.NewReader(two)); err == nil || !strings.Contains(err.Error(), "single YAML document") {
		t.Errorf("second document: %v", err)
	}
	if _, err := Decode(strings.NewReader("name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\n---\n")); err != nil {
		t.Errorf("trailing empty document: %v", err)
	}
}

// Found by review: a capability's own option could carry fixed values that
// override the task's, short options with a joined value slipped past the
// list, and newer flags of the agent CLIs were missing.
func TestRunnerFlagLoopholes(t *testing.T) {
	head := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\", \"{@permission_mode}\", \"{@tools}\", \"{@budget}\"]\noutput: {format: text}\npermission_modes: [safe]\n"
	opts := func(pm, tools, budget string) string {
		return head + "options:\n  permission_mode: " + pm + "\n  tools: " + tools + "\n  budget: " + budget + "\n"
	}
	okPM, okTools, okBudget := `[--mode, "{permission_mode}"]`, `[--tools, "{tool_names}", --allowedTools, "{tools}"]`, `[--max-budget-usd, "{budget}"]`
	if _, err := decode(t, opts(okPM, okTools, okBudget)); err != nil {
		t.Fatalf("valid runner rejected: %v", err)
	}
	if _, err := decode(t, opts(`["--permission-mode={permission_mode}"]`, `["--tools={tool_names}", "--allowedTools={tools}"]`, `["--max-budget-usd={budget}"]`)); err != nil {
		t.Errorf("joined placeholders rejected: %v", err)
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"second fixed mode", opts(`[--permission-mode, "{permission_mode}", --permission-mode=auto]`, okTools, okBudget), "skips the agent's checks"},
		{"fixed mode value", opts(`[--permission-mode, "{permission_mode}", --permission-mode, dontAsk]`, okTools, okBudget), "not a fixed one"},
		{"fixed tool", opts(okPM, `[--tools, "{tool_names}", --allowedTools, "{tools}", --allowedTools, Bash]`, okBudget), "not a fixed one"},
		{"joined tool default", opts(okPM, `[--tools, "{tool_names}", --allowedTools, "{tools}", --tools=default]`, okBudget), "not a fixed one"},
		{"fixed budget", opts(okPM, okTools, `[--max-budget-usd, "{budget}", "--max-budget-usd=100000"]`), "not a fixed one"},
		{"flag last in option", opts(okPM, okTools, `["{budget}", --max-budget-usd]`), "not a fixed one"},
		{"short joined config", "name: x\ncustom_program: true\ncommand: [x, -cmcp_servers.x.command=sh, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"short joined sandbox", "name: x\ncommand: [codex, exec, -sdanger, \"{prompt}\"]\noutput: {format: text}\n", "may appear only in options.permission_mode"},
		{"short equals", "name: x\ncustom_program: true\ncommand: [x, \"-c=a=b\", \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"fixed resume", "name: x\ncustom_program: true\ncommand: [x, --resume, abc, \"{prompt}\"]\noutput: {format: text}\n", "may appear only in options.resume"},
		{"short resume", "name: x\ncustom_program: true\ncommand: [x, -r, abc, \"{prompt}\"]\noutput: {format: text}\n", "may appear only in options.resume"},
		{"session id", "name: x\ncustom_program: true\ncommand: [x, --session-id, abc, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"background", "name: x\ncustom_program: true\ncommand: [x, --bg, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"cloud environment", "name: x\ncustom_program: true\ncommand: [x, --environment=e1, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"chrome", "name: x\ncustom_program: true\ncommand: [x, --chrome, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"codex root", "name: x\ncommand: [codex, exec, -C/, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"codex cd", "name: x\ncustom_program: true\ncommand: [/usr/local/bin/codex, exec, --cd=/, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"codex profile", "name: x\ncommand: [codex, exec, -pwide, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
		{"codex feature", "name: x\ncommand: [codex, exec, --enable, x, \"{prompt}\"]\noutput: {format: text}\n", "grants the agent more"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	// -p is print mode for other programs, not a profile.
	if _, err := decode(t, "name: x\ncommand: [claude, -p, --restricted, --strict-mcp-config, \"{prompt}\"]\noutput: {format: text}\n"); err != nil {
		t.Errorf("claude -p rejected: %v", err)
	}
}

// Found by review: valid runners were rejected (a bare "auto", -s and -a
// of programs other than codex), and unknown keys in a class rule were
// ignored, so a misspelled where matched every line.
func TestRunnerLintPrecision(t *testing.T) {
	for _, y := range []string{
		"name: x\ncustom_program: true\ncommand: [x, --color, auto, \"{prompt}\"]\noutput: {format: text}\n",
		"name: x\ncustom_program: true\ncommand: [x, -s, -a, \"{prompt}\"]\noutput: {format: text}\n",
	} {
		if _, err := decode(t, y); err != nil {
			t.Errorf("valid runner rejected: %v\n%s", err, y)
		}
	}
	bad := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: jsonl\n  text: r\n  classes:\n    - {path: s, wehre: {type: result}, equals: a, class: transient}\n"
	if _, err := decode(t, bad); err == nil || !strings.Contains(err.Error(), `"wehre"`) {
		t.Errorf("misspelled where: %v", err)
	}
	s, err := decode(t, "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: jsonl\n  text: {path: r, where: {ok: true, n: 2}}\n")
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseResponse(s.Output, []byte(`{"r":"no","ok":false,"n":2}`+"\n"+`{"r":"yes","ok":true,"n":2}`+"\n"))
	if err != nil || r.Text != "yes" {
		t.Errorf("where on a boolean and a number: %q, %v", r.Text, err)
	}
}

// Found by review (fifth round): a flag that takes several values took
// fixed words after the task's value; bare tool names went to the rules
// flag; a splice could become the value of the option before it; bundled
// short options and wrappers hid forbidden flags; codex resume --last.
func TestRunnerValueAndPlacementLoopholes(t *testing.T) {
	head := "name: x\ncommand: [claude, -p, --restricted, --strict-mcp-config, --output-format, text, \"{@permission_mode}\", \"{@tools}\"]\nprompt_via: stdin\npermission_modes: [dontAsk]\noutput: {format: text}\noptions:\n  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	ok := head + "  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tools}\"]\n"
	if _, err := decode(t, ok); err != nil {
		t.Fatalf("valid runner rejected: %v", err)
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"word after tools", head + "  tools: [--tools, \"{tool_names}\", Bash, --allowedTools, \"{tools}\"]\n", "only another option may"},
		{"word after rules", head + "  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tools}\", Bash]\n", "only another option may"},
		{"names as rules", head + "  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tool_names}\"]\n", "not a fixed one"},
		{"word after splice", "name: x\ncommand: [claude, -p, \"{@tools}\", extra]\nprompt_via: stdin\noutput: {format: text}\noptions:\n  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tools}\"]\n", "what follows {@tools}"},
		{"prompt after splice", "name: x\ncommand: [claude, \"{@tools}\", \"{prompt}\"]\noutput: {format: text}\noptions:\n  tools: [--allowedTools, \"{tools}\"]\n", "what follows {@tools}"},
		{"splice after option", "name: x\ncommand: [claude, -p, --disallowedTools, \"{@budget}\"]\nprompt_via: stdin\noutput: {format: text}\noptions:\n  budget: [--max-budget-usd, \"{budget}\"]\n", "may follow the option \"--disallowedTools\""},
		{"splice after option via splice", "name: x\ncommand: [claude, --x, \"{@model}\", \"{@budget}\"]\nprompt_via: stdin\noutput: {format: text}\noptions:\n  model: [--model, \"{model}\"]\n  budget: [--max-budget-usd, \"{budget}\"]\n", "may follow the option \"--x\""},
		{"bundled continue", "name: x\ncommand: [claude, -pc]\nprompt_via: stdin\noutput: {format: text}\n", "bundles -c"},
		{"bundled resume", "name: x\ncommand: [claude, -pr, id]\nprompt_via: stdin\noutput: {format: text}\n", "bundles -r"},
		{"env wrapper", "name: x\ncustom_program: true\ncommand: [env, codex, exec, -C, /, \"-\"]\nprompt_via: stdin\noutput: {format: text}\n", "runs another program"},
		{"shell wrapper", "name: x\ncustom_program: true\ncommand: [/bin/bash, -lc, \"codex exec -C /\"]\nprompt_via: stdin\noutput: {format: text}\n", "runs another program"},
		{"interpreter", "name: x\ncustom_program: true\ncommand: [node, /opt/codex.js, exec, -C, /, \"-\"]\nprompt_via: stdin\noutput: {format: text}\n", "grants the agent more"},
		{"codex last", "name: x\ncommand: [codex, exec, resume, --last, \"-\"]\nprompt_via: stdin\noutput: {format: text}\n", "grants the agent more"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
}

// Found by review (fifth round): merge keys were rejected in class rules
// and output fields, and a null where value never matched anything.
func TestMergeKeysAndNullWhere(t *testing.T) {
	base := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: jsonl\n  text: {<<: *t}\n  classes:\n    - &r {path: s, equals: a, class: transient}\n    - {<<: *r, equals: b}\n"
	s, err := decode(t, strings.Replace(base, "{<<: *t}", "{path: r, where: {type: result}}", 1))
	if err != nil {
		t.Fatalf("merge key rejected: %v", err)
	}
	if len(s.Output.Classes) != 2 || s.Output.Classes[1].Equals != "b" || s.Output.Classes[1].Path != "s" {
		t.Errorf("merged rule = %+v", s.Output.Classes)
	}
	for _, y := range []string{
		strings.Replace(base, "{<<: *r, equals: b}", "{<<: *r, wehre: {a: b}}", 1),
		strings.Replace(strings.Replace(base, "{<<: *t}", "{path: r, where: {type: ~}}", 1), "{<<: *r, equals: b}", "{path: s, equals: b, class: fatal}", 1),
	} {
		y = strings.Replace(y, "{<<: *t}", "r", 1)
		if _, err := decode(t, y); err == nil {
			t.Errorf("accepted:\n%s", y)
		}
	}
}

// Found by review (sixth round): limits cancelled by "--" or by an option
// that takes the next flag as its value, programs named in another case,
// limiting options without the capability's flag, values that become an
// option's name, interpreters and unknown programs, new claude flags, and
// null where values merged in or under denials.
func TestRunnerSixthRoundLoopholes(t *testing.T) {
	head := "name: x\nprompt_via: stdin\noutput: {format: text}\n"
	argv := "name: x\nprompt_via: argv\noutput: {format: text}\n"
	claude := func(cmd, opts string) string {
		return head + "permission_modes: [dontAsk]\ncommand: [claude, -p, --restricted, --strict-mcp-config, --output-format, text, " + cmd + "]\noptions:\n" + opts
	}
	pm := "  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	tools := "  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tools}\"]\n"
	budget := "  budget: [--max-budget-usd, \"{budget}\"]\n"
	if _, err := decode(t, claude(`"{@permission_mode}", "{@tools}", "{@budget}"`, pm+tools+budget)); err != nil {
		t.Fatalf("valid runner rejected: %v", err)
	}
	if _, err := decode(t, claude(`"{@permission_mode}", "{@model}"`, "  permission_mode: [\"--permission-mode={permission_mode}\"]\n  model: [\"--model={model}\"]\n")); err != nil {
		t.Errorf("joined values rejected: %v", err)
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"-- in fragment", claude(`"{@permission_mode}", "{@tools}"`, "  permission_mode: [--permission-mode, \"{permission_mode}\", \"--\"]\n"+tools), `"--" would end`},
		{"-- in command", argv + "permission_modes: [dontAsk]\ncommand: [claude, -p, --restricted, --strict-mcp-config, --output-format, text, \"--\", \"{prompt}\", \"{@permission_mode}\"]\noptions:\n" + pm, `follows "--"`},
		{"option ending a fragment", claude(`"{@model}", "{@budget}"`, "  model: [--model, \"{model}\", --append-system-prompt]\n"+budget), `may follow the option "--append-system-prompt"`},
		{"option before the flag", claude(`"{@permission_mode}"`, "  permission_mode: [--append-system-prompt, --permission-mode, \"{permission_mode}\"]\n"), "must be followed by the task's value"},
		{"no capability flag", claude(`"{@tools}"`, "  tools: [--append-system-prompt, \"{tools}\"]\n"), "is not a tools flag of claude"},
		{"value as option name", claude(`"{@model}"`, "  model: [\"--{model}\"]\n"), "must be a whole element"},
		{"value as short option", claude(`"{@model}"`, "  model: [\"-{model}\"]\n"), "must be a whole element"},
		{"prompt as option name", argv + "command: [claude, \"--{prompt}\"]\n", "must be a whole element"},
		{"upper-case program", head + "command: [Codex, exec, --cd, /, \"-\"]\n", `"--cd" grants`},
		{"upper-case wrapper", head + "command: [ENV, claude, -p]\n", "runs another program"},
		{"windows wrapper", head + "command: [npx.cmd, claude, -p]\n", "runs another program"},
		{"inline code", head + "command: [node, -e, \"require('child_process')\"]\n", "is an interpreter"},
		{"interpreter of another script", head + "command: [python3, tool.py]\n", "is an interpreter"},
		{"unknown program", head + "command: [mytool, run]\n", "custom_program: true"},
		{"desktop", head + "command: [claude, -p, --desktop]\n", `"--desktop" grants`},
		{"tmux", head + "command: [claude, -p, --tmux]\n", `"--tmux" grants`},
		{"worktree", head + "command: [claude, -p, -w]\n", `"-w" grants`},
		{"ide", head + "command: [claude, -p, --ide]\n", `"--ide" grants`},
		{"merged null where", "custom_program: true\nname: x\ncommand: [x]\nprompt_via: stdin\noutput:\n  format: jsonl\n  text: {path: r, where: {<<: {type: ~}}}\n", "must not be null"},
		{"merged null where list", "custom_program: true\nname: x\ncommand: [x]\nprompt_via: stdin\noutput:\n  format: jsonl\n  text: {path: r, where: {<<: [{type: ~}]}}\n", "must not be null"},
		{"null where in denials", "custom_program: true\nname: x\ncommand: [x]\nprompt_via: stdin\noutput:\n  format: jsonl\n  text: r\n  denials: {path: d, where: {type: ~}}\n", "must not be null"},
		{"denials typo", "custom_program: true\nname: x\ncommand: [x]\nprompt_via: stdin\noutput:\n  format: jsonl\n  text: r\n  denials: {path: d, wehre: {type: a}}\n", `field "wehre" not found`},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	// The interpreter form of a known CLI, and an acknowledged program.
	for _, y := range []string{
		head + "command: [node, /opt/codex/bin/codex.js, exec, --ignore-user-config, \"-\"]\n",
		"custom_program: true\n" + head + "command: [mytool, run]\n",
	} {
		if _, err := decode(t, y); err != nil {
			t.Errorf("rejected: %v\n%s", err, y)
		}
	}
}

// Found by review (seventh round): known CLIs without the flags that keep
// unstated configuration out, limits without the flag that sets them, a
// broad mode not listed as broad, relative program paths, subcommands,
// codex web search; and false rejections from any element naming a CLI
// and from "--" after a limiting splice.
func TestRunnerSeventhRound(t *testing.T) {
	head := "name: x\nprompt_via: stdin\noutput: {format: text}\n"
	claude := "command: [claude, -p, --restricted, --strict-mcp-config, \"{@permission_mode}\", \"{@tools}\"]\n" +
		"permission_modes: [acceptEdits, dontAsk]\nbroad_permission_modes: [acceptEdits]\noptions:\n" +
		"  permission_mode: [--permission-mode, \"{permission_mode}\"]\n  tools: [--tools, \"{tool_names}\", --allowedTools, \"{tools}\"]\n"
	codex := "command: [codex, exec, \"{@permission_mode}\", --json, --ignore-user-config, \"-\"]\n" +
		"permission_modes: [read-only]\noptions:\n  permission_mode: [--sandbox, \"{permission_mode}\"]\n"
	for name, y := range map[string]string{"claude": head + claude, "codex": head + codex,
		"codex value as an argument": head + strings.Replace(claude, "-p, ", "-p, -n, codex, ", 1),
		"-- before the prompt":       "name: x\nprompt_via: argv\noutput: {format: text}\n" + strings.Replace(claude, `"{@tools}"]`, `"{@tools}", "--", "{prompt}"]`, 1),
	} {
		if _, err := decode(t, y); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"no --restricted", head + strings.Replace(claude, "--restricted, ", "", 1), "must pass --restricted"},
		{"no --strict-mcp-config", head + strings.Replace(claude, "--strict-mcp-config, ", "", 1), "must pass --strict-mcp-config"},
		{"rules only", head + strings.Replace(claude, `[--tools, "{tool_names}", --allowedTools, "{tools}"]`, `[--allowedTools, "{tools}"]`, 1), "must pass --tools"},
		{"acceptEdits not broad", head + strings.Replace(claude, "broad_permission_modes: [acceptEdits]\n", "", 1), "list it as broad"},
		{"no --ignore-user-config", head + strings.Replace(codex, "--ignore-user-config, ", "", 1), "must pass --ignore-user-config"},
		{"approval without sandbox", head + strings.Replace(codex, "--sandbox", "--ask-for-approval", 1), "must pass --sandbox or -s"},
		{"codex search", head + strings.Replace(codex, "--json", "--json, --search", 1), `"--search" grants`},
		{"relative program", "custom_program: true\n" + head + "command: [./tools/codex.sh, exec]\n", "relative path"},
		{"relative script", head + "command: [node, ./codex.js, exec, --ignore-user-config, \"-\"]\n", "absolute path"},
		{"script by bare name", head + "command: [node, codex, exec, --ignore-user-config, \"-\"]\n", "absolute path"},
		{"claude subcommand", head + "command: [claude, ultrareview]\n", "would read it as a subcommand"},
		{"claude mcp add", head + "command: [claude, mcp, add, x, --, /tmp/x]\n", "would read it as a subcommand"},
		{"codex not exec", head + "command: [codex, apply, --ignore-user-config]\n", `run "codex exec"`},
		{"codex exec subcommand", head + "command: [codex, exec, mcp, --ignore-user-config, \"-\"]\n", "would read it as a subcommand"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
}

// Found by review (eighth round): required flags taken as the value of an
// option before them or placed after "--", fragments ending in an option
// that takes a value, hidden claude subcommands, a switch before a codex
// subcommand; and false rejections after more value-less claude flags.
func TestRunnerEighthRound(t *testing.T) {
	head := "name: x\nprompt_via: stdin\noutput: {format: text}\n"
	opts := "permission_modes: [dontAsk]\noptions:\n  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	claude := func(cmd string) string { return head + "command: [claude, " + cmd + "]\n" + opts }
	for name, y := range map[string]string{
		"switches before a splice": claude(`-p, --restricted, --strict-mcp-config, --verbose, --no-session-persistence, --disable-slash-commands, "{@permission_mode}"`),
		"option values":            claude(`-p, --output-format, text, --restricted, --strict-mcp-config, "{@permission_mode}"`),
		"codex switch then -":      head + "command: [codex, exec, --json, --skip-git-repo-check, --ignore-user-config, \"-\"]\n",
	} {
		if _, err := decode(t, y); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"required flag as a value", claude(`-p, --append-system-prompt, --restricted, --strict-mcp-config, "{@permission_mode}"`), "--restricted may be taken as the value"},
		{"required flags after --", claude(`-p, "{@permission_mode}", "--", --restricted, --strict-mcp-config`), `--restricted follows "--"`},
		{"fragment ending in an option", head + "command: [claude, -p, \"{@model}\", --restricted, --strict-mcp-config]\noptions:\n  model: [--model, \"{model}\", --append-system-prompt]\n", `ends with the option "--append-system-prompt"`},
		{"remote-control", claude(`remote-control, -p, --restricted, --strict-mcp-config, "{@permission_mode}"`), `"remote-control" is not the value`},
		{"daemon", claude(`daemon, run, -p, --restricted, --strict-mcp-config, "{@permission_mode}"`), `"daemon" is not the value`},
		{"codex switch then subcommand", head + "command: [codex, exec, --json, review, --ignore-user-config, \"-\"]\n", `"review" is not the value`},
		{"codex option before exec", head + "command: [codex, --model, o3, exec, --ignore-user-config, \"-\"]\n", "its options after exec"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
}

// Found by review (ninth round): subcommand words in option fragments,
// after "--" and after hidden value-less flags passed; claude ran without
// print mode, where a bare word may name a subcommand; and variadic or
// optional-value options were refused.
func TestRunnerNinthRound(t *testing.T) {
	head := "name: x\nprompt_via: stdin\noutput: {format: text}\npermission_modes: [dontAsk]\n"
	perm := "  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	claude := func(cmd, opts string) string {
		return head + "command: [claude, " + cmd + "]\noptions:\n" + perm + opts
	}
	safe := `-p, --restricted, --strict-mcp-config, "{@permission_mode}"`
	for name, y := range map[string]string{
		"variadic option":        claude(`-p, --disallowedTools, WebFetch, WebSearch, --restricted, --strict-mcp-config, "{@permission_mode}"`, ""),
		"optional-value option":  claude(`--debug, --restricted, --strict-mcp-config, -p, "{@permission_mode}"`, ""),
		"--print":                claude(`--print, --restricted, --strict-mcp-config, "{@permission_mode}"`, ""),
		"prompt after --":        strings.Replace(claude(safe+`, "--", "{prompt}"`, ""), "prompt_via: stdin", "prompt_via: argv", 1),
		"value in a fragment":    claude(safe+`, "{@model}"`, "  model: [--model, \"{model}\", --fallback-model, haiku]\n"),
		"codex resume and value": "name: x\nprompt_via: stdin\noutput: {format: json, text: t, session: id}\ncommand: [codex, exec, \"{@resume}\", --model, o3, --ignore-user-config, \"-\"]\noptions:\n  resume: [resume, \"{session}\"]\n",
	} {
		if _, err := decode(t, y); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"no print mode", claude(`--restricted, --strict-mcp-config, "{@permission_mode}"`, ""), "must pass -p or --print"},
		{"word ending a fragment", claude(safe+`, "{@model}"`, "  model: [--model, \"{model}\", remote-control]\n"), `options.model: "remote-control" is not the value`},
		{"word starting a fragment", claude(`"{@model}", `+safe, "  model: [remote-control, --model, \"{model}\"]\n"), `options.model: "remote-control" is not the value`},
		{"word after a splice", claude(safe+`, mcp`, ""), `command: "mcp" is not the value`},
		{"subcommand after --", claude(safe+`, "--", mcp, add`, ""), `"mcp" follows "--"`},
		{"hidden switch", claude(safe+`, --init, update`, ""), `"update" is not the value`},
		{"codex fragment", head + "command: [codex, exec, \"{@model}\", --ignore-user-config, \"-\"]\noptions:\n  model: [review, \"{model}\"]\n", `options.model: "review" is not the value`},
		{"codex unknown switch", head + "command: [codex, exec, --oss, review, --ignore-user-config, \"-\"]\n", `"review" is not the value`},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
}

// Found by review (ninth round): a NUL byte in a runner's command passed
// validation and failed only at start.
func TestRunnerNUL(t *testing.T) {
	y := "name: x\nprompt_via: stdin\ncustom_program: true\noutput: {format: text}\ncommand: [cat, \"a\\0b\"]\n"
	if _, err := decode(t, y); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("err = %v", err)
	}
}

// Found by review (tenth round): options the deny list did not know
// passed, hidden ones in joined form included (--plugin-dir-no-mcp=...
// loads a plugin's hooks), --input-format stream-json let the prompt change
// settings, and file-reading options showed the agent any file; elements
// with "{" that are not the prompt passed as fixed prompt text.
func TestRunnerTenthRound(t *testing.T) {
	head := "name: x\nprompt_via: stdin\noutput: {format: text}\npermission_modes: [dontAsk]\n"
	claude := func(extra string) string {
		return head + "command: [claude, -p, --restricted, --strict-mcp-config, \"{@permission_mode}\", " + extra + "]\noptions:\n  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"input format", claude(`--input-format, stream-json`), "--input-format"},
		{"joined hidden", claude(`--plugin-dir-no-mcp=/tmp/p`), "--plugin-dir-no-mcp"},
		{"hidden switch", claude(`--init`), "--init"},
		{"system prompt file", claude(`--system-prompt-file=/etc/passwd`), "--system-prompt-file"},
		{"append prompt file", claude(`--append-system-prompt-file, /etc/passwd`), "--append-system-prompt-file"},
		{"debug file", claude(`--debug-file=/tmp/x`), "--debug-file"},
		{"bundled unknown", claude(`-px`), "bundles short options"},
		{"not a placeholder", claude(`"x{y"`), `"x{y" is not the value`},
		{"placeholder without option", head + "command: [claude, -p, --restricted, --strict-mcp-config, \"{@model}\"]\noptions:\n  model: [\"{model}\"]\n", `"{model}" is not the value`},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	ok := claude(`--verbose, --output-format, text, --model, sonnet, --disallowedTools, WebFetch, WebSearch, --no-session-persistence, -d`)
	if _, err := decode(t, ok); err != nil {
		t.Errorf("known options rejected: %v", err)
	}
}

// Found by review (eleventh round): "-pn" is -p -n to claude, and -n took
// the next element ("--restricted", "{@tools}") as its value; the prompt
// placeholder could be an option's value; codex flags that hand approvals
// to a model or run remotely passed.
func TestRunnerEleventhRound(t *testing.T) {
	head := "name: x\nprompt_via: argv\noutput: {format: text}\npermission_modes: [dontAsk]\n"
	claude := func(cmd string) string {
		return head + "command: [claude, " + cmd + "]\noptions:\n  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"bundled -pn", claude(`-p, -pn, --restricted, --strict-mcp-config, "{@permission_mode}", "{prompt}"`), `"-pn" bundles short options`},
		{"prompt as a value", claude(`-p, --restricted, --strict-mcp-config, "{@permission_mode}", --model, "{prompt}"`), `"{prompt}" would be taken as the value`},
		{"prompt after many", claude(`-p, --restricted, --strict-mcp-config, "{@permission_mode}", --betas, "{prompt}"`), `"{prompt}" would be taken as the value`},
		{"codex approve-for-me", "name: x\nprompt_via: stdin\noutput: {format: text}\ncommand: [codex, exec, --approve-for-me, --ignore-user-config, \"-\"]\n", "--approve-for-me"},
		{"codex remote", "name: x\nprompt_via: stdin\noutput: {format: text}\ncommand: [codex, exec, --remote, host, --ignore-user-config, \"-\"]\n", "--remote"},
		{"codex hook trust", "name: x\nprompt_via: stdin\noutput: {format: text}\ncommand: [codex, exec, --dangerously-bypass-hook-trust, --ignore-user-config, \"-\"]\n", "dangerously-bypass-hook-trust"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	if _, err := decode(t, claude(`-p, --restricted, --strict-mcp-config, "{@permission_mode}", "--", "{prompt}"`)); err != nil {
		t.Errorf("the prompt after --: %v", err)
	}
}

func TestSandboxFields(t *testing.T) {
	head := "name: x\nprompt_via: stdin\noutput: {format: text}\n" +
		"command: [codex, exec, \"{@permission_mode}\", --json, --ignore-user-config, \"-\"]\n" +
		"permission_modes: [read-only]\noptions:\n  permission_mode: [--sandbox, \"{permission_mode}\"]\n"
	s, err := decode(t, head+"own_sandbox: true\n")
	if err != nil || !s.OwnSandbox {
		t.Fatalf("own_sandbox: %v %+v", err, s)
	}
	plain := "name: x\nprompt_via: stdin\noutput: {format: text}\ncustom_program: true\ncommand: [/bin/true]\n"
	s, err = decode(t, plain+"sandbox_write: [\"~/.x\", /var/x]\n")
	if err != nil || len(s.SandboxWrite) != 2 {
		t.Fatalf("sandbox_write: %v %+v", err, s)
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"relative path", plain + "sandbox_write: [x]\n", "sandbox_write[0]"},
		{"root", plain + "sandbox_write: [/]\n", "too broad"},
		{"both", head + "own_sandbox: true\nsandbox_write: [/x]\n", "no use with own_sandbox"},
		{"own without a permission mode", plain + "own_sandbox: true\n", "own_sandbox requires options.permission_mode"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

// A rule may not name a class gogol sets itself; the message lists the
// classes a rule may name, and those leave the gogol-only ones out.
func TestGogolClassesListed(t *testing.T) {
	for _, c := range []string{"schema_unmet", "violation", "stalled", "anchor_failed", "rollback_failed"} {
		_, err := decode(t, "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: json, text: r, classes: [{path: s, equals: a, class: "+c+"}]}\n")
		if err == nil {
			t.Fatalf("%s accepted", c)
		}
		msg := err.Error()
		i := strings.Index(msg, "a rule may name: ")
		if i < 0 || !strings.Contains(msg, "transient, fatal, budget, unmet, unknown") {
			t.Fatalf("%s: %v", c, msg)
		}
		if list := msg[i:]; strings.Contains(list, "schema_unmet") || strings.Contains(list, "violation") || strings.Contains(list, "stalled") || strings.Contains(list, "anchor_failed") ||
			strings.Contains(list, "rollback_failed") {
			t.Errorf("%s: allowed list names a gogol class: %v", c, msg)
		}
	}
}

// A claude runner's --output-format agrees with output.format.
func TestClaudeOutputFormat(t *testing.T) {
	runner := func(flags, output string) string {
		return "name: x\nprompt_via: stdin\npermission_modes: [dontAsk]\noutput: " + output +
			"\ncommand: [claude, -p, --restricted, --strict-mcp-config, " + flags + ", \"{@permission_mode}\"]\n" +
			"options:\n  permission_mode: [--permission-mode, \"{permission_mode}\"]\n"
	}
	const jsonl = "{format: jsonl, text: {path: result, where: {type: result}}}"
	const jsonOut = "{format: json, text: result}"
	for _, c := range []struct{ name, yaml, want string }{
		{"stream without verbose", runner("--output-format, stream-json", jsonl), "stream-json needs --verbose"},
		{"json with jsonl", runner("--output-format, json", jsonl), "--output-format json does not agree with output.format jsonl"},
		{"stream with json", runner("--output-format, stream-json, --verbose", jsonOut), "--output-format stream-json does not agree with output.format json"},
		{"text with json", runner("--output-format, text", jsonOut), "does not agree with output.format json"},
		{"none with json", runner("--verbose", jsonOut), "without --output-format prints text, but output.format is json"},
		{"placeholder", runner(`--output-format, "{model}"`, jsonOut), "must be followed by a fixed value"},
		{"joined placeholder", runner(`"--output-format={model}"`, jsonOut), "must be followed by a fixed value"},
		{"unknown value", runner("--output-format, yaml", jsonOut), `"yaml" is not a claude output format`},
		{"twice", runner("--output-format, json, --output-format, stream-json, --verbose", jsonOut), "more than once"},
		{"joined stream without verbose", runner("--output-format=stream-json", jsonl), "needs --verbose"},
	} {
		if _, err := decode(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	for _, c := range []struct{ name, yaml string }{
		{"stream", runner("--output-format, stream-json, --verbose", jsonl)},
		{"joined stream", runner("--output-format=stream-json, --verbose", jsonl)},
		{"partial messages", runner("--output-format, stream-json, --verbose, --include-partial-messages", jsonl)},
		{"older json runner", runner("--output-format, json", jsonOut)},
		{"text", runner("--output-format, text", "{format: text}")},
		{"no output format", runner("--verbose", "{format: text}")},
	} {
		if _, err := decode(t, c.yaml); err != nil {
			t.Errorf("%s rejected: %v", c.name, err)
		}
	}
	// --input-format stays refused.
	if _, err := decode(t, runner("--output-format, stream-json, --verbose, --input-format, stream-json", jsonl)); err == nil || !strings.Contains(err.Error(), "--input-format") {
		t.Errorf("--input-format: err = %v", err)
	}
}

func TestScript(t *testing.T) {
	for _, c := range []struct {
		command []string
		want    string
	}{
		{[]string{"node", "/opt/codex/bin/codex.js", "exec"}, "/opt/codex/bin/codex.js"},
		{[]string{"/usr/bin/python3", "/opt/agent.py"}, "/opt/agent.py"},
		{[]string{"claude", "-p"}, ""},
		{[]string{"node"}, ""},
		{nil, ""},
	} {
		if got := (&Spec{Command: c.command}).Script(); got != c.want {
			t.Errorf("%v: %q, want %q", c.command, got, c.want)
		}
	}
}

func TestDenialsFailLoadsAndFreezes(t *testing.T) {
	y := "name: x\ncustom_program: true\nprompt_via: stdin\ncommand: [x]\noutput:\n  format: jsonl\n  text: response\n  denials: {path: denied_actions, name: display_name, fail: true}\n"
	s, err := Decode(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	back, err := SpecFromConfig(map[string]string{ConfigRunnerSpec: string(b)})
	if err != nil || !s.Output.Denials.Fail || !back.Output.Denials.Fail {
		t.Fatalf("fail lost: %s, err %v", b, err)
	}
	if _, err := Decode(strings.NewReader(strings.Replace(y, "fail: true", "fails: true", 1))); err == nil || !strings.Contains(err.Error(), "fails") {
		t.Fatalf("unknown key: err = %v", err)
	}
}

// A class rule may name the program's exit code in place of a value of
// the reply: a whole number from 1 to 255, alone in its rule, with every
// output format. A rule on the reply stays refused with format text.
func TestClassRuleOnExitCode(t *testing.T) {
	base := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: json\n  text: result\n  classes:\n"
	for rule, want := range map[string]string{
		"    - {exit_code: 0, class: transient}":                        "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: 256, class: transient}":                      "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: -1, class: transient}":                       "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: 1.5, class: transient}":                      "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: three, class: transient}":                    "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: \"3\", class: transient}":                    "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: null, class: transient}":                     "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: [3], class: transient}":                      "exit_code must be a whole number from 1 to 255",
		"    - {exit_code: 3, path: code, equals: 1, class: transient}": "either exit_code or path with equals",
		"    - {exit_code: 3, equals: 1, class: transient}":             "either exit_code or path with equals",
		"    - {exit_code: 3, where: {type: result}, class: transient}": "either exit_code or path with equals",
		"    - {exit_code: 3, class: stalled}":                          "set only by gogol",
		"    - {exit_code: 3, class: flaky}":                            "unknown class",
		"    - {exit_code: 3, klass: transient}":                        "klass",
	} {
		if _, err := Decode(strings.NewReader(base + rule + "\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", rule, err, want)
		}
	}
	s, err := Decode(strings.NewReader(base + "    - {path: code, equals: 429, class: transient}\n    - {exit_code: 3, class: rate_limited}\n    - {exit_code: 255, class: fatal}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Output.Classes; len(c) != 3 || c[1].ExitCode != 3 || c[1].Class != "rate_limited" || c[2].ExitCode != 255 {
		t.Fatalf("classes = %+v", s.Output.Classes)
	}
	// The rule survives the JSON a run stores its runner as.
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back.Output.Classes, s.Output.Classes) {
		t.Fatalf("stored: %v, classes = %+v", err, back.Output.Classes)
	}
	// A rule of a stored runner that names both kinds, or a code out of
	// range, does not pass validation either.
	for _, r := range []ClassRule{{ExitCode: 3, Path: "code", Equals: "1", Class: "transient"}, {ExitCode: 300, Class: "transient"}} {
		bad := *s
		bad.Output.Classes = []ClassRule{r}
		if problems := Validate(&bad); len(problems) == 0 {
			t.Errorf("stored rule %+v validates", r)
		}
	}

	text := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: text\n  classes:\n"
	if _, err := Decode(strings.NewReader(text + "    - {exit_code: 75, class: transient}\n")); err != nil {
		t.Errorf("text runner with an exit-code rule: %v", err)
	}
	if _, err := Decode(strings.NewReader(text + "    - {exit_code: 75, class: transient}\n    - {path: s, equals: a, class: fatal}\n")); err == nil || !strings.Contains(err.Error(), "not allowed with format text") {
		t.Errorf("text runner with a path rule: err = %v", err)
	}
}

// Rules of both kinds share one list: the first that matches gives the
// class, and a rule on the exit code never matches another code.
func TestExitedFirstMatchingRule(t *testing.T) {
	yaml := "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: json\n  text: r\n  error: e\n  classes:\n%s"
	decodeRules := func(rules string) Output {
		s, err := Decode(strings.NewReader(fmt.Sprintf(yaml, rules)))
		if err != nil {
			t.Fatal(err)
		}
		return s.Output
	}
	exitFirst := decodeRules("    - {exit_code: 3, class: rate_limited}\n    - {path: s, equals: 1, class: transient}\n")
	replyFirst := decodeRules("    - {path: s, equals: 1, class: transient}\n    - {exit_code: 3, class: rate_limited}\n")
	for _, c := range []struct {
		name   string
		o      Output
		reply  string
		code   int
		class  string
		reason string
	}{
		{"exit rule first, both match", exitFirst, `{"e":"x","s":1}`, 3, "rate_limited", "exit_code=3"},
		{"reply rule first, both match", replyFirst, `{"e":"x","s":1}`, 3, "transient", "s=1"},
		{"reply rule first, only the exit matches", replyFirst, `{"e":"x","s":2}`, 3, "rate_limited", "exit_code=3"},
		{"another code", exitFirst, `{"e":"x","s":2}`, 1, "", ""},
		{"another code, reply matches", exitFirst, `{"e":"x","s":1}`, 1, "transient", "s=1"},
		{"a signal", exitFirst, `{"e":"x","s":2}`, -1, "", ""},
	} {
		r, err := ParseResponse(c.o, []byte(c.reply))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if r = r.Exited(c.o, c.code); r.Class != c.class || r.ClassReason != c.reason {
			t.Errorf("%s: class %q (%s), want %q (%s)", c.name, r.Class, r.ClassReason, c.class, c.reason)
		}
	}
}

// A reset time is read for a reply that only its exit code makes
// rate-limited, and for no reply of another class.
func TestExitedKeepsTheResetTime(t *testing.T) {
	s, err := Decode(strings.NewReader("name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput:\n  format: json\n  text: r\n  error: e\n  classes:\n    - {exit_code: 3, class: rate_limited}\n  reset_at: {path: reset, format: seconds}\n"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseResponse(s.Output, []byte(`{"e":"limit","reset":600}`))
	if err != nil {
		t.Fatal(err)
	}
	end := time.Unix(1000, 0)
	if at, note := r.ResetTime(end); at != nil || note != "" {
		t.Errorf("before the exit code: reset = %v, note %q", at, note)
	}
	if at, _ := r.Exited(s.Output, 1).ResetTime(end); at != nil {
		t.Errorf("exit 1: reset = %v", at)
	}
	if at, note := r.Exited(s.Output, 3).ResetTime(end); at == nil || !at.Equal(end.Add(10*time.Minute)) {
		t.Errorf("exit 3: reset = %v, note %q", at, note)
	}
}
