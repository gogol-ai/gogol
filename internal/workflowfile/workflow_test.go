package workflowfile

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

const example = `
version: v1
name: example
execution:
  max_parallel: 2
tasks:
  - id: prepare
    executor: shell
    command: echo prepare
  - id: build
    executor: shell
    depends_on: [prepare]
    command: go build ./...
    timeout: 5m
  - id: finish
    executor: shell
    depends_on: [build]
    command: echo done
    max_attempts: 3
    retry_delay: 2s
    retry_safe: true
`

func TestParseValid(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	if w.MaxParallel != 2 || len(w.Tasks) != 3 {
		t.Fatalf("unexpected workflow: %+v", w)
	}
	prep := w.Tasks[0]
	if prep.Timeout != workflow.DefaultTimeout || prep.MaxAttempts != workflow.DefaultMaxAttempts || prep.RetryDelay != 0 || prep.RetrySafe {
		t.Errorf("defaults not applied: %+v", prep)
	}
	if w.Tasks[1].Timeout != 5*time.Minute {
		t.Errorf("timeout = %v", w.Tasks[1].Timeout)
	}
	fin := w.Tasks[2]
	if fin.MaxAttempts != 3 || fin.RetryDelay != 2*time.Second || !fin.RetrySafe {
		t.Errorf("retry config: %+v", fin)
	}
}

func TestKillGrace(t *testing.T) {
	w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n- {id: a, executor: shell, command: ls}\n- {id: b, executor: shell, command: ls, kill_grace: 0s}\n- {id: c, executor: shell, command: ls, kill_grace: 30s}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].KillGrace != workflow.DefaultKillGrace || w.Tasks[1].KillGrace != 0 || w.Tasks[2].KillGrace != 30*time.Second {
		t.Errorf("kill_grace = %v %v %v", w.Tasks[0].KillGrace, w.Tasks[1].KillGrace, w.Tasks[2].KillGrace)
	}
}

func TestDefaultMaxParallel(t *testing.T) {
	w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n- {id: a, executor: shell, command: ls}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if w.MaxParallel != workflow.DefaultMaxParallel {
		t.Errorf("max_parallel = %d", w.MaxParallel)
	}
}

func TestParseProblems(t *testing.T) {
	task := func(extra string) string {
		return "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls" + extra + "}\n"
	}
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{"unknown field", task(", bogus: 1"), `unknown field "bogus" in a task`},
		{"unknown top-level field", "version: v1\nname: x\nfoo: 1\ntasks: []\n", `unknown field "foo" in the top level`},
		{"bad version", "version: v2\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls}\n", "unsupported version"},
		{"no tasks", "version: v1\nname: x\ntasks: []\n", "no tasks"},
		{"duplicate id", "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls}\n  - {id: a, executor: shell, command: ls}\n", "duplicate task id"},
		// Found by review (seventh round): check logs are <task>.<n>.check-<name>.
		{"check-like id", "version: v1\nname: x\ntasks:\n  - {id: x.1.check-a, executor: shell, command: ls}\n", `must not contain ".check-"`},
		{"NUL in command", "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: \"ls\\0x\"}\n", "NUL byte"},
		{"NUL in check", "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, checks: [{name: c, command: \"t\\0\"}]}\n", "NUL byte"},
		{"missing dep", task(", depends_on: [zzz]"), `unknown task "zzz"`},
		{"self dep", task(", depends_on: [a]"), "depends on itself"},
		{"bad executor", "version: v1\nname: x\ntasks:\n  - {id: a, executor: docker, command: ls}\n", `unsupported executor "docker"`},
		{"missing command", "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell}\n", "requires a non-empty command"},
		{"bad timeout", task(", timeout: soon"), "invalid timeout"},
		{"zero timeout", task(", timeout: 0s"), "timeout must be positive"},
		{"negative timeout", task(", timeout: -1s"), "timeout must be positive"},
		{"zero attempts", task(", max_attempts: 0"), "max_attempts must be between 1 and 100"},
		{"bad kill_grace", task(", kill_grace: soon"), "invalid kill_grace"},
		{"negative kill_grace", task(", kill_grace: -1s"), "kill_grace must be between 0 and"},
		{"bad env name", task(", env: ['A-B']"), "invalid env name"},
		{"reserved env", task(", env: [GOGOL_RUN_ID]"), "reserved"},
		{"duplicate env", task(", env: [PATH, PATH]"), "listed more than once"},
		{"negative delay", task(", retry_delay: -1s"), "retry_delay must be between 0 and"},
		{"parallel zero", "version: v1\nname: x\nexecution: {max_parallel: 0}\ntasks:\n  - {id: a, executor: shell, command: ls}\n", "max_parallel"},
		{"parallel too big", "version: v1\nname: x\nexecution: {max_parallel: 65}\ntasks:\n  - {id: a, executor: shell, command: ls}\n", "max_parallel"},
		{"path traversal id", "version: v1\nname: x\ntasks:\n  - {id: '../evil', executor: shell, command: ls}\n", "invalid id"},
		{"empty", "", "empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestCycleDetection(t *testing.T) {
	y := `
version: v1
name: x
tasks:
  - {id: a, executor: shell, command: ls, depends_on: [c]}
  - {id: b, executor: shell, command: ls, depends_on: [a]}
  - {id: c, executor: shell, command: ls, depends_on: [b]}
  - {id: ok, executor: shell, command: ls}
`
	_, err := Parse(strings.NewReader(y))
	var ve *workflow.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want ValidationError, got %v", err)
	}
	if len(ve.Problems) != 1 || !strings.Contains(ve.Problems[0], "a -> c -> b -> a") {
		t.Fatalf("problems = %q", ve.Problems)
	}
}

