package runner

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// qwenRunner is a valid qwen runner file; tests change one thing in it.
const qwenRunner = `name: q
command: [qwen, -o, stream-json, --safe-mode, "{@permission_mode}", "{@model}", "{@resume}"]
prompt_via: stdin
permission_modes: [default, auto-edit, plan]
read_only:
  permission_modes: [plan]
requires: [permission_mode]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  session: {path: session_id, where: {type: result}}
options:
  permission_mode: [--approval-mode, "{permission_mode}"]
  model: [--model, "{model}"]
  resume: [--resume, "{session}"]
`

// qwenProblems decodes the runner after the replacements (old, new pairs)
// and returns its validation problems.
func qwenProblems(t *testing.T, repl ...string) []string {
	t.Helper()
	y := strings.NewReplacer(repl...).Replace(qwenRunner)
	if len(repl) > 0 && y == qwenRunner {
		t.Fatalf("replacement %q changed nothing", repl)
	}
	_, err := decode(t, y)
	if err == nil {
		return nil
	}
	return strings.Split(err.Error(), "\n")
}

func wantProblem(t *testing.T, name string, problems []string, parts ...string) {
	t.Helper()
	for _, p := range problems {
		ok := true
		for _, part := range parts {
			ok = ok && strings.Contains(p, part)
		}
		if ok {
			return
		}
	}
	t.Errorf("%s: no problem containing %q in:\n%s", name, parts, strings.Join(problems, "\n"))
}

func TestQwenRunnerValid(t *testing.T) {
	if p := qwenProblems(t); p != nil {
		t.Fatalf("problems: %q", p)
	}
	// Launched through node, by the script's name.
	if p := qwenProblems(t, "[qwen,", "[node, /opt/qwen/qwen.js,"); p != nil {
		t.Fatalf("node script: %q", p)
	}
	if p := qwenProblems(t, "[qwen, -o, stream-json", "[qwen, --output-format=stream-json"); p != nil {
		t.Fatalf("joined output format: %q", p)
	}
	if p := qwenProblems(t, `[--approval-mode, "{permission_mode}"]`, `["--approval-mode={permission_mode}"]`); p != nil {
		t.Fatalf("joined approval mode: %q", p)
	}
	if p := qwenProblems(t, "--safe-mode,", "--safe-mode, --debug, --include-partial-messages,"); p != nil {
		t.Fatalf("listed switches: %q", p)
	}
	// Tools taken away: separate (one or several names) and joined.
	for _, with := range []string{"--safe-mode, --exclude-tools, tool_call,", "--safe-mode, --exclude-tools, tool_call, web_fetch,", "--safe-mode, --exclude-tools=tool_call,"} {
		if p := qwenProblems(t, "--safe-mode,", with); p != nil {
			t.Fatalf("%s: %q", with, p)
		}
	}
}

