package runner

import (
	"strings"
	"testing"
)

// agyRunner is a valid agy runner file; tests change one thing in it.
const agyRunner = `name: a
command: [agy, --no-server, --output-format, stream-json, --input-format, stream-json, -p, "", "{@permission_mode}", "{@model}", "{@effort}", "{@resume}"]
prompt_via: stdin_json
prompt_message: {event: user, message: {role: user, content: "{prompt}"}}
permission_modes: [plan, accept-edits]
read_only:
  permission_modes: [plan]
requires: [permission_mode]
output:
  format: jsonl
  text: {path: response, where: {event: result}}
  session: {path: conversation_id, where: {event: result}}
options:
  permission_mode: [--mode, "{permission_mode}"]
  model: [--model, "{model}"]
  effort: [--effort, "{effort}"]
  resume: [--conversation, "{session}"]
`

func agyProblems(t *testing.T, repl ...string) []string {
	t.Helper()
	y := strings.NewReplacer(repl...).Replace(agyRunner)
	if len(repl) > 0 && y == agyRunner {
		t.Fatalf("replacement %q changed nothing", repl)
	}
	_, err := decode(t, y)
	if err == nil {
		return nil
	}
	return []string{err.Error()}
}

func TestAgyRunnerValid(t *testing.T) {
	for _, c := range [][]string{
		nil,
		{"[agy,", "[/Applications/Antigravity.app/Contents/Resources/bin/antigravity,"},
		{"[agy,", "[/opt/homebrew/bin/agy,"},
		{"-p, \"\"", "--print, \"\""},
		{"--output-format, stream-json", "--output-format=stream-json"},
		{`[--conversation, "{session}"]`, `[--resume, "{session}"]`},
		{`[--conversation, "{session}"]`, `[-r, "{session}"]`},
		{"--no-server,", "--no-server, --json-schema, '{}',"},
	} {
		if p := agyProblems(t, c...); p != nil {
			t.Errorf("%q: problems %q", c, p)
		}
	}
}

// "Agy is a known program" and "Refused agy options".
func TestAgyKnownProgram(t *testing.T) {
	for _, c := range []struct {
		name, old, new string
		want           []string
	}{
		{"no --no-server", "--no-server, ", "", []string{"must pass --no-server"}},
		{"no input format", "--input-format, stream-json, ", "", []string{"must pass --input-format"}},
		{"no print", "-p, \"\", ", "", []string{"must pass -p or --print"}},
		{"no output format", "--output-format, stream-json, ", "", []string{"must pass --output-format stream-json"}},
		{"json output", "--output-format, stream-json", "--output-format, json", []string{"--output-format stream-json"}},
		{"text input", "--input-format, stream-json", "--input-format, text", []string{"--input-format must be followed by \"stream-json\""}},
		{"prompt argument", "-p, \"\"", "-p, \"-\"", []string{"-p must be followed by \"\""}},
		{"no-server twice", "--no-server,", "--no-server, --no-server,", []string{"--no-server is passed again"}},
		{"no-server in an option", `[--model, "{model}"]`, `[--model, "{model}", --no-server]`, []string{"options.model", "--no-server is passed again"}},
		{"plain stdin", "prompt_via: stdin_json\nprompt_message: {event: user, message: {role: user, content: \"{prompt}\"}}\n", "prompt_via: stdin\n", []string{"prompt_via", "must use stdin_json"}},
		{"print timeout", "--no-server,", "--no-server, --print-timeout, 10m,", []string{"--print-timeout", "read as a success", "gogol's timeout applies"}},
		{"remote agent", "--no-server,", "--no-server, --remote-agent,", []string{`"--remote-agent"`, "refused"}},
		{"remote control", "--no-server,", "--no-server, --remote-control,", []string{`"--remote-control"`, "refused"}},
		{"slash commands off", "--no-server,", "--no-server, --disable-slash-commands,", []string{"--disable-slash-commands", "switch the permission mode off"}},
		{"settings", "--no-server,", "--no-server, --settings, '{}',", []string{"--settings", "gogol passes the settings"}},
		{"settings joined", "--no-server,", "--no-server, '--settings={}',", []string{"--settings={}", "gogol passes the settings"}},
		{"own sandbox flag", "--no-server,", "--no-server, --sandbox,", []string{`"--sandbox"`, "selects agy's own sandbox", "a run's sandbox confines the program"}},
		{"bypass", "--no-server,", "--no-server, --dangerously-skip-permissions,", []string{"--dangerously-skip-permissions"}},
		{"add dir", "--no-server,", "--no-server, --add-dir, /,", []string{"--add-dir", "another directory"}},
		{"hub", "--no-server,", "--no-server, --hub,", []string{`"--hub"`, "web hub"}},
		{"server", "--no-server,", "--no-server, --server,", []string{`"--server"`, "shared server"}},
		{"agent", "--no-server,", "--no-server, --agent, x,", []string{`"--agent"`, "agent definition"}},
		{"project", "--no-server,", "--no-server, --project, x,", []string{`"--project"`, "project"}},
		{"continue", "--no-server,", "--no-server, -c,", []string{`"-c"`, "most recent conversation"}},
		{"interactive", "--no-server,", "--no-server, -i,", []string{`"-i"`, "interactive"}},
		{"log file", "--no-server,", "--no-server, --log-file, /tmp/x,", []string{"--log-file", "writes a file"}},
		{"unknown option", "--no-server,", "--no-server, --verbose,", []string{"--verbose", "not among the agy options"}},
		{"subcommand", "[agy,", "[agy, login,", []string{`"login"`, "as a subcommand"}},
		{"text output.format", "format: jsonl", "format: text", []string{"read with output.format jsonl"}},
	} {
		wantProblem(t, c.name, agyProblems(t, c.old, c.new), c.want...)
	}
	// agy needs no custom_program, nor does the binary it runs.
	if p := agyProblems(t, "[agy,", "[antigravity,"); p != nil {
		t.Fatal(p)
	}
}