func TestAllProblemsReported(t *testing.T) {
	y := "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, depends_on: [nope]}\n"
	_, err := Parse(strings.NewReader(y))
	var ve *workflow.ValidationError
	if !errors.As(err, &ve) || len(ve.Problems) != 2 {
		t.Fatalf("want two problems, got %v", err)
	}
}

func TestDiamondIsValid(t *testing.T) {
	y := `
version: v1
name: d
tasks:
  - {id: p, executor: shell, command: ls}
  - {id: b, executor: shell, command: ls, depends_on: [p]}
  - {id: t, executor: shell, command: ls, depends_on: [p]}
  - {id: f, executor: shell, command: ls, depends_on: [b, t]}
`
	if _, err := Parse(strings.NewReader(y)); err != nil {
		t.Fatal(err)
	}
}

const agentWorkflow = `
version: v1
name: agents
tasks:
  - id: implement
    executor: agent
    runner: claude
    prompt: prompts/implement.md
    model: opus
    effort: high
`

func TestParseAgentTask(t *testing.T) {
	w, err := Parse(strings.NewReader(agentWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	c := w.Tasks[0].Config
	if c[workflow.ConfigRunner] != "claude" || c[workflow.ConfigPromptFile] != "prompts/implement.md" ||
		c[workflow.ConfigModel] != "opus" || c[workflow.ConfigEffort] != "high" {
		t.Fatalf("config = %v", c)
	}
	if _, ok := c[workflow.ConfigCommand]; ok {
		t.Fatal("agent task got a command")
	}
}

func TestAgentFieldRules(t *testing.T) {
	cases := map[string]struct{ task, want string }{
		"agent without runner": {"executor: agent\n    prompt: p.md", "requires a runner"},
		"agent without prompt": {"executor: agent\n    runner: claude", "requires a prompt"},
		"agent with command":   {"executor: agent\n    runner: claude\n    prompt: p.md\n    command: echo", "command is not allowed"},
		"shell with runner":    {"executor: shell\n    command: echo\n    runner: claude", "runner is only allowed on agent"},
		"shell with prompt":    {"executor: shell\n    command: echo\n    prompt: p.md", "prompt is only allowed on agent"},
		"shell with effort":    {"executor: shell\n    command: echo\n    effort: high", "effort is only allowed on agent"},
		"shell with tools":     {"executor: shell\n    command: echo\n    allowed_tools: [Read]", "allowed_tools is only allowed on agent"},
		"zero budget":          {"executor: agent\n    runner: claude\n    prompt: p.md\n    max_budget_usd: 0", "max_budget_usd must be a positive number"},
		"empty tools":          {"executor: agent\n    runner: claude\n    prompt: p.md\n    allowed_tools: []", "at least one tool"},
		"comma in tool":        {"executor: agent\n    runner: claude\n    prompt: p.md\n    allowed_tools: [\"Read,Edit\"]", "without commas"},
		"dash model":           {"executor: agent\n    runner: claude\n    prompt: p.md\n    model: \"--yolo\"", "must not start with"},
		"dash effort":          {"executor: agent\n    runner: claude\n    prompt: p.md\n    effort: \"-x\"", "must not start with"},
	}
	for name, c := range cases {
		y := "version: v1\nname: x\ntasks:\n  - id: a\n    " + c.task + "\n"
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestShellConfigUnchanged(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range w.Tasks {
		if len(task.Config) != 1 || task.Config[workflow.ConfigCommand] == "" {
			t.Fatalf("task %s config = %v", task.ID, task.Config)
		}
	}
}

func TestEnvAllowlist(t *testing.T) {
	y := "version: v1\nname: x\ntasks:\n" +
		"- {id: inherit, executor: shell, command: ls}\n" +
		"- {id: empty, executor: shell, command: ls, env: []}\n" +
		"- {id: some, executor: shell, command: ls, env: [PATH, HOME]}\n"
	w, err := Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].Env != nil {
		t.Errorf("absent env must stay nil (inherit), got %#v", w.Tasks[0].Env)
	}
	if w.Tasks[1].Env == nil || len(w.Tasks[1].Env) != 0 {
		t.Errorf("empty env must be non-nil and empty, got %#v", w.Tasks[1].Env)
	}
	if got := strings.Join(w.Tasks[2].Env, ","); got != "PATH,HOME" {
		t.Errorf("env = %q", got)
	}
	// The distinction must survive the JSON snapshot used for runs.
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Tasks[0].Env != nil || back.Tasks[1].Env == nil || len(back.Tasks[2].Env) != 2 {
		t.Errorf("snapshot round trip lost env semantics: %#v", back.Tasks)
	}
}

func TestChecksAndVerdict(t *testing.T) {
	y := `version: v1
name: x
tasks:
  - id: build
    executor: shell
    command: make
    checks:
      - {name: tests, command: go test ./...}
      - {name: lint, command: go vet ./..., timeout: 30s}
  - id: impl
    executor: agent
    runner: claude
    prompt: p.md
  - id: quick
    executor: agent
    runner: claude
    prompt: p.md
    verdict: none
`
	w, err := Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	b := w.Tasks[0]
	if len(b.Checks) != 2 || b.Checks[0] != (workflow.Check{Name: "tests", Command: "go test ./...", Timeout: workflow.DefaultCheckTimeout}) ||
		b.Checks[1].Timeout != 30*time.Second {
		t.Fatalf("checks = %+v", b.Checks)
	}
	if b.Verdict != "" || w.Tasks[1].Verdict != workflow.VerdictRequired || w.Tasks[2].Verdict != workflow.VerdictNone {
		t.Fatalf("verdicts = %q %q %q", b.Verdict, w.Tasks[1].Verdict, w.Tasks[2].Verdict)
	}
	// Checks and the verdict mode are part of the run snapshot.
	data, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Tasks[0].Checks) != 2 || back.Tasks[0].Checks[1] != b.Checks[1] || back.Tasks[2].Verdict != workflow.VerdictNone {
		t.Fatalf("snapshot round trip: %+v", back.Tasks)
	}
	// A snapshot from before checks existed has no verdict mode.
	var old workflow.Workflow
	if err := json.Unmarshal([]byte(`{"tasks":[{"id":"a","executor":"agent"}]}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Tasks[0].Verdict != "" || old.Tasks[0].Checks != nil {
		t.Fatalf("old snapshot = %+v", old.Tasks[0])
	}
}

func TestCheckRules(t *testing.T) {
	cases := map[string]struct{ task, want string }{
		"duplicate name":   {"executor: shell\n    command: x\n    checks: [{name: t, command: a}, {name: t, command: b}]", `duplicate check name "t"`},
		"invalid name":     {"executor: shell\n    command: x\n    checks: [{name: \"a b\", command: a}]", "invalid name"},
		"missing name":     {"executor: shell\n    command: x\n    checks: [{command: a}]", "invalid name"},
		"empty command":    {"executor: shell\n    command: x\n    checks: [{name: t, command: \" \"}]", `check "t" requires a non-empty command`},
		"zero timeout":     {"executor: shell\n    command: x\n    checks: [{name: t, command: a, timeout: 0s}]", "timeout must be positive"},
		"bad timeout":      {"executor: shell\n    command: x\n    checks: [{name: t, command: a, timeout: soon}]", `invalid timeout "soon"`},
		"unknown field":    {"executor: shell\n    command: x\n    checks: [{name: t, run: a}]", `unknown field "run" in a check`},
		"verdict on shell": {"executor: shell\n    command: x\n    verdict: none", "verdict is only allowed on agent tasks"},
		"bad verdict":      {"executor: agent\n    runner: claude\n    prompt: p.md\n    verdict: maybe", `verdict must be "required" or "none"`},
	}
	for name, c := range cases {
		y := "version: v1\nname: x\ntasks:\n  - id: a\n    " + c.task + "\n"
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestWarnings(t *testing.T) {
	y := `version: v1
name: x
tasks:
  - {id: sh, executor: shell, command: make}
  - {id: bare, executor: agent, runner: claude, prompt: p.md}
  - {id: checked, executor: agent, runner: claude, prompt: p.md, checks: [{name: t, command: "true"}]}
  - {id: trusting, executor: agent, runner: claude, prompt: p.md, verdict: none, checks: [{name: t, command: "true"}]}
`
	w, err := Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(workflow.Warnings(w), "\n")
	want := `task "bare": agent task has no checks; nothing verifies its work
task "checked": checks without protected_files or writes: the agent can change what its checks run
task "trusting": checks without protected_files or writes: the agent can change what its checks run
task "trusting": verdict: none, so a successful exit counts as a pass; success rests on the agent's word`
	if got != want {
		t.Fatalf("warnings:\n%s\nwant:\n%s", got, want)
	}
}

func TestWarningsLoopOnResultHasNoChecksWarning(t *testing.T) {
	const noChecks = "agent task has no checks; nothing verifies its work"
	const result = ", outputs: {result: {schema: {type: object}}}"
	for _, tc := range []struct {
		name string
		task string
		warn bool
	}{
		{"loop with result", "max_iterations: 3" + result, false},
		{"loop without result", "max_iterations: 3", true},
		{"single iteration with result", "max_iterations: 1" + result, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			y := "version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: claude, prompt: p.md, checks: [{name: t, command: \"true\"}], " + tc.task + "}\n"
			w, err := Parse(strings.NewReader(y))
			if err != nil {
				t.Fatal(err)
			}
			// Parse rejects a loop with neither result nor checks; drop the
			// checks after parsing to reach the warning.
			w.Tasks[0].Checks = nil
			got := strings.Join(workflow.Warnings(w), "\n")
			if has := strings.Contains(got, noChecks); has != tc.warn {
				t.Errorf("no-checks warning = %v, want %v; warnings:\n%s", has, tc.warn, got)
			}
		})
	}
}

func TestSingleDocument(t *testing.T) {
	base := "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x}\n"
	for _, extra := range []string{"---\ngarbage: [\n", "---\nversion: v1\n", "---\n---\nx: 1\n"} {
		if _, err := Parse(strings.NewReader(base + extra)); err == nil || !strings.Contains(err.Error(), "single YAML document") {
			t.Errorf("%q: err = %v", extra, err)
		}
	}
	if _, err := Parse(strings.NewReader("---\n" + base)); err != nil {
		t.Errorf("leading document marker: %v", err)
	}
}

func TestTrailingEmptyDocumentsAllowed(t *testing.T) {
	base := "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x}\n"
	for _, extra := range []string{"---\n", "---\n# just a comment\n", "---\n---\n"} {
		if _, err := Parse(strings.NewReader(base + extra)); err != nil {
			t.Errorf("%q: %v", extra, err)
		}
	}
}

func TestAllowedToolsEntries(t *testing.T) {
	parse := func(tools string) error {
		y := "version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: claude, prompt: p.md, allowed_tools: " + tools + "}\n"
		_, err := Parse(strings.NewReader(y))
		return err
	}
	for _, ok := range []string{`[Read]`, `[Read, Edit, "Bash(go test:*)"]`, `[mcp__srv__tool, "Edit(docs/**)"]`} {
		if err := parse(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{`[default]`, `[Default]`, `[all]`, `["Read Edit"]`, `[" Read"]`, `["--dangerous"]`,
		`["Read,Edit"]`, `["Bash(go test:*"]`, `["Bash()"]`, `[""]`,
		`["Read(src/**) Bash(rm -rf:*)"]`, `["Bash(a)(b)"]`, `["Bash(x(y))"]`} {
		if err := parse(bad); err == nil || !strings.Contains(err.Error(), "allowed_tools") {
			t.Errorf("%s accepted: %v", bad, err)
		}
	}
}

func TestIdsAndCheckNamesIgnoreCase(t *testing.T) {
	_, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: A, executor: shell, command: x}\n  - {id: a, executor: shell, command: x, depends_on: [A]}\n"))
	if err == nil || !strings.Contains(err.Error(), "only in case") {
		t.Errorf("err = %v", err)
	}
	_, err = Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - id: a\n    executor: agent\n    runner: claude\n    prompt: p.md\n    checks:\n      - {name: Tests, command: x}\n      - {name: tests, command: y}\n"))
	if err == nil || !strings.Contains(err.Error(), "duplicate check name") {
		t.Errorf("err = %v", err)
	}
}

func TestRetrySafeWithoutAttemptsWarns(t *testing.T) {
	w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x, retry_safe: true}\n  - {id: b, executor: shell, command: x, retry_safe: true, max_attempts: 2}\n"))
	if err != nil {
		t.Fatal(err)
	}
	warn := workflow.Warnings(w)
	if len(warn) != 1 || !strings.Contains(warn[0], `task "a": retry_safe has no effect`) {
		t.Fatalf("warnings = %q", warn)
	}
}

func TestUpperBounds(t *testing.T) {
	for field, want := range map[string]string{
		"timeout: 200h":     "timeout must be positive and at most",
		"max_attempts: 101": "max_attempts must be between 1 and 100",
		"retry_delay: 25h":  "retry_delay must be between 0 and",
		"kill_grace: 11m":   "kill_grace must be between 0 and",
	} {
		_, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x, " + field + "}\n"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", field, err)
		}
	}
}