// The scenarios of "Qwen is a known program", directly and through node.
func TestQwenKnownProgram(t *testing.T) {
	for _, launch := range []string{"[qwen,", "[node, /opt/qwen/qwen.js,", "[node, /opt/qwen/qwen.mjs,"} {
		via := func(repl ...string) []string {
			if launch != "[qwen," {
				repl = append([]string{"[qwen,", launch}, repl...)
			}
			return qwenProblems(t, repl...)
		}
		for _, c := range []struct {
			name, old, new string
			want           []string
		}{
			{"yolo", "--safe-mode,", "--safe-mode, --yolo,", []string{`"--yolo"`, "disables"}},
			{"-y", "--safe-mode,", "--safe-mode, -y,", []string{`"-y"`, "grants"}},
			{"bundled -y", "--safe-mode,", "--safe-mode, -dy,", []string{`"-dy"`, "bundles -y"}},
			{"yolo mode joined", "--safe-mode,", "--safe-mode, --approval-mode=yolo,", []string{"--approval-mode=yolo"}},
			{"no safe mode", "--safe-mode, ", "", []string{"must pass --safe-mode"}},
			{"safe mode turned off", "--safe-mode,", "--safe-mode, --safe-mode=false,", []string{"--safe-mode=false", "gives --safe-mode a value"}},
			{"safe mode with a value", "--safe-mode,", "--safe-mode=true,", []string{"--safe-mode=true", "gives --safe-mode a value"}},
			{"safe mode twice", "--safe-mode,", "--safe-mode, --safe-mode,", []string{"--safe-mode is passed again"}},
			{"safe mode off in an option", `[--model, "{model}"]`, `[--model, "{model}", --safe-mode=false]`, []string{"options.model", "gives --safe-mode a value"}},
			{"safe mode again in an option", `[--model, "{model}"]`, `[--model, "{model}", --safe-mode]`, []string{"options.model", "--safe-mode is passed again"}},
			{"safe mode false", "--safe-mode,", "--safe-mode, \"false\",", []string{`"false"`}},
			{"no-safe-mode", "--safe-mode,", "--safe-mode, --no-safe-mode,", []string{"--no-safe-mode", "not among the qwen options"}},
			{"safeMode", "--safe-mode,", "--safe-mode, --safeMode=false,", []string{"--safeMode", "not among the qwen options"}},
			{"safe mode after --", "--safe-mode,", "--, --safe-mode,", []string{"--safe-mode"}},
			{"unknown option", "--safe-mode,", "--safe-mode, --max-session-turns, \"5\",", []string{"--max-session-turns", "not among the qwen options"}},
			{"include directories", "--safe-mode,", "--safe-mode, --include-directories, /,", []string{"--include-directories", "grants"}},
			{"include directories joined", "--safe-mode,", "--safe-mode, --include-directories=/,", []string{"--include-directories=/", "grants"}},
			{"add-dir", "--safe-mode,", "--safe-mode, --add-dir, /,", []string{"--add-dir", "grants"}},
			{"-s", "--safe-mode,", "--safe-mode, -s, docker,", []string{`"-s"`, "a run's sandbox confines the program"}},
			{"--sandbox", "--safe-mode,", "--safe-mode, --sandbox,", []string{`"--sandbox"`, "a run's sandbox confines the program"}},
			{"--sandbox joined", "--safe-mode,", "--safe-mode, --sandbox=docker,", []string{"--sandbox=docker", "a run's sandbox confines the program"}},
			{"bundled -s", "--safe-mode,", "--safe-mode, -ds,", []string{`"-ds"`, "bundles -s"}},
			{"sandbox as the permission option", `[--approval-mode, "{permission_mode}"]`, `[--sandbox, "{permission_mode}"]`, []string{"a run's sandbox confines the program"}},
			{"input format", "--safe-mode,", "--safe-mode, --input-format, stream-json,", []string{"--input-format", "grants"}},
			{"acp", "--safe-mode,", "--safe-mode, --acp,", []string{"--acp", "grants"}},
			{"serve", "--safe-mode,", "--safe-mode, serve,", []string{`"serve"`, "subcommand"}},
			{"allowed tools", "--safe-mode,", "--safe-mode, --allowed-tools, run_shell_command,", []string{"--allowed-tools", "grants"}},
			{"endpoint", "--safe-mode,", "--safe-mode, --openai-base-url, http://example.test,", []string{"--openai-base-url", "grants"}},
			{"mcp config", "--safe-mode,", "--safe-mode, --mcp-config, x.json,", []string{"--mcp-config", "grants"}},
			{"bare", "--safe-mode,", "--safe-mode, --bare,", []string{"--bare", "not among the qwen options"}},
			{"short value joined", "--safe-mode,", "--safe-mode, -mqwen3,", []string{"-mqwen3", "joins a value"}},
			{"json output", "-o, stream-json", "-o, json", []string{"must pass -o stream-json"}},
			{"no output format", "-o, stream-json, ", "", []string{"must pass -o stream-json"}},
			{"text output.format", "format: jsonl", "format: text", []string{"read with output.format jsonl"}},
		} {
			wantProblem(t, launch+" "+c.name, via(c.old, c.new), c.want...)
		}
	}
	// A node-script launch without --safe-mode is checked as qwen.
	wantProblem(t, "node", qwenProblems(t, "[qwen, -o, stream-json, --safe-mode,", "[node, /opt/qwen/qwen.js, -o, stream-json,"), "must pass --safe-mode")
	// A script of another name is not Qwen's, whatever its directory, with
	// or without custom_program.
	for _, head := range []string{"name: q\n", "name: q\ncustom_program: true\n"} {
		p := qwenProblems(t, "name: q\n", head, "[qwen,", "[node, /opt/qwen-code/cli.js,")
		wantProblem(t, "cli.js", p, "interpreter", "may only run an agent CLI's script")
	}
	// qwen itself needs no custom_program.
	if p := qwenProblems(t); p != nil {
		t.Fatal(p)
	}
}