// "Every agy runner states its permission mode", "No agy runner confines
// itself" and "Read-only modes of an agy runner".
func TestAgyRunnerChecks(t *testing.T) {
	noOption := []string{"\"{@permission_mode}\", ", "", "permission_modes: [plan, accept-edits]\n", "",
		"read_only:\n  permission_modes: [plan]\n", "", "requires: [permission_mode]\n", "",
		"  permission_mode: [--mode, \"{permission_mode}\"]\n", ""}
	wantProblem(t, "no option", agyProblems(t, noOption...), "options.permission_mode", "the task must state the mode")
	wantProblem(t, "not required", agyProblems(t, "requires: [permission_mode]\n", ""), "requires", "permission_mode")
	wantProblem(t, "auto", agyProblems(t, "[plan, accept-edits]", "[plan, auto]"), `"auto"`, "runs commands no one approved")
	wantProblem(t, "other mode", agyProblems(t, "[plan, accept-edits]", "[plan, review]"), `"review"`, "not an approval mode")
	wantProblem(t, "fixed mode", agyProblems(t, `[--mode, "{permission_mode}"]`, `[--mode, plan]`), "must be followed by the task's value")
	wantProblem(t, "mode in command", agyProblems(t, "--no-server,", "--no-server, --mode, plan,"), "may appear only in options.permission_mode")
	wantProblem(t, "own sandbox", agyProblems(t, "prompt_via: stdin_json\n", "prompt_via: stdin_json\nown_sandbox: true\n"), "own_sandbox", "gogol's sandbox confines it")
	wantProblem(t, "accept-edits read-only", agyProblems(t, "  permission_modes: [plan]", "  permission_modes: [accept-edits]"), `"accept-edits"`, "lets agy change files")
}

func TestAgyEnvironment(t *testing.T) {
	for _, name := range []string{"AGY_LLM_GATEWAY_MODELS", "AGY_CA_CERT", "ANTIGRAVITY_PERM_GRANTS", "ANTIGRAVITY_LS_ADDRESS", "AGY_ADC_AUTH"} {
		if !Agy.RemovesEnv(name) {
			t.Errorf("%s is kept", name)
		}
	}
	for _, name := range []string{"PATH", "AGY", "GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		if Agy.RemovesEnv(name) {
			t.Errorf("%s is removed", name)
		}
	}
	s, err := decode(t, agyRunner)
	if err != nil {
		t.Fatal(err)
	}
	w := profileEnvWarnings("tasks.a", s, []string{"AGY_LLM_GATEWAY_MODELS", "PATH", "HOME"})
	if len(w) != 2 || !strings.Contains(w[0], "AGY_LLM_GATEWAY_MODELS") || !strings.Contains(w[0], "removes") ||
		!strings.Contains(w[1], "HOME") || !strings.Contains(w[1], "home of its own") {
		t.Fatalf("warnings = %q", w)
	}
	if !Agy.RemovesEnv("HOME") || Qwen.RemovesEnv("HOME") {
		t.Fatal("HOME")
	}
}
