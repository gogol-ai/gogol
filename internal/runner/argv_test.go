package runner

import (
	"reflect"
	"strings"
	"testing"
)

func mustDecode(t *testing.T, y string) *Spec {
	t.Helper()
	s, err := Decode(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const spliceRunner = `name: tool
custom_program: true
command: [tool, exec, "{@resume}", --json, "{@model}", "{prompt}"]
output: {format: json, text: t, session: s}
options:
  model: [--model, "{model}"]
  resume: [resume, "{session}"]
`

func TestPromptIsOneLiteralArgument(t *testing.T) {
	s := mustDecode(t, spliceRunner)
	prompt := "; rm -rf ~ {model} $(whoami)"
	argv, ignored := BuildArgv(s, Values{Prompt: prompt})
	want := []string{"tool", "exec", "--json", prompt}
	if !reflect.DeepEqual(argv, want) || len(ignored) != 0 {
		t.Fatalf("argv = %q ignored = %q", argv, ignored)
	}
}

func TestSplicesInPlace(t *testing.T) {
	s := mustDecode(t, spliceRunner)
	argv, _ := BuildArgv(s, Values{Prompt: "p", Model: "m1", Session: "abc"})
	want := []string{"tool", "exec", "resume", "abc", "--json", "--model", "m1", "p"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
}

func TestUnsupportedCapabilityIsIgnoredAndReported(t *testing.T) {
	s := mustDecode(t, spliceRunner)
	argv, ignored := BuildArgv(s, Values{Prompt: "p", Effort: "high"})
	if !reflect.DeepEqual(ignored, []string{"effort"}) {
		t.Fatalf("ignored = %q", ignored)
	}
	for _, a := range argv {
		if strings.Contains(a, "high") {
			t.Fatalf("effort leaked into argv: %q", argv)
		}
	}
}

func TestStdinRunnerKeepsArgvFree(t *testing.T) {
	s := mustDecode(t, "name: x\nprompt_via: stdin\ncustom_program: true\ncommand: [x, -p]\noutput: {format: text}\n")
	argv, _ := BuildArgv(s, Values{Prompt: "secret prompt"})
	if !reflect.DeepEqual(argv, []string{"x", "-p"}) {
		t.Fatalf("argv = %q", argv)
	}
}

func TestToolNamesPlaceholder(t *testing.T) {
	s := mustDecode(t, `name: x
prompt_via: stdin
custom_program: true
command: [x, "{@tools}"]
output: {format: text}
options:
  tools: [--tools, "{tool_names}", --allow, "{tools}"]
`)
	argv, _ := BuildArgv(s, Values{Tools: "Read, Bash(go test:*),Bash(git diff:*),Edit"})
	want := []string{"x", "--tools", "Read,Bash,Edit", "--allow", "Read, Bash(go test:*),Bash(git diff:*),Edit"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
	// {tool_names} belongs to tools only, and tools still needs {tools}.
	for _, bad := range []string{
		"  tools: [--tools, \"{tool_names}\"]\n",
		"  tools: [--allow, \"{tools}\"]\n  model: [--m, \"{tool_names}\"]\n",
	} {
		y := "name: x\nprompt_via: stdin\ncustom_program: true\ncommand: [x, \"{@tools}\", \"{@model}\"]\noutput: {format: text}\noptions:\n" + bad
		if _, err := Decode(strings.NewReader(y)); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
}
