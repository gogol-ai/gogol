package plan

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflowfile"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const fullProfile = `# A profile with every key.
version: v1
execution:
  worktree: true
  max_agent_runs: 12
task:
  runner: claude
  model: sonnet
  allowed_tools: [Read, Edit, "Bash(go test:*)"]
  permission_mode: dontAsk
  max_budget_usd: 2
  timeout: 30m
  max_iterations: 3
  protected_files: ["**/*_test.go"]
  checks:
    - name: tests
      command: go test ./...
instructions: |
  Run commands one at a time.
final:
  - id: suite
    command: go vet ./...
    timeout: 5m
`

// assumptionsProfile is the profile of docs/planning.md that puts every
// generated task under assumption approval.
const assumptionsProfile = `version: v1
execution:
  assumption_approval: task
task:
  runner: claude
  allowed_tools: [Read, Edit]
  checks:
    - name: tests
      command: go test ./...
`

// The profile the documentation shows is the one the golden plan is made
// from.
func TestDocumentedAssumptionsProfile(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "planning.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "```yaml\n"+assumptionsProfile+"```\n") {
		t.Fatalf("docs/planning.md does not hold the profile of the assumptions golden plan:\n%s", assumptionsProfile)
	}
}

// The request for assumptions is in the prompts of tasks under the setting
// only, and a setting a workflow refuses is refused before anything is
// generated.
func TestGenerateAssumptionApproval(t *testing.T) {
	units := []Unit{unit(1, "Parser", todo("1.1 Parse the file"))}
	const ask, keep = "## Assumptions\n\nIn \"assumptions\" on that line, list every decision you took", "they are settled: an accepted\ndecision is a requirement"
	for name, c := range map[string]struct {
		profile string
		asked   bool
	}{
		"default":            {assumptionsProfile, true},
		"per task":           {minimalProfile + "  assumption_approval: task\n", true},
		"off for the tasks":  {strings.Replace(assumptionsProfile, "  runner: claude\n", "  runner: claude\n  assumption_approval: \"off\"\n", 1), false},
		"without the key":    {minimalProfile, false},
		"off in execution":   {"version: v1\nexecution:\n  assumption_approval: \"off\"\n" + strings.TrimPrefix(minimalProfile, "version: v1\n"), false},
		"verdict none tasks": {assumptionsProfile + "  verdict: none\n", false},
	} {
		out, err := Generate(spec(units...), profile(t, c.profile), t.TempDir())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		text := string(out.Prompts[0].Data)
		if got := strings.Contains(text, ask) && strings.Contains(text, keep) && strings.Contains(text, `"assumptions": []}.`); got != c.asked {
			t.Errorf("%s: asked = %v, want %v:\n%s", name, got, c.asked, text)
		}
		if !c.asked && strings.Contains(text, "ssumption") {
			t.Errorf("%s: the prompt mentions assumptions:\n%s", name, text)
		}
	}
	for name, c := range map[string]struct{ profile, want string }{
		"run":               {"version: v1\nexecution:\n  assumption_approval: run\n" + strings.TrimPrefix(minimalProfile, "version: v1\n"), "assumption_approval"},
		"unknown value":     {minimalProfile + "  assumption_approval: always\n", "assumption_approval"},
		"with verdict none": {minimalProfile + "  assumption_approval: task\n  verdict: none\n", "assumption_approval"},
	} {
		_, err := Generate(spec(units...), profile(t, c.profile), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "profile plan.yaml") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

const minimalProfile = "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n"

func spec(units ...Unit) *Spec {
	return &Spec{
		Provider: "openspec",
		Name:     "add-x",
		Dir:      "openspec/changes/add-x",
		UnitNoun: "group",
		Tasks:    []TasksFile{{Path: "openspec/changes/add-x/tasks.md", Data: []byte("tasks")}},
		Sources: []Source{
			{Path: "openspec/changes/add-x/tasks.md", Note: "the task list"},
			{Path: "openspec/changes/add-x/proposal.md", Note: "why the change is made and what it changes"},
			{Path: "openspec/changes/add-x/design.md", Note: "the decisions the implementation must follow"},
			{Path: "openspec/changes/add-x/specs/a/spec.md", Note: "requirements and scenarios the result must satisfy"},
			{Path: "openspec/changes/add-x/specs/b/spec.md", Note: "requirements and scenarios the result must satisfy"},
		},
		Units: units,
	}
}

func unit(n int, title string, items ...Item) Unit {
	return Unit{Number: n, Title: title, Heading: fmt.Sprintf("## %d. %s", n, title), Items: items}
}

// on returns the unit declaring that it depends on the given units; with
// none given, that it depends on nothing.
func (u Unit) on(deps ...int) Unit {
	u.DependsOn = append([]int{}, deps...)
	return u
}
func todo(text string) Item { return Item{Text: text} }
func done(text string) Item { return Item{Text: text, Done: true} }

func profile(t *testing.T, text string) *Profile {
	t.Helper()
	p, err := ParseProfile("plan.yaml", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// golden compares the generated files, joined, with testdata/<name>.golden.
func golden(t *testing.T, name string, out *Output) {
	t.Helper()
	var b strings.Builder
	b.WriteString("==> workflow.yaml <==\n")
	b.Write(out.Workflow)
	for _, f := range out.Prompts {
		b.WriteString("==> " + f.Name + " <==\n")
		b.Write(f.Data)
	}
	path := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != b.String() {
		t.Fatalf("%s differs from the generated plan (run the test with -update and review the diff):\n%s", path, b.String())
	}
}

func TestGenerateGolden(t *testing.T) {
	two := []Unit{
		unit(1, "Parser", todo("1.1 Parse the file; a test covers it"), todo("1.2 Refuse bad input; a test covers it")),
		unit(2, "Command", todo("2.1 Add the command\n  and its usage text"), todo("2.2 Document it")),
	}
	cases := []struct {
		name    string
		profile string
		units   []Unit
		tasks   string
		skipped int
	}{
		{"two-groups", fullProfile, two, "group-1,group-2,suite", 0},
		{"finished-middle", "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n", []Unit{
			unit(1, "First", todo("1.1 a")),
			unit(2, "Second", done("2.1 b"), done("2.2 c")),
			unit(3, "Third", todo("3.1 d")),
			unit(4, "Notes"),
		}, "group-1,group-3", 1},
		{"partly-finished", "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n", []Unit{
			unit(1, "Only", done("1.1 a"), todo("1.2 b"), todo("1.3 c")),
		}, "group-1", 0},
		{"writes", "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read, Edit]\n  writes: [\"internal/**\"]\n", two[:1], "group-1", 0},
		// Chains with final tasks that run whatever happened. These two files
		// were written by the generator as it was before groups could declare
		// dependencies: a chain must keep giving these bytes.
		{"chain-finals", minimalProfile + "final:\n  - id: suite\n    command: go vet ./...\n  - id: cleanup\n    command: ./cleanup.sh\n    trigger_rule: all_done\n", two, "group-1,group-2,suite,cleanup", 0},
		{"chain-always-run", minimalProfile + "final:\n  - id: cleanup\n    command: ./cleanup.sh\n    always_run: true\n", two, "group-1,group-2,cleanup", 0},
		// Two independent groups and one that needs both; a final task that
		// runs whatever happened waits for every group.
		{"independent", minimalProfile + "final:\n  - id: suite\n    command: go vet ./...\n  - id: cleanup\n    command: ./cleanup.sh\n    trigger_rule: all_done\n", []Unit{
			unit(1, "Parser", todo("1.1 a")),
			unit(2, "Format", todo("2.1 b")).on(),
			unit(3, "Command", todo("3.1 c")).on(1, 2),
		}, "group-1,group-2,group-3,suite,cleanup", 0},
		// A group that says nothing waits for everything above it.
		{"after-none", minimalProfile + "final:\n  - id: suite\n    command: go vet ./...\n  - id: report\n    command: ./report.sh\n", []Unit{
			unit(1, "Parser", todo("1.1 a")),
			unit(2, "Command", todo("2.1 b")).on(1),
			unit(3, "Notes", todo("3.1 c")).on(),
			unit(4, "Checks", todo("4.1 d")),
		}, "group-1,group-2,group-3,group-4,suite,report", 0},
		// Assumption approval (the profile documented in docs/planning.md):
		// every generated task is asked for its assumptions.
		{"assumptions", assumptionsProfile, two, "group-1,group-2", 0},
		// Turned off for the generated tasks: the prompts are the usual ones.
		{"assumptions-off", strings.Replace(assumptionsProfile, "  runner: claude\n", "  runner: claude\n  assumption_approval: \"off\"\n", 1), two[:1], "group-1", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Generate(spec(c.units...), profile(t, c.profile), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(out.Tasks, ","); got != c.tasks {
				t.Fatalf("tasks = %s, want %s", got, c.tasks)
			}
			if len(out.Skipped) != c.skipped {
				t.Fatalf("skipped = %v", out.Skipped)
			}
			golden(t, c.name, out)
		})
	}
}

func TestGenerateShape(t *testing.T) {
	s := spec(
		unit(1, "Parser", done("1.1 a"), todo("1.2 b")),
		unit(2, "Done", done("2.1 c")),
		unit(3, "Command", todo("3.1 d")),
	)
	out, err := Generate(s, profile(t, fullProfile), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := string(out.Workflow)
	for _, want := range []string{
		"# Generated by gogol plan (provider openspec) from openspec/changes/add-x\n# tasks.md sha256 ",
		"name: add-x\n",
		"worktree: true",
		"id: group-1\n",
		"id: group-3\n",
		"depends_on:\n      - group-1 # file order, through group-2 (done)\n",
		"prompt: prompts/group-3.md",
		"name: tests",
		"name: tasks-ticked",
		"id: suite\n    executor: shell\n",
		"depends_on: [group-3]",
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("workflow lacks %q:\n%s", want, wf)
		}
	}
	if strings.Contains(wf, "id: group-2") || strings.Contains(wf, "- group-2 #") {
		t.Errorf("a finished group is in the workflow:\n%s", wf)
	}
	if strings.Count(wf, "name: tasks-ticked") != 2 {
		t.Errorf("want one tasks-ticked check per agent task:\n%s", wf)
	}
	p := string(out.Prompts[0].Data)
	for _, want := range []string{
		"# add-x: group 1. Parser",
		"`openspec/changes/add-x/tasks.md` (the task list; your group is \"## 1. Parser\")",
		"`openspec/changes/add-x/proposal.md`",
		"`openspec/changes/add-x/design.md`",
		"`openspec/changes/add-x/specs/b/spec.md`",
		"in this order:\n\n- 1.2 b\n",
		"Already done; do not redo them:\n\n- 1.1 a\n",
		"## Project instructions\n\nRun commands one at a time.\n",
		`{"verdict": "pass"`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(string(out.Prompts[1].Data), "Already done") {
		t.Errorf("a group with nothing done says something is done")
	}

	// Without design.md the prompt does not name it.
	s.Sources = s.Sources[:2]
	out, err = Generate(s, profile(t, fullProfile), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out.Prompts[0].Data), "design.md") {
		t.Errorf("the prompt names a design.md the change does not have")
	}
}

func TestBuildsOnInPrompt(t *testing.T) {
	out, err := Generate(spec(
		unit(1, "Parser", done("a")),
		unit(2, "", todo("b")).on(),
		unit(3, "Command", todo("c")).on(1, 2),
		unit(4, "Checks", todo("d")),
	), profile(t, minimalProfile), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A finished group is named too, and a group without a title by its
	// number; the section stands before the tasks.
	const want = "\n## Builds on\n\n- Group 1: Parser\n- Group 2\n\nUse the results of these groups.\n\n## Your tasks\n"
	for _, f := range out.Prompts {
		has := strings.Contains(string(f.Data), "Builds on")
		switch f.Name {
		case PromptName(3):
			if !strings.Contains(string(f.Data), want) {
				t.Errorf("%s lacks %q:\n%s", f.Name, want, f.Data)
			}
		default: // declared to depend on nothing, or declared nothing
			if has {
				t.Errorf("%s has a Builds on section:\n%s", f.Name, f.Data)
			}
		}
	}
}

func TestGenerateDeterministic(t *testing.T) {
	gen := func(dir string) *Output {
		out, err := Generate(spec(unit(1, "A", todo("1.1 a")), unit(2, "B", todo("2.1 b")).on(), unit(3, "C", todo("3.1 c")).on(2, 1), unit(4, "D", todo("4.1 d"))), profile(t, fullProfile), dir)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a, b := gen(t.TempDir()), gen(t.TempDir())
	if string(a.Workflow) != string(b.Workflow) || len(a.Prompts) != len(b.Prompts) {
		t.Fatal("two plans of the same inputs differ")
	}
	all := string(a.Workflow)
	for i := range a.Prompts {
		if string(a.Prompts[i].Data) != string(b.Prompts[i].Data) {
			t.Fatalf("%s differs", a.Prompts[i].Name)
		}
		all += string(a.Prompts[i].Data)
	}
	for _, line := range strings.Split(all, "\n") {
		for _, word := range strings.Fields(line) {
			if strings.HasPrefix(strings.Trim(word, "`'\"("), "/") && len(word) > 2 && !strings.Contains(line, "awk '") {
				t.Fatalf("an absolute path in the plan: %q", line)
			}
		}
	}
}

