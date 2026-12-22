package plan

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// lanesProfile is the profile of docs/planning.md that runs independent
// groups in lanes.
const lanesProfile = `version: v1
lanes: true
execution:
  worktree: true
  max_parallel: 2
task:
  runner: claude
  allowed_tools: [Read, Edit]
  checks:
    - name: tests
      command: go test ./...
group_writes:
  1: ["internal/parser/**"]
  2: ["internal/format/**"]
  3: ["internal/cli/**", "docs/**"]
`

func lanesUnits() []Unit {
	return []Unit{
		unit(1, "Parser", todo("1.1 a")),
		unit(2, "Format", todo("2.1 b")).on(),
		unit(3, "Command", todo("3.1 c")).on(1, 2),
	}
}

func TestDocumentedLanesProfile(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "planning.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "```yaml\n"+lanesProfile+"```\n") {
		t.Fatalf("docs/planning.md does not hold the profile of the lanes golden plan:\n%s", lanesProfile)
	}
}

// Groups as lanes, with their own areas.
func TestGenerateLanes(t *testing.T) {
	out, err := Generate(spec(lanesUnits()...), profile(t, lanesProfile+"final:\n  - id: suite\n    command: go vet ./...\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !out.Lanes || !out.Independent {
		t.Fatalf("lanes = %v, independent = %v", out.Lanes, out.Independent)
	}
	golden(t, "lanes", out)
	w, err := workflowfile.Parse(strings.NewReader(string(out.Workflow)))
	if err != nil {
		t.Fatal(err)
	}
	for id, area := range map[string][]string{
		"group-1": {"internal/parser/**", "openspec/changes/add-x/tasks.md"},
		"group-2": {"internal/format/**", "openspec/changes/add-x/tasks.md"},
		"group-3": {"internal/cli/**", "docs/**", "openspec/changes/add-x/tasks.md"},
	} {
		task, _ := w.Task(id)
		if !task.Lane() || strings.Join(task.Writes, ",") != strings.Join(area, ",") {
			t.Errorf("%s: lane %v, writes %v", id, task.Lane(), task.Writes)
		}
		var names []string
		for _, c := range task.Checks {
			names = append(names, c.Name)
			if c.Name == ScopeCheck && !c.LaneOnly {
				t.Errorf("%s: tasks-scope is not lane_only", id)
			}
		}
		if got := strings.Join(names, ","); got != "tests,tasks-ticked,tasks-scope" {
			t.Errorf("%s: checks %s", id, got)
		}
	}
	if suite, _ := w.Task("suite"); suite.Lane() {
		t.Errorf("a final task is a lane")
	}

	// A command with several tasks, so a newline in it, reads back as it
	// was made.
	two := unit(1, "Parser", todo("1.1 a"), todo("1.2 b 'quoted'\n  more"))
	out2, err := Generate(spec(two), profile(t, lanesProfile[:strings.Index(lanesProfile, "  2:")]), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w2, _ := workflowfile.Parse(strings.NewReader(string(out2.Workflow)))
	g1, _ := w2.Task("group-1")
	if c := g1.Checks[len(g1.Checks)-1]; c.Command != ScopeCommand("openspec/changes/add-x/tasks.md", two) {
		t.Errorf("tasks-scope reads back as %q", c.Command)
	}

	// task.writes is every group's area where group_writes has none.
	common := strings.Replace(lanesProfile, "  allowed_tools: [Read, Edit]\n", "  allowed_tools: [Read, Edit]\n  writes: [\"src/**\"]\n", 1)
	common = common[:strings.Index(common, "group_writes:")] + "group_writes:\n  2: [\"internal/format/**\"]\n"
	out, err = Generate(spec(lanesUnits()...), profile(t, common), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, _ = workflowfile.Parse(strings.NewReader(string(out.Workflow)))
	for id, want := range map[string]string{"group-1": "src/**", "group-2": "internal/format/**", "group-3": "src/**"} {
		task, _ := w.Task(id)
		if strings.Join(task.Writes, ",") != want+",openspec/changes/add-x/tasks.md" {
			t.Errorf("%s: writes %v", id, task.Writes)
		}
	}
}

// what lanes require of a profile.
func TestLanesProfileRefusals(t *testing.T) {
	for name, c := range map[string]struct{ text, want string }{
		"lanes not a bool":    {"version: v1\nlanes: yes please\n", `lanes: expected true or false`},
		"lanes quoted":        {"version: v1\nlanes: \"true\"\n", `lanes: expected true or false`},
		"no worktree":         {"version: v1\nlanes: true\n", "execution.worktree"},
		"worktree false":      {"version: v1\nlanes: true\nexecution: {worktree: false}\n", "execution.worktree"},
		"rollback":            {"version: v1\nlanes: true\nexecution: {worktree: true}\ntask: {rollback: on_failure}\n", "task.rollback"},
		"task approval":       {"version: v1\nlanes: true\nexecution: {worktree: true}\ntask: {assumption_approval: task}\n", "task.assumption_approval"},
		"execution approval":  {"version: v1\nlanes: true\nexecution: {worktree: true, assumption_approval: task}\n", "execution.assumption_approval"},
		"isolation in task":   {"version: v1\ntask: {isolation: worktree}\n", "task.isolation: the plan sets this field itself"},
		"tasks-scope taken":   {"version: v1\nlanes: true\nexecution: {worktree: true}\ntask:\n  checks:\n    - {name: tasks-scope, command: 'true'}\n", `the name "tasks-scope"`},
		"areas without lanes": {"version: v1\ngroup_writes: {1: [src/**]}\n", "group_writes: a group's write area is for lanes"},
		"area not a list":     {"version: v1\nlanes: true\nexecution: {worktree: true}\ngroup_writes: {1: src/**}\n", "group_writes.1: expected a non-empty list"},
		"area empty":          {"version: v1\nlanes: true\nexecution: {worktree: true}\ngroup_writes: {1: []}\n", "group_writes.1: expected a non-empty list"},
		"area number":         {"version: v1\nlanes: true\nexecution: {worktree: true}\ngroup_writes: {'1': [a]}\n", "expected a non-negative decimal group number"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseProfile("plan.yaml", []byte(c.text))
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "profile plan.yaml") {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	// A group without an area is named, with group_writes.
	text := lanesProfile[:strings.Index(lanesProfile, "group_writes:")] + "group_writes:\n  1: [\"internal/parser/**\"]\n"
	_, err := Generate(spec(lanesUnits()...), profile(t, text), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "group 2 has no write area") || !strings.Contains(err.Error(), "group_writes.2") {
		t.Fatalf("no area: err = %v", err)
	}
	// ... but a finished group needs none.
	units := lanesUnits()
	units[1].Items = []Item{done("2.1 b")}
	units[2].Items = []Item{done("3.1 c")}
	if _, err := Generate(spec(units...), profile(t, text), t.TempDir()); err != nil {
		t.Fatalf("finished groups without an area: %v", err)
	}
	_, err = Generate(spec(lanesUnits()...), profile(t, lanesProfile+"  9: [x/**]\n"), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "group_writes.9: unknown group 9") {
		t.Fatalf("unknown group: err = %v", err)
	}
}

// The max_parallel refusal names lanes as a way on, and
// lanes lift it; the notice is the plan command's.
func TestLanesLiftTheRefusal(t *testing.T) {
	units := []Unit{unit(1, "A", todo("1.1 a")), unit(2, "B", todo("2.1 b")).on()}
	_, err := Generate(spec(units...), profile(t, "version: v1\nexecution: {max_parallel: 2}\n"+strings.TrimPrefix(minimalProfile, "version: v1\n")), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "execution.max_parallel") || !strings.Contains(err.Error(), "lanes: true") {
		t.Fatalf("err = %v", err)
	}
	out, err := Generate(spec(units...), profile(t, "version: v1\nlanes: true\nexecution: {worktree: true, max_parallel: 2}\n"+strings.TrimPrefix(minimalProfile, "version: v1\n")+"  writes: [src/**]\n"), t.TempDir())
	if err != nil || !out.Lanes {
		t.Fatalf("lanes: %v", err)
	}
	// Without lanes there is no tasks-scope.
	out, err = Generate(spec(units[:1]...), profile(t, minimalProfile), t.TempDir())
	if err != nil || strings.Contains(string(out.Workflow), ScopeCheck) || strings.Contains(string(out.Workflow), "isolation") {
		t.Fatalf("without lanes: %v\n%s", err, out.Workflow)
	}
}

// The generated tasks-scope check is a shell command: run it against a
// real repository for each case of "A lane changes only its own boxes".
func TestScopeCommand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "it's sub") // the check runs from a subdirectory
	if err := os.MkdirAll(filepath.Join(sub, "spec"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = sub
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	const path = "spec/tasks.md"
	g1 := Unit{Number: 1, Heading: "## 1. One", Items: []Item{{Text: "1.1 a"}, {Text: "1.2 b\n  more"}}}
	const base = "# Tasks\n\nIntro text.\n\n## 1. One\n\n- [ ] 1.1 a\n- [ ] 1.2 b\n  more\n\n```\n- [ ] 1.1 a\n```\n\n## 2. Two\n\n- [ ] 2.1 c\n- [x] 2.2 d\n\n## Notes\n\n- [ ] 1.1 a\n"
	commit := func(body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sub, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn("add", "-A")
		gitIn("commit", "-q", "--allow-empty", "-m", "x")
		return gitIn("rev-parse", "HEAD")
	}
	baseSHA := commit(base)
	run := func(u Unit, laneBase, body string) bool {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sub, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", ScopeCommand(path, u))
		cmd.Dir = sub
		cmd.Env = append(os.Environ(), "GOGOL_LANE_BASE="+laneBase)
		return cmd.Run() == nil
	}
	cases := []struct {
		name string
		body string
		pass bool
	}{
		{"unchanged", base, true},
		{"only its own ticks", strings.Replace(base, "- [ ] 1.1 a\n- [ ] 1.2 b", "- [x] 1.1 a\n- [X] 1.2 b", 1), true},
		{"one of its own ticks", strings.Replace(base, "- [ ] 1.2 b", "- [ x ] 1.2 b", 1), true},
		{"crlf and trailing spaces", strings.ReplaceAll(strings.Replace(base, "- [ ] 1.1 a\n", "- [x] 1.1 a  \n", 1), "\n", "\r\n"), true},
		{"ticks a box of group 2", strings.Replace(base, "- [ ] 2.1 c", "- [x] 2.1 c", 1), false},
		{"unticks a box of group 2", strings.Replace(base, "- [x] 2.2 d", "- [ ] 2.2 d", 1), false},
		{"rewords the heading of group 2", strings.Replace(base, "## 2. Two", "## 2. Two (later)", 1), false},
		{"edits a line outside every group", strings.Replace(base, "Intro text.", "Intro text, edited.", 1), false},
		{"edits its own continuation line", strings.Replace(base, "  more", "  more and more", 1), false},
		{"rewords its own task while ticking", strings.Replace(base, "- [ ] 1.1 a", "- [x] 1.1 a, done", 1), false},
		{"ticks the example in fenced code", strings.Replace(base, "```\n- [ ] 1.1 a", "```\n- [x] 1.1 a", 1), false},
		{"ticks a box of the same text outside the group", strings.Replace(base, "## Notes\n\n- [ ] 1.1 a", "## Notes\n\n- [x] 1.1 a", 1), false},
		{"adds a line", base + "- [x] 1.3 extra\n", false},
		{"removes a line", strings.Replace(base, "Intro text.\n\n", "", 1), false},
		{"moves its tasks", strings.Replace(base, "- [ ] 1.1 a\n- [ ] 1.2 b", "- [x] 1.2 b\n- [x] 1.1 a", 1), false},
		{"reindents its own line", strings.Replace(base, "- [ ] 1.1 a", "    - [x] 1.1 a", 1), false},
		{"changes its marker", strings.Replace(base, "- [ ] 1.1 a", "* [x] 1.1 a", 1), false},
		{"changes the spacing after the marker", strings.Replace(base, "- [ ] 1.1 a", "-  [x] 1.1 a", 1), false},
		{"changes the spacing after the box", strings.Replace(base, "- [ ] 1.1 a", "- [x]  1.1 a", 1), false},
		{"reindents and changes the marker", strings.Replace(base, "- [ ] 1.1 a", "    * [x] 1.1 a", 1), false},
		{"ticks with a capital X", strings.Replace(base, "- [ ] 1.1 a", "- [X] 1.1 a", 1), true},
		{"turns a box to a tilde", strings.Replace(base, "- [ ] 1.1 a", "- [~] 1.1 a", 1), false},
	}
	for _, c := range cases {
		if got := run(g1, baseSHA, c.body); got != c.pass {
			t.Errorf("%s: pass = %v, want %v", c.name, got, c.pass)
		}
	}
	// Its own box ticked at the base and opened by the lane.
	ticked := commit(strings.Replace(base, "- [ ] 1.1 a", "- [x] 1.1 a", 1))
	if run(g1, ticked, base) {
		t.Errorf("unticks its own box: passes")
	}
	if !run(g1, ticked, strings.Replace(base, "- [ ] 1.1 a\n- [ ] 1.2 b", "- [x] 1.1 a\n- [x] 1.2 b", 1)) {
		t.Errorf("ticks the rest on a base with one ticked: fails")
	}
	// Without a base, with a base that lacks the file, without the file.
	if run(g1, "", base) {
		t.Errorf("no GOGOL_LANE_BASE: passes")
	}
	os.Remove(filepath.Join(sub, path))
	gitIn("add", "-A")
	gitIn("commit", "-q", "-m", "gone")
	if run(g1, gitIn("rev-parse", "HEAD"), base) {
		t.Errorf("the base lacks the file: passes")
	}
	cmd := exec.Command("/bin/sh", "-c", ScopeCommand(path, g1))
	cmd.Dir = sub
	cmd.Env = append(os.Environ(), "GOGOL_LANE_BASE="+baseSHA)
	os.Remove(filepath.Join(sub, path))
	if cmd.Run() == nil {
		t.Errorf("no tasks file: passes")
	}
}