// "Every Qwen runner states its permission mode", "No Qwen runner confines
// itself" and "Read-only modes of a Qwen runner".
func TestQwenRunnerChecks(t *testing.T) {
	noOption := []string{"\"{@permission_mode}\", ", "", "permission_modes: [default, auto-edit, plan]\n", "",
		"read_only:\n  permission_modes: [plan]\n", "", "requires: [permission_mode]\n", "",
		"  permission_mode: [--approval-mode, \"{permission_mode}\"]\n", ""}
	for _, launch := range []string{"", "[node, /opt/qwen/qwen.js,"} {
		via := func(repl ...string) []string {
			if launch != "" {
				repl = append([]string{"[qwen,", launch}, repl...)
			}
			return qwenProblems(t, repl...)
		}
		wantProblem(t, "no option", via(noOption...), "options.permission_mode", "auto mode")
		wantProblem(t, "not required", via("requires: [permission_mode]\n", ""), "requires", "permission_mode")
		wantProblem(t, "auto", via("[default, auto-edit, plan]", "[default, auto]"), `"auto"`, "lets a model approve actions")
		wantProblem(t, "yolo", via("[default, auto-edit, plan]", "[default, yolo]"), `"yolo"`, "approves everything")
		wantProblem(t, "other mode", via("[default, auto-edit, plan]", "[default, bypass]"), `"bypass"`, "not an approval mode")
		wantProblem(t, "fixed value", via(`[--approval-mode, "{permission_mode}"]`, `[--approval-mode, auto-edit]`), "must be followed by the task's value")
		wantProblem(t, "fixed value joined", via(`[--approval-mode, "{permission_mode}"]`, `[--approval-mode=auto-edit]`), "must be followed by the task's value")
		wantProblem(t, "another flag", via(`[--approval-mode, "{permission_mode}"]`, `[--model, "{permission_mode}"]`), "must pass --approval-mode here")
		wantProblem(t, "mode in command", via("--safe-mode,", "--safe-mode, --approval-mode, plan,"), "may appear only in options.permission_mode")
		wantProblem(t, "own sandbox", via("prompt_via: stdin\n", "prompt_via: stdin\nown_sandbox: true\n"), "own_sandbox", "gogol's sandbox confines it")
		wantProblem(t, "auto-edit read-only", via("  permission_modes: [plan]", "  permission_modes: [auto-edit]"), `"auto-edit"`, "lets Qwen change files")
		wantProblem(t, "default read-only", via("  permission_modes: [plan]", "  permission_modes: [plan, default]"), `"default"`, "not known to be read-only")
		if p := via("  permission_modes: [plan]", "  permission_modes: [plan] "); p != nil {
			t.Errorf("plan read-only: %q", p)
		}
	}
}

func TestQwenBuiltin(t *testing.T) {
	s := builtin(t, "qwen")
	if p := Validate(s); len(p) > 0 {
		t.Fatalf("problems: %q", p)
	}
	if s.CustomProgram || s.OwnSandbox || s.Output.Format != FormatJSONL || s.Progress != ProgressOutput ||
		time.Duration(s.MinStallTimeout) != 5*time.Minute || s.Output.Cost != nil || len(s.Output.Classes) != 0 {
		t.Errorf("spec = %+v", s)
	}
	if !reflect.DeepEqual(s.Requires, []string{CapPermissionMode}) || !reflect.DeepEqual(s.PermissionModes, []string{"default", "auto-edit", "plan"}) ||
		s.ReadOnly == nil || !reflect.DeepEqual(s.ReadOnly.PermissionModes, []string{"plan"}) {
		t.Errorf("requires=%q modes=%q read_only=%+v", s.Requires, s.PermissionModes, s.ReadOnly)
	}
	for _, w := range s.SandboxWrite {
		if !strings.HasPrefix(w, "~/.qwen/") || strings.Contains(w, "settings") || strings.HasSuffix(w, ".env") {
			t.Errorf("sandbox_write holds %q", w)
		}
	}
	if len(s.SandboxWrite) == 0 || !contains(s.SandboxWrite, "~/.qwen/projects") {
		t.Errorf("sandbox_write = %q", s.SandboxWrite)
	}
	if !slicesHas(s.Command, "-o", "stream-json") || !contains(s.Command, "--safe-mode") {
		t.Errorf("command = %q", s.Command)
	}
	for _, c := range []string{CapTools, CapBudget, CapEffort} {
		if s.Supports(c) {
			t.Errorf("qwen supports %s", c)
		}
	}

	argv, ignored := BuildArgv(s, Values{Prompt: "do it", PermissionMode: "plan", Effort: "high"})
	want := []string{"qwen", "-o", "stream-json", "--safe-mode", "--approval-mode", "plan"}
	if !reflect.DeepEqual(argv, want) || !reflect.DeepEqual(ignored, []string{"effort"}) {
		t.Fatalf("argv = %q ignored = %q", argv, ignored)
	}
	argv, _ = BuildArgv(s, Values{Prompt: "do it", PermissionMode: "auto-edit", Model: "qwen3-coder", Session: "s-1"})
	want = []string{"qwen", "-o", "stream-json", "--safe-mode", "--approval-mode", "auto-edit", "--model", "qwen3-coder", "--resume", "s-1"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
	for _, a := range argv {
		if strings.Contains(a, "do it") {
			t.Errorf("the prompt is in argv: %q", argv)
		}
	}
}

func slicesHas(s []string, a, b string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == a && s[i+1] == b {
			return true
		}
	}
	return false
}