func TestGenerateRefusals(t *testing.T) {
	one := spec(unit(1, "A", todo("1.1 a")))
	if _, err := Generate(spec(unit(1, "A", done("1.1 a")), unit(2, "B")), profile(t, fullProfile), t.TempDir()); !errors.Is(err, ErrNothingLeft) {
		t.Fatalf("all done: err = %v", err)
	}
	cases := []struct{ name, profile, want string }{
		{"bad timeout", "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  timeout: soon\n", "profile plan.yaml"},
		{"no runner", "version: v1\n", "profile plan.yaml"},
		{"protected tasks.md", "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  protected_files: [\"openspec/**\"]\n", `"openspec/**" matches openspec/changes/add-x/tasks.md`},
		{"final named like a task twice", "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\nfinal:\n  - {id: a, command: 'true'}\n  - {id: a, command: 'true'}\n", "profile plan.yaml"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Generate(one, profile(t, c.profile), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	_, err := Generate(one, profile(t, "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  timeout: soon\n"), t.TempDir())
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("the invalid timeout is not reported: %v", err)
	}
}

func TestWritesGetTasksFile(t *testing.T) {
	out, err := Generate(spec(unit(1, "A", todo("1.1 a"))),
		profile(t, "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  writes: [\"internal/**\"]\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out.Workflow), `writes: ["internal/**", openspec/changes/add-x/tasks.md]`) {
		t.Fatalf("writes lacks tasks.md:\n%s", out.Workflow)
	}
}

// The generated check is a shell command: run it against real files.
func TestTickedCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "it's tasks.md") // a quote in the path
	// What each group was planned with.
	planned := map[int][]Item{
		1: {{Text: "1.1 a"}, {Text: "1.2 b\n  a continuation line"}},
		2: {{Text: "2.1 c"}, {Text: "2.2 d"}},
		3: {{Text: "3.1 e"}},
	}
	headings := map[int]string{1: "## 1. One", 2: "## 2. Two", 3: "## 3. Three", 4: `## 4. It's "a=b" \n C:\dir é`}
	planned[4] = []Item{{Text: "4.1 f"}}
	run := func(n int, body string) bool {
		t.Helper()
		if body != "" {
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return exec.Command("/bin/sh", "-c", TickedCommand(path, Unit{Number: n, Heading: headings[n], Items: planned[n]})).Run() == nil
	}
	const head = "# Tasks\n\n## 1. One\n\n"
	const two = "\n## 2. Two\n\n"
	cases := []struct {
		name string
		n    int
		body string
		pass bool
	}{
		{"all ticked", 1, head + "- [x] 1.1 a\n- [ X ] 1.2 b\n" + two + "- [ ] 2.1 c\n", true},
		{"one open", 1, head + "- [x] 1.1 a\n- [ ] 1.2 b\n", false},
		{"other group open", 2, head + "- [x] 1.1 a\n" + two + "- [ ] 2.1 c\n- [x] 2.2 d\n", false},
		{"other group open, mine ticked", 2, head + "- [ ] 1.1 a\n" + two + "- [x] 2.1 c\n- [x] 2.2 d\n", true},
		{"tilde is open", 1, head + "- [x] 1.1 a\n- [~] 1.2 b\n", false},
		{"empty box is open", 1, head + "- [x] 1.1 a\n- [] 1.2 b\n", false},
		{"nested open", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n  - [ ] sub\n", false},
		{"star bullet", 1, head + "* [x] 1.1 a\n* [x] 1.2 b\n", true},
		{"text after the group ended", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n## Notes\n\n- [ ] not a task of the group\n", true},
		{"group 1 is not group 10", 1, "## 10. Ten\n\n- [x] 10.1 a\n- [x] 10.2 b\n", false},
		{"heading gone", 3, head + "- [x] 1.1 a\n- [x] 1.2 b\n", false},
		{"a box inside fenced code", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n```\n- [ ] an example\n## 2. not a heading\n```\n", true},
		// Ticking is not the only way to have no open box: the tasks the
		// group was planned with must still be there.
		{"every task deleted", 1, head + two + "- [x] 2.1 c\n", false},
		{"one task deleted", 1, head + "- [x] 1.1 a\n", false},
		{"a task turned into plain text", 1, head + "- [x] 1.1 a\n- 1.2 b\n", false},
		{"a task moved to another group", 1, head + "- [x] 1.1 a\n" + two + "- [x] 1.2 b\n", false},
		{"a ticked box added", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n- [x] 1.3 extra\n", false},
		// The same number of ticked boxes is not the same tasks.
		{"a task replaced by another", 1, head + "- [x] 1.1 a\n- [x] 1.3 unrelated\n", false},
		{"a task reworded", 1, head + "- [x] 1.1 a\n- [x] 1.2 b, mostly\n", false},
		{"tasks in another order", 1, head + "- [x] 1.2 b\n- [x] 1.1 a\n", false},
		{"one task twice", 1, head + "- [x] 1.1 a\n- [x] 1.1 a\n", false},
		// Inside a group no marker makes a task vanish: a box of any content is a task.
		{"a box with an unknown marker is an open task", 1, head + "- [x] 1.1 a\n- [w] 1.2 b\n", false},
		{"a bracketed word in the group is one more task", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n- [TODO] 1.3 c\n", false},
		{"a link is not a box", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n- [the docs](https://example.com) say more\n", true},
		// An empty heading ends the group, with or without a space after it.
		{"an empty heading ends the group", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n##\n\n- [ ] not of the group\n", true},
		{"an empty heading with a space ends the group", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n## \n\n- [ ] not of the group\n", true},
		{"an empty heading of level 1 ends the group", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n#\n\n- [ ] not of the group\n", true},
		// The group is found by its heading line, which must be there once.
		{"the heading rewritten", 1, "# Tasks\n\n## 1. One (done)\n\n- [x] 1.1 a\n- [x] 1.2 b\n", false},
		{"the heading at another level", 1, "# Tasks\n\n### 1. One\n\n- [x] 1.1 a\n- [x] 1.2 b\n", false},
		{"the group split under a repeated heading", 1, head + "- [x] 1.1 a\n\n## 1. One\n\n- [x] 1.2 b\n", false},
		{"the heading repeated with nothing under it", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n## 1. One\n", false},
		{"the heading quoted in fenced code", 1, head + "- [x] 1.1 a\n- [x] 1.2 b\n\n```\n## 1. One\n- [x] 1.1 a\n```\n", true},
		{"the heading with trailing whitespace", 1, "## 1. One \t \n\n- [x] 1.1 a\n- [x] 1.2 b\n", true},
		{"crlf", 1, "## 1. One\r\n\r\n- [x] 1.1 a\r\n- [x] 1.2 b  \r\n", true},
		{"a heading with quotes, =, a backslash and non-ASCII", 4, "## 4. It's \"a=b\" \\n C:\\dir é\n\n- [x] 4.1 f\n", true},
		{"that heading with the backslash read as a newline", 4, "## 4. It's \"a=b\" \n C:\\dir é\n\n- [x] 4.1 f\n", false},
		{"only spacing differs", 1, head + "  -  [x]   1.1 a  \n* [X] 1.2 b\t\r\n  another continuation\n", true},
	}
	for _, c := range cases {
		if got := run(c.n, c.body); got != c.pass {
			t.Errorf("%s: pass = %v, want %v", c.name, got, c.pass)
		}
	}
	os.Remove(path)
	if run(1, "") {
		t.Errorf("a missing file passes")
	}
}

// The checksum computed here is the one the cksum program prints.
func TestCksum(t *testing.T) {
	for _, text := range []string{"", "a", "1.1 a\n1.2 b\n", strings.Repeat("a task with ünicode\n", 300)} {
		cmd := exec.Command("cksum")
		cmd.Stdin = strings.NewReader(text)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		crc, size := cksum([]byte(text))
		if got, want := fmt.Sprintf("%d %d", crc, size), strings.TrimSpace(string(out)); got != want {
			t.Errorf("cksum of %d bytes = %q, the program says %q", len(text), got, want)
		}
	}
}

func TestGeneratedPrompts(t *testing.T) {
	const wf = `# Generated by gogol plan
tasks:
  - id: group-1
    executor: agent
    prompt: prompts/group-1.md
    review:
      prompt: prompts/group-7.md
    env:
      NOTE: |
        prompt: prompts/group-8.md
  - id: group-2
    prompt: prompts/group-9.md
  - id: reviewer
    prompt: prompts/group-5.md
  - id: suite
    command: "true"
`
	got, err := GeneratedPrompts([]byte(wf))
	if err != nil || len(got) != 1 || got[0] != "prompts/group-1.md" {
		t.Errorf("got %v, %v; want only prompts/group-1.md", got, err)
	}
	if _, err := GeneratedPrompts([]byte("tasks: [")); err == nil {
		t.Errorf("a broken file gives no error")
	}
}

func TestParseProfile(t *testing.T) {
	p := profile(t, fullProfile)
	if p.Execution == nil || p.Task == nil || p.Instructions != "Run commands one at a time.\n" || len(p.Final) != 1 {
		t.Fatalf("profile = %+v", p)
	}
	var keys []string
	for i := 0; i < len(p.Task.Content); i += 2 {
		keys = append(keys, p.Task.Content[i].Value)
	}
	if got := strings.Join(keys, ","); got != "runner,model,allowed_tools,permission_mode,max_budget_usd,timeout,max_iterations,protected_files,checks" {
		t.Fatalf("task keys = %s", got)
	}

	cases := []struct{ name, text, want string }{
		{"empty", "", "the file is empty"},
		{"two documents", "version: v1\n---\nversion: v1\n", "more than one YAML document"},
		{"not a mapping", "- a\n", "expected a mapping"},
		{"no version", "task: {runner: claude}\n", `version: expected v1, got ""`},
		{"wrong version", "version: v2\n", `version: expected v1, got "v2"`},
		{"unknown key", "version: v1\ntasks: []\n", `unknown key "tasks"`},
		{"twice", "version: v1\ntask: {}\ntask: {}\n", "given twice"},
		{"task not a mapping", "version: v1\ntask: [a]\n", "task: expected a mapping"},
		{"execution not a mapping", "version: v1\nexecution: 3\n", "execution: expected a mapping"},
		{"instructions not text", "version: v1\ninstructions: [a]\n", "instructions: expected text"},
		{"final not a list", "version: v1\nfinal: {id: a}\n", "final: expected a list"},
		{"tasks-ticked", "version: v1\ntask:\n  checks:\n    - {name: tasks-ticked, command: 'true'}\n", `task.checks: the name "tasks-ticked"`},
		{"final without id", "version: v1\nfinal:\n  - {command: 'true'}\n", "final[0]: id is required"},
		{"final without command", "version: v1\nfinal:\n  - {id: a}\n", "final[0] (a): command is required"},
		{"final agent", "version: v1\nfinal:\n  - {id: a, command: x, executor: agent}\n", `executor "agent"`},
		{"final depends_on", "version: v1\nfinal:\n  - {id: a, command: x, depends_on: [b]}\n", "final[0] (a): depends_on"},
		{"final named like a group", "version: v1\nfinal:\n  - {id: group-2, command: x}\n", `id "group-2" is the name of a generated task`},
		{"final not a mapping", "version: v1\nfinal:\n  - text\n", "final[0]: expected a shell task"},
		// An alias can name its own ancestor; none is accepted, so nothing recurses.
		{"cyclic alias", "version: v1\ntask:\n  runner: claude\n  env: &cycle\n    - *cycle\n", "line 4: YAML anchors, aliases and merge keys are not supported"},
		{"anchor", "version: v1\ntask:\n  runner: &r claude\n", "line 3: YAML anchors"},
		{"merge key", "version: v1\nexecution: &e {worktree: true}\ntask:\n  <<: *e\n", "YAML anchors, aliases and merge keys"},
	}
	for _, k := range ownedTaskKeys {
		cases = append(cases, struct{ name, text, want string }{"owned " + k, "version: v1\ntask:\n  " + k + ": x\n", "task." + k + ": the plan sets this field itself"})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseProfile("dir/plan.yaml", []byte(c.text))
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "profile dir/plan.yaml") {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestParseProfileGroupChecks(t *testing.T) {
	p := profile(t, "version: v1\ngroup_checks: {0: [], 2: [{name: unit, command: 'true'}]}\n")
	if got := p.groupChecks; len(got) != 2 || got[0].number != 0 || len(got[0].checks) != 0 ||
		got[1].number != 2 || len(got[1].checks) != 1 {
		t.Fatalf("group checks = %+v", got)
	}
	for body, want := range map[string]string{
		"[]":                          "expected a mapping",
		"{2: [], 2: []}":              "group_checks.2: group number is given twice",
		"{02: []}":                    "expected a non-negative decimal group number",
		"{+2: []}":                    "expected a non-negative decimal group number",
		"{-2: []}":                    "expected a non-negative decimal group number",
		"{'2': []}":                   "expected a non-negative decimal group number",
		"{2: null}":                   "group_checks.2: expected a list of checks",
		"{2: [oops]}":                 "group_checks.2[0]: expected a check mapping",
		"{2: &checks [], 3: *checks}": "YAML anchors, aliases and merge keys are not supported",
	} {
		t.Run(body, func(t *testing.T) {
			_, err := ParseProfile("plan.yaml", []byte("version: v1\ngroup_checks: "+body+"\n"))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}

func TestGenerateGroupChecks(t *testing.T) {
	s := spec(unit(1, "First", todo("a")), unit(3, "Finished", done("b")), unit(7, "Last", todo("c")))
	const checks = `group_checks:
  3: [{name: skipped, command: 'false', timeout: invalid}]
  7:
    - {name: contract, command: 'true'}
    - {name: migration, command: 'true'}
`
	for _, test := range []struct {
		name, input string
		want        []string
	}{
		{"shared and group checks", fullProfile + checks, []string{"tests,tasks-ticked", "tests,contract,migration,tasks-ticked"}},
		{"group checks only", minimalProfile + checks, []string{"tasks-ticked", "contract,migration,tasks-ticked"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := profile(t, test.input)
			out, err := Generate(s, p, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			wf, err := workflowfile.Parse(strings.NewReader(string(out.Workflow)))
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range []string{"group-1", "group-7"} {
				task := wf.Tasks[i]
				var names []string
				for _, c := range task.Checks {
					names = append(names, c.Name)
				}
				if got := strings.Join(names, ","); task.ID != id || got != test.want[i] {
					t.Errorf("task %s checks = %s, want %s checks = %s", task.ID, got, id, test.want[i])
				}
			}
			if strings.Contains(string(out.Workflow), "skipped") {
				t.Fatal("a completed group's check was emitted")
			}
		})
	}
}

func TestGenerateGroupCheckRefusals(t *testing.T) {
	open := spec(unit(1, "First", todo("a")))
	finished := spec(unit(1, "First", done("a")))
	for _, test := range []struct {
		name, profile, want string
		spec                *Spec
	}{
		{"unknown open", fullProfile + "group_checks: {2: []}\n", "group_checks.2: unknown group 2", open},
		{"unknown finished", fullProfile + "group_checks: {2: []}\n", "group_checks.2: unknown group 2", finished},
		{"shared name", fullProfile + "group_checks: {1: [{name: Tests, command: 'true'}]}\n", "duplicate check name", open},
		{"group name", minimalProfile + "group_checks: {1: [{name: a, command: 'true'}, {name: A, command: 'true'}]}\n", "duplicate check name", open},
		{"reserved name", minimalProfile + "group_checks: {1: [{name: Tasks-Ticked, command: 'true'}]}\n", "duplicate check name", open},
		{"bad timeout", minimalProfile + "group_checks: {1: [{name: a, command: 'true', timeout: invalid}]}\n", `invalid timeout "invalid"`, open},
		{"missing command", minimalProfile + "group_checks: {1: [{name: a}]}\n", `check "a" requires a non-empty command`, open},
		{"unknown check field", minimalProfile + "group_checks: {1: [{name: a, run: 'true'}]}\n", `unknown field "run" in a check`, open},
		{"malformed shared checks", minimalProfile + "  checks: oops\ngroup_checks: {1: [{name: a, command: 'true'}]}\n", "checks", open},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Generate(test.spec, profile(t, test.profile), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "profile plan.yaml") {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}