// Found by review (eighth round): the NUL check also read the prompt text
// a stored snapshot holds, which a stdin runner may pass, so such a run
// could never be resumed.
func TestNULCheckSkipsPreparedPrompt(t *testing.T) {
	w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls}\n"))
	if err != nil {
		t.Fatal(err)
	}
	w.Tasks[0].Config["prompt"] = "hello\x00world"
	if p := workflow.Validate(w); len(p) != 0 {
		t.Errorf("problems: %q", p)
	}
}

// Found by review (tenth round): "env:" or "allowed_tools:" with no value
// (every entry commented out) read as absent, which lifts the limit.
func TestEmptyLimitKeysRejected(t *testing.T) {
	for _, key := range []string{"env", "allowed_tools"} {
		y := "version: v1\nname: x\ntasks:\n  - id: a\n    executor: shell\n    command: ls\n    " + key + ":\n    #  - PATH\n"
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), key+" has no value") {
			t.Errorf("%s: err = %v", key, err)
		}
	}
	// [] is still allowed for env (nothing passed).
	if _, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, env: []}\n")); err != nil {
		t.Errorf("env: []: %v", err)
	}
}

// Found by review (eleventh round): YAML errors named Go types, a missing
// executor or version read as unsupported "", and a cycle went unreported
// while another dependency was bad.
func TestFriendlyProblems(t *testing.T) {
	for _, c := range []struct{ yaml, want string }{
		{"version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, comand: ls}\n", `unknown field "comand" in a task (did you mean "command"?)`},
		{"version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, depends_on: b}\n", `"b" is not a list`},
		{"version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, max_attempts: \"3\"}\n", `"3" is not a whole number`},
		{"version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, max_parallel: 2}\n", "max_parallel belongs in execution"},
		{"version: v1\nname: x\ntasks:\n  - {id: a, command: ls}\n", "executor is required (shell or agent)"},
		{"name: x\ntasks:\n  - {id: a, executor: shell, command: ls}\n", "version is required"},
		{"version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: ls, depends_on: [a, c]}\n  - {id: b, executor: shell, command: ls, depends_on: [a]}\n  - {id: c, executor: shell, command: ls, depends_on: [b]}\n", "dependency cycle: a -> c -> b -> a"},
	} {
		if _, err := Parse(strings.NewReader(c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("err = %v, want containing %q", err, c.want)
		}
	}
}

func TestMaxIterations(t *testing.T) {
	w, err := Parse(strings.NewReader(`version: v1
name: x
tasks:
  - {id: plain, executor: shell, command: ls}
  - {id: loop, executor: shell, command: ls, max_iterations: 5, checks: [{name: tests, command: "true"}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Tasks[0].MaxIterations; got != workflow.DefaultIterations {
		t.Errorf("default max_iterations = %d, want %d", got, workflow.DefaultIterations)
	}
	if got := w.Tasks[1].Iterations(); got != 5 {
		t.Errorf("max_iterations = %d, want 5", got)
	}
	// The snapshot keeps the value; a snapshot from before loops reads as 1.
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Tasks[1].MaxIterations != 5 {
		t.Errorf("round trip: max_iterations = %d", back.Tasks[1].MaxIterations)
	}
	old := workflow.Task{ID: "a", Executor: workflow.ExecutorShell, MaxAttempts: 1, Timeout: time.Minute, Config: map[string]string{workflow.ConfigCommand: "ls"}}
	if old.Iterations() != 1 {
		t.Errorf("old snapshot task: Iterations = %d, want 1", old.Iterations())
	}
	if p := workflow.Validate(&workflow.Workflow{Version: workflow.Version, Name: "x", MaxParallel: 1, Tasks: []workflow.Task{old}}); len(p) > 0 {
		t.Errorf("old snapshot task invalid: %v", p)
	}
}

func TestMaxIterationsRules(t *testing.T) {
	cases := map[string]struct{ task, want string }{
		"zero":           {"executor: shell\n    command: x\n    max_iterations: 0\n    checks: [{name: t, command: a}]", "max_iterations must be between 1 and 100, got 0"},
		"too many":       {"executor: shell\n    command: x\n    max_iterations: 101\n    checks: [{name: t, command: a}]", "max_iterations must be between 1 and 100, got 101"},
		"without checks": {"executor: shell\n    command: x\n    max_iterations: 3", "max_iterations 3 needs a check or a declared result (outputs.result) to end on"},
	}
	for name, c := range cases {
		y := "version: v1\nname: x\ntasks:\n  - id: a\n    " + c.task + "\n"
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if _, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x, max_iterations: 1}\n")); err != nil {
		t.Errorf("max_iterations 1 without checks: %v", err)
	}
}

func TestUnbudgetedLoopWarns(t *testing.T) {
	w, err := Parse(strings.NewReader(`version: v1
name: x
tasks:
  - {id: loose, executor: agent, runner: claude, prompt: p.md, max_iterations: 5, max_attempts: 2, protected_files: [t], checks: [{name: t, command: "true"}]}
  - {id: capped, executor: agent, runner: claude, prompt: p.md, max_iterations: 5, max_budget_usd: 1, protected_files: [t], checks: [{name: t, command: "true"}]}
  - {id: shell, executor: shell, command: x, max_iterations: 5, protected_files: [t], checks: [{name: t, command: "true"}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(workflow.Warnings(w), "\n")
	want := `task "loose": max_iterations 5 without max_budget_usd: the loop multiplies spend (up to 10 agent runs)`
	if got != want {
		t.Fatalf("warnings:\n%s\nwant:\n%s", got, want)
	}
}

func TestFollowupPrompt(t *testing.T) {
	w, err := Parse(strings.NewReader(`version: v1
name: x
tasks:
  - {id: a, executor: agent, runner: claude, prompt: p.md, followup_prompt: fix.md, max_iterations: 3, checks: [{name: t, command: "true"}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Tasks[0].Config[workflow.ConfigFollowupPromptFile]; got != "fix.md" {
		t.Errorf("followup_prompt = %q", got)
	}
	cases := map[string]struct{ task, want string }{
		"shell task": {"executor: shell\n    command: x\n    followup_prompt: fix.md\n    max_iterations: 2\n    checks: [{name: t, command: a}]", "followup_prompt is only allowed on agent tasks"},
		"no loop":    {"executor: agent\n    runner: claude\n    prompt: p.md\n    followup_prompt: fix.md", "followup_prompt needs a loop"},
	}
	for name, c := range cases {
		y := "version: v1\nname: x\ntasks:\n  - id: a\n    " + c.task + "\n"
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestWriteRules(t *testing.T) {
	w, err := Parse(strings.NewReader(`version: v1
name: x
tasks:
  - id: a
    executor: shell
    command: x
    protected_files: ["**/*_test.go", Makefile]
    writes: ["internal/**"]
  - {id: b, executor: shell, command: x}
`))
	if err != nil {
		t.Fatal(err)
	}
	a := w.Tasks[0]
	if !a.Guarded() || len(a.ProtectedFiles) != 2 || a.Writes[0] != "internal/**" {
		t.Fatalf("task a: %+v", a)
	}
	if w.Tasks[1].Guarded() {
		t.Error("a task without rules is guarded")
	}
	// The run snapshot keeps both lists.
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if got := back.Tasks[0]; len(got.ProtectedFiles) != 2 || got.ProtectedFiles[1] != "Makefile" || len(got.Writes) != 1 {
		t.Errorf("round trip: %+v", got)
	}
	if strings.Contains(string(b), `"id":"b"`) && strings.Contains(string(b[strings.Index(string(b), `"id":"b"`):]), "protected_files") {
		t.Error("an unguarded task stores empty rules")
	}
	if p := workflow.Validate(&back); len(p) > 0 {
		t.Errorf("snapshot invalid: %v", p)
	}
}

func TestWriteRuleErrors(t *testing.T) {
	cases := map[string]struct{ task, want string }{
		"absolute":     {"protected_files: [/etc/passwd]", `task "a": invalid glob "/etc/passwd" in protected_files: must be relative`},
		"escaping":     {"writes: ['../other/**']", `task "a": invalid glob "../other/**" in writes`},
		"malformed":    {"protected_files: ['[a']", `invalid glob "[a" in protected_files: malformed element`},
		"empty glob":   {"protected_files: ['']", "empty glob"},
		"duplicate":    {"writes: [src/**, src/**]", `glob "src/**" listed more than once in writes`},
		"empty list":   {"protected_files: []", "protected_files must list at least one glob"},
		"empty writes": {"writes: []", "writes must list at least one glob"},
		"no value":     {"protected_files:", "protected_files has no value"},
	}
	for name, c := range cases {
		y := "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: x, " + c.task + "}\n"
		if name == "no value" {
			y = "version: v1\nname: x\ntasks:\n  - id: a\n    executor: shell\n    command: x\n    protected_files:\n"
		}
		_, err := Parse(strings.NewReader(y))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestUnprotectedChecksWarn(t *testing.T) {
	const once, loop = "checks without protected_files or writes", "without protected_files: the work can change"
	const checks = `, checks: [{name: t, command: "true"}]`
	const agent = "executor: agent, runner: claude, prompt: p.md, max_budget_usd: 1"
	for _, tc := range []struct {
		name, task string
		once, loop bool
	}{
		{"single pass", agent + checks, true, false},
		{"protected", agent + checks + ", protected_files: [Makefile]", false, false},
		{"writes", agent + checks + `, writes: ["internal/**"]`, false, false},
		{"loop", agent + checks + ", max_iterations: 5", false, true},
		{"no checks", agent, false, false},
		{"shell", "executor: shell, command: make" + checks, false, false},
	} {
		w, err := Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, " + tc.task + "}\n"))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := strings.Join(workflow.Warnings(w), "\n")
		if strings.Contains(got, once) != tc.once || strings.Contains(got, loop) != tc.loop {
			t.Errorf("%s: warnings:\n%s", tc.name, got)
		}
	}
}

func TestDeniedReadSettings(t *testing.T) {
	parse := func(exec string) (*workflow.Workflow, error) {
		return Parse(strings.NewReader("version: v1\nname: x\n" + exec + "tasks:\n  - {id: a, executor: shell, command: ls}\n"))
	}
	w, err := parse("")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(w); strings.Contains(string(b), "andbox") {
		t.Errorf("the snapshot of a workflow without the settings names them: %s", b)
	}
	if w.SandboxChosen || !slices.Equal(w.DeniedRead(), workflow.BuiltinDenyRead) {
		t.Errorf("default: chosen=%v %v", w.SandboxChosen, w.DeniedRead())
	}
	// Without a sandbox the settings are valid.
	w, err = parse("execution: {sandbox_deny_read: [\"~/vault\", /srv/keys], sandbox_allow_read: [\"~/.aws\"]}\n")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	got := back.DeniedRead()
	if len(got) != len(workflow.BuiltinDenyRead)+1 || slices.Contains(got, "~/.aws") ||
		!slices.Contains(got, "~/.ssh") || !slices.Contains(got, "~/vault") || !slices.Contains(got, "/srv/keys") {
		t.Errorf("denied: %v", got)
	}
	if w, err = parse("execution: {sandbox: false}\n"); err != nil || !w.SandboxChosen {
		t.Errorf("sandbox: false is a choice: %v", err)
	}
	for _, c := range []struct{ exec, want string }{
		{"sandbox_deny_read: [secrets/]", "execution.sandbox_deny_read[0]"},
		{`sandbox_deny_read: ["~/"]`, "too broad"},
		{"sandbox_deny_read: [/a/../b]", "must not contain .."},
		{"sandbox_deny_read: [/a, /a]", "duplicate"},
		{`sandbox_allow_read: ["~/.ssh/config"]`, "\"~/.ssh/config\" is not an entry of the built-in list; it may list ~/.ssh,"},
		{`sandbox_allow_read: ["~/.ssh", "~/.ssh"]`, "duplicate"},
		{`sandbox_deny_read: ["~/.aws"], sandbox_allow_read: ["~/.aws"]`, "is also in execution.sandbox_deny_read"},
	} {
		if _, err := parse("execution: {" + c.exec + "}\n"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.exec, err, c.want)
		}
	}
}

func TestUnprotectedLoopWarns(t *testing.T) {
	w, err := Parse(strings.NewReader(`version: v1
name: x
tasks:
  - {id: open, executor: shell, command: x, max_iterations: 5, checks: [{name: t, command: "true"}]}
  - {id: guarded, executor: shell, command: x, max_iterations: 5, protected_files: [Makefile], checks: [{name: t, command: "true"}]}
  - {id: plain, executor: shell, command: x, writes: [src/**]}
`))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(workflow.Warnings(w), "\n")
	want := `task "open": max_iterations 5 without protected_files: the work can change what its checks run`
	if got != want {
		t.Fatalf("warnings:\n%s\nwant:\n%s", got, want)
	}
}

func TestWorktreeSetting(t *testing.T) {
	const tail = "tasks:\n  - {id: a, executor: shell, command: ls}\n"
	for _, tc := range []struct {
		name, exec string
		want       bool
	}{
		{"absent", "", false},
		{"execution without it", "execution: {max_parallel: 2}\n", false},
		{"true", "execution: {worktree: true}\n", true},
		{"false", "execution: {worktree: false}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, err := Parse(strings.NewReader("version: v1\nname: x\n" + tc.exec + tail))
			if err != nil {
				t.Fatal(err)
			}
			if w.Worktree != tc.want {
				t.Errorf("Worktree = %v, want %v", w.Worktree, tc.want)
			}
			b, _ := json.Marshal(w)
			var back workflow.Workflow
			if err := json.Unmarshal(b, &back); err != nil || back.Worktree != tc.want {
				t.Errorf("snapshot round trip: %v, %v", back.Worktree, err)
			}
		})
	}
	_, err := Parse(strings.NewReader("version: v1\nname: x\nexecution: {worktree: \"yes please\"}\n" + tail))
	if err == nil || !strings.Contains(err.Error(), "execution.worktree") {
		t.Fatalf("non-boolean: err = %v, want one naming worktree", err)
	}
}

func TestRunBudgetSettings(t *testing.T) {
	const agent = "  - {id: a, executor: agent, runner: claude, prompt: p.md, max_budget_usd: 2}\n"
	parse := func(exec, tasks string) (*workflow.Workflow, error) {
		return Parse(strings.NewReader("version: v1\nname: x\n" + exec + "tasks:\n" + tasks))
	}
	w, err := parse("execution: {max_spend_usd: 20, max_agent_runs: 30}\n", agent+"  - {id: s, executor: shell, command: ls}\n")
	if err != nil {
		t.Fatal(err)
	}
	if w.MaxSpendUSD != 20 || w.MaxAgentRuns != 30 {
		t.Errorf("limits = %v, %d", w.MaxSpendUSD, w.MaxAgentRuns)
	}
	b, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil || back.MaxSpendUSD != 20 || back.MaxAgentRuns != 30 {
		t.Errorf("snapshot round trip: %+v, %v", back, err)
	}
	// Either limit alone; the runs limit needs no per-attempt cap.
	if _, err := parse("execution: {max_agent_runs: 3}\n", "  - {id: a, executor: agent, runner: claude, prompt: p.md}\n"); err != nil {
		t.Errorf("max_agent_runs alone: %v", err)
	}
	if _, err := parse("execution: {max_spend_usd: 2.5}\n", agent); err != nil {
		t.Errorf("max_spend_usd alone: %v", err)
	}
	// Absent: no limits, and none in the snapshot.
	w, _ = parse("", agent)
	if b, _ := json.Marshal(w); strings.Contains(string(b), "max_spend") || strings.Contains(string(b), "max_agent_runs") {
		t.Errorf("snapshot of a workflow without limits mentions them: %s", b)
	}

	for name, c := range map[string]struct{ exec, tasks, want string }{
		"zero spend":        {"execution: {max_spend_usd: 0}\n", agent, "max_spend_usd must be a positive amount"},
		"negative spend":    {"execution: {max_spend_usd: -1}\n", agent, "max_spend_usd must be a positive amount"},
		"sub-cent spend":    {"execution: {max_spend_usd: 2.005}\n", agent, "at most 2 decimals"},
		"text spend":        {"execution: {max_spend_usd: lots}\n", agent, "not a number"},
		"zero runs":         {"execution: {max_agent_runs: 0}\n", agent, "max_agent_runs must be a whole number between 1 and 10000"},
		"too many runs":     {"execution: {max_agent_runs: 10001}\n", agent, "max_agent_runs must be a whole number between 1 and 10000"},
		"fractional runs":   {"execution: {max_agent_runs: 1.5}\n", agent, "max_agent_runs"},
		"agent without cap": {"execution: {max_spend_usd: 20}\n", "  - {id: loose, executor: agent, runner: claude, prompt: p.md}\n", `task "loose": execution.max_spend_usd needs max_budget_usd`},
		"cap above budget":  {"execution: {max_spend_usd: 5}\n", "  - {id: big, executor: agent, runner: claude, prompt: p.md, max_budget_usd: 10}\n", `task "big": max_budget_usd 10 exceeds`},
	} {
		if _, err := parse(c.exec, c.tasks); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestRunBudgetSuppressesLoopWarning(t *testing.T) {
	const loop = "  - {id: l, executor: agent, runner: claude, prompt: p.md, max_budget_usd: 1, max_iterations: 3, protected_files: [t], checks: [{name: t, command: \"true\"}]}\n"
	w, err := Parse(strings.NewReader("version: v1\nname: x\nexecution: {max_spend_usd: 10}\ntasks:\n" + loop))
	if err != nil {
		t.Fatal(err)
	}
	if got := workflow.Warnings(w); len(got) != 0 {
		t.Errorf("warnings = %v", got)
	}
	// A runs limit alone does not bound spend: the warning stays.
	w, err = Parse(strings.NewReader("version: v1\nname: x\nexecution: {max_agent_runs: 10}\ntasks:\n" +
		strings.Replace(loop, "max_budget_usd: 1, ", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if got := workflow.Warnings(w); len(got) != 1 || !strings.Contains(got[0], "without max_budget_usd") {
		t.Errorf("warnings = %v", got)
	}
}

func TestSandboxSettings(t *testing.T) {
	const tail = "tasks:\n  - {id: a, executor: shell, command: ls}\n"
	parse := func(exec string) (*workflow.Workflow, error) {
		return Parse(strings.NewReader("version: v1\nname: x\n" + exec + tail))
	}
	for _, tc := range []struct {
		name, exec string
		want       bool
	}{
		{"absent", "", false},
		{"true", "execution: {sandbox: true}\n", true},
		{"false", "execution: {sandbox: false}\n", false},
	} {
		w, err := parse(tc.exec)
		if err != nil || w.Sandbox != tc.want {
			t.Errorf("%s: %v, Sandbox=%v", tc.name, err, w != nil && w.Sandbox)
			continue
		}
		b, _ := json.Marshal(w)
		var back workflow.Workflow
		if err := json.Unmarshal(b, &back); err != nil || back.Sandbox != tc.want {
			t.Errorf("%s: snapshot round trip: %v, %v", tc.name, back.Sandbox, err)
		}
	}
	w, err := parse("execution: {sandbox: true, sandbox_write: [\"~/.cache/go-build\", /var/cache/x]}\n")
	if err != nil || len(w.SandboxWrite) != 2 || w.SandboxWrite[0] != "~/.cache/go-build" {
		t.Fatalf("sandbox_write: %v %+v", err, w)
	}
	for _, c := range []struct{ exec, want string }{
		{`execution: {sandbox: "yes please"}`, "execution.sandbox"},
		{`execution: {sandbox: true, sandbox_write: [relative/dir]}`, "execution.sandbox_write[0]"},
		{`execution: {sandbox: true, sandbox_write: ["/"]}`, "too broad"},
		{`execution: {sandbox: true, sandbox_write: ["~/"]}`, "too broad"},
		{`execution: {sandbox: true, sandbox_write: ["/a/../b"]}`, "must not contain .."},
		{`execution: {sandbox: true, sandbox_write: [/a, /a]}`, "duplicate"},
		{`execution: {sandbox: true, sandbox_write: [""]}`, "is empty"},
	} {
		if _, err := parse(c.exec + "\n"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.exec, err, c.want)
		}
	}
}

// A retry_safe agent task that does not run alone can never be rolled back
// after an interruption: validate says so; for a guarded task or a shell
// task it does not.
func TestWarningsRetrySafeNotExclusive(t *testing.T) {
	const warn = "retried on top of the tree it left"
	for _, tc := range []struct {
		name, task string
		warn       bool
	}{
		{"shared agent task", "executor: agent, runner: claude, prompt: p.md", true},
		{"guarded agent task", "executor: agent, runner: claude, prompt: p.md, protected_files: [\"*_test.go\"]", false},
		{"lane", "executor: agent, runner: claude, prompt: p.md, writes: [\"src/**\"], isolation: worktree", false},
		{"shell task", "executor: shell, command: make", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			y := "version: v1\nname: x\nexecution: {worktree: true}\ntasks:\n  - {id: a, retry_safe: true, max_attempts: 2, checks: [{name: t, command: \"true\"}], " + tc.task + "}\n"
			w, err := Parse(strings.NewReader(y))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(workflow.Warnings(w), "\n")
			if has := strings.Contains(got, warn); has != tc.warn {
				t.Errorf("warning = %v, want %v; warnings:\n%s", has, tc.warn, got)
			}
		})
	}
}