// The recorded streams (qwen 0.30.6, testdata/README.md) under the
// built-in mapping.
func TestQwenRecordedStreams(t *testing.T) {
	s := builtin(t, "qwen")
	const session = "b210f0dd-1c0f-433f-a6ed-c891836edbb0"
	for _, c := range []struct {
		file, text, session, errPart string
		usage                        *Usage
	}{
		// input_tokens 6559 include 5370 read from the cache.
		{"qwen-stream-success.jsonl", "ok", session, "", &Usage{Input: i64(1189), CacheRead: i64(5370), Output: i64(2)}},
		// The resumed session keeps its id; its result reports the session's
		// usage so far (13182 input, 11071 cached, 4 output).
		{"qwen-stream-resume.jsonl", "hi", session, "", &Usage{Input: i64(2111), CacheRead: i64(11071), Output: i64(4)}},
		// A refused tool call is not an error.
		{"qwen-stream-default-refused.jsonl", "I encountered a permission issue", "addbc80a-c9de-4ee3-917d-7e02556885aa", "", &Usage{Input: i64(302), CacheRead: i64(11566), Output: i64(173)}},
		{"qwen-stream-plan-refused.jsonl", "It appears that the tools `write_file` and `run_shell_command` are turned off", "", "", nil},
		{"qwen-stream-bad-model.jsonl", "", "2536cce2-1dc1-4800-842a-aa51edffe02f", "404 model 'no-such-model' not found", &Usage{Input: i64(0), CacheRead: i64(0), Output: i64(0)}},
		// A file written in auto-edit, with --exclude-tools tool_call.
		{"qwen-stream-edit.jsonl", "Done. The file `notes/usage.md` has been created", "d1db4137-a631-45ee-8850-5d17c7dce950", "", &Usage{Input: i64(298), CacheRead: i64(30608), Output: i64(188)}},
		{"qwen-stream-no-auth.jsonl", "", "de6dfa26-50d7-49f5-b46b-83af3c0e815c", "No auth type is selected", &Usage{Input: i64(0), Output: i64(0)}},
	} {
		r, err := ParseResponse(s.Output, fixture(t, c.file))
		if err != nil {
			t.Errorf("%s: %v", c.file, err)
			continue
		}
		if !strings.HasPrefix(r.Text, c.text) || (c.text == "") != (r.Text == "") {
			t.Errorf("%s: text = %q", c.file, r.Text)
		}
		if c.session != "" && r.Session != c.session {
			t.Errorf("%s: session = %q", c.file, r.Session)
		}
		if (c.errPart == "") != (r.Error == "") || !strings.Contains(r.Error, c.errPart) {
			t.Errorf("%s: error = %q", c.file, r.Error)
		}
		// No class rule is declared: a failure is class unknown.
		if r.Class != "" || r.Cost != nil || len(r.Denials) != 0 || r.SkippedLines != 0 {
			t.Errorf("%s: class=%q cost=%v denials=%q skipped=%d", c.file, r.Class, r.Cost, r.Denials, r.SkippedLines)
		}
		if c.usage != nil && !eqUsage(r.Usage, c.usage) {
			t.Errorf("%s: usage = %s (%s)", c.file, usageString(r.Usage), r.UsageNote)
		}
	}
}
