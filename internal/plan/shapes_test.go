package plan

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The unit shapes of a v2 provider file, each read from a fixture
// and planned, with its generated checks run by sh.

// example loads a provider file of examples/plan/providers: a format added
// with one file and no code.
func example(t *testing.T, name string) *ProviderFile {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "examples", "plan", "providers", name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p, err := DecodeProvider(f)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fixture copies testdata/shapes/name into a temporary directory and
// changes into it.
func fixture(t *testing.T, name string) {
	t.Helper()
	src, err := filepath.Abs(filepath.Join("testdata", "shapes", name))
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	err = filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		write(t, filepath.Join(dst, rel), string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dst)
}

type unitSummary struct {
	number int
	title  string
	tasks  string // the first line of each item, a tick as x
}

func summarize(units []Unit) []unitSummary {
	var out []unitSummary
	for _, u := range units {
		var items []string
		for _, it := range u.Items {
			mark := " "
			if it.Done {
				mark = "x"
			}
			items = append(items, mark+itemLine(it.Text))
		}
		out = append(out, unitSummary{u.Number, u.Title, strings.Join(items, "|")})
	}
	return out
}

func sameUnits(t *testing.T, got []Unit, want []unitSummary) {
	t.Helper()
	g := summarize(got)
	if len(g) != len(want) {
		t.Fatalf("units = %+v, want %+v", g, want)
	}
	for i := range want {
		if g[i] != want[i] {
			t.Errorf("unit %d = %+v, want %+v", i, g[i], want[i])
		}
	}
}

// sh runs a generated check in the current directory.
func sh(command string, env ...string) bool {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = append(os.Environ(), env...)
	return cmd.Run() == nil
}

// tick replaces old by new in file, once, and fails when it is not there.
func tick(t *testing.T, file, old, new string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s has no %q", file, old)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(data), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func unitNumbered(t *testing.T, s *Spec, n int) Unit {
	t.Helper()
	for _, u := range s.Units {
		if u.Number == n {
			return u
		}
	}
	t.Fatalf("no unit %d", n)
	return Unit{}
}

const plainProfile = "version: v1\ntask:\n  runner: claude\n"

func TestKiroItems(t *testing.T) {
	p := example(t, "kiro")
	fixture(t, "kiro")
	s, err := p.Read(".kiro/specs/report-export")
	if err != nil {
		t.Fatal(err)
	}
	sameUnits(t, s.Units, []unitSummary{
		{1, "Report model", "x1. Report model|x1.1 Define the Report and Row types|x1.2 Write a property test for row order"},
		{2, "CSV export", " 2. CSV export| 2.1 Write rows as CSV|x2.2 Add the export command"},
		{3, "Checkpoint - Ensure all tests pass", " 3. Checkpoint - Ensure all tests pass"},
		{4, "JSON export", " 4. JSON export| 4.1 Write rows as JSON"},
	})
	if got := paths(s); got != ".kiro/specs/report-export/tasks.md .kiro/specs/report-export/requirements.md .kiro/specs/report-export/design.md" {
		t.Errorf("sources = %s", got)
	}
	// The detail lines of a sub-task belong to it.
	if text := s.Units[1].Items[1].Text; !strings.Contains(text, "_Requirements: 2.1_") {
		t.Errorf("2.1 = %q", text)
	}
	out, err := Generate(s, profile(t, plainProfile), "plans/x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(out.Tasks, " "); got != "group-2 group-3 group-4" {
		t.Errorf("tasks = %s", got)
	}
	var prompt string
	for _, f := range out.Prompts {
		if f.Name == PromptName(2) {
			prompt = string(f.Data)
		}
	}
	for _, want := range []string{`your task is the checkbox "2. CSV export" and the ones below it`, "The line of the task itself, `2. CSV export`, is a task too"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt of task 2 lacks %q:\n%s", want, prompt)
		}
	}

	file := ".kiro/specs/report-export/tasks.md"
	two, three := unitNumbered(t, s, 2), unitNumbered(t, s, 3)
	if sh(TickedCommand(file, two)) {
		t.Fatal("tasks-ticked of task 2 passes with open boxes")
	}
	tick(t, file, "- [ ] 2.1 Write rows", "- [x] 2.1 Write rows")
	if sh(TickedCommand(file, two)) {
		t.Fatal("tasks-ticked of task 2 passes while its own box is open")
	}
	tick(t, file, "- [ ] 2. CSV export", "- [x] 2. CSV export")
	if !sh(TickedCommand(file, two)) {
		t.Fatal("tasks-ticked of task 2 fails with every box ticked")
	}
	// A task without sub-tasks is its own box; its plain bullet is text.
	tick(t, file, "- [ ] 3. Checkpoint", "- [x] 3. Checkpoint")
	if !sh(TickedCommand(file, three)) {
		t.Fatal("tasks-ticked of task 3 fails once ticked")
	}
	// Renumbering the item loses it.
	tick(t, file, "- [x] 2. CSV export", "- [x] 5. CSV export")
	if sh(TickedCommand(file, two)) {
		t.Fatal("tasks-ticked of task 2 passes after its line was rewritten")
	}
}

func TestKiroItemScope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	p := example(t, "kiro")
	fixture(t, "kiro")
	s, err := p.Read(".kiro/specs/report-export")
	if err != nil {
		t.Fatal(err)
	}
	base := commitAll(t)
	file := ".kiro/specs/report-export/tasks.md"
	two := unitNumbered(t, s, 2)
	env := "GOGOL_LANE_BASE=" + base
	tick(t, file, "- [ ] 2. CSV export", "- [x] 2. CSV export")
	tick(t, file, "- [ ] 2.1 Write rows", "- [x] 2.1 Write rows")
	if !sh(ScopeCommand(file, two), env) {
		t.Fatal("tasks-scope of task 2 fails when it ticks its own boxes")
	}
	tick(t, file, "- [ ] 4.1 Write rows", "- [x] 4.1 Write rows")
	if sh(ScopeCommand(file, two), env) {
		t.Fatal("tasks-scope of task 2 passes when it ticks a box of task 4")
	}
}

// commitAll makes the current directory a repository with everything in
// one commit and returns its id.
func commitAll(t *testing.T) string {
	t.Helper()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("add", "-A")
	run("commit", "-q", "-m", "base")
	return run("rev-parse", "HEAD")
}

func TestBMADStories(t *testing.T) {
	p := example(t, "bmad-story")
	fixture(t, "bmad")
	s, err := p.Read("docs/stories")
	if err != nil {
		t.Fatal(err)
	}
	// Natural order: 1.10 after 1.2. A box of another section is text.
	sameUnits(t, s.Units, []unitSummary{
		{1, "Story 1.1: Sign in", "xTask 1: Form (AC: 1)|xAdd the form|xValidate it"},
		{2, "Story 1.2: Sign out", " Task 1: Button (AC: 1)| Add the button| Clear the session"},
		{3, "Story 1.10: Audit log", " Task 1: Log sign-ins (AC: 1)"},
	})
	if s.Units[2].File != "docs/stories/1.10.story.md" {
		t.Errorf("unit 3 is in %s", s.Units[2].File)
	}
	out, err := Generate(s, profile(t, "version: v1\ntask:\n  runner: claude\n  writes: [\"src/**\"]\n"), "plans/x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(out.Tasks, " "); got != "group-2 group-3" {
		t.Errorf("tasks = %s", got)
	}
	wf := string(out.Workflow)
	if !strings.Contains(wf, "writes: [\"src/**\", docs/stories/1.2.story.md]") && !strings.Contains(wf, "- docs/stories/1.2.story.md") {
		t.Errorf("group-2 cannot write its story:\n%s", wf)
	}
	var prompt string
	for _, f := range out.Prompts {
		if f.Name == PromptName(2) {
			prompt = string(f.Data)
		}
	}
	if !strings.Contains(prompt, "`docs/stories/1.2.story.md` (the task list of your story; your tasks are under \"## Tasks / Subtasks\")") {
		t.Errorf("prompt of story 2:\n%s", prompt)
	}
	if strings.Contains(prompt, "1.1.story.md") || strings.Contains(prompt, "1.10.story.md") {
		t.Errorf("prompt of story 2 names the files of other stories:\n%s", prompt)
	}
	if !strings.Contains(prompt, "docs/prd.md") {
		t.Errorf("prompt of story 2 does not name the PRD:\n%s", prompt)
	}

	file := "docs/stories/1.2.story.md"
	two := unitNumbered(t, s, 2)
	if sh(TickedCommand(file, two)) {
		t.Fatal("tasks-ticked of story 2 passes with open boxes")
	}
	for _, line := range []string{"- [ ] Task 1: Button", "  - [ ] Add the button", "  - [ ] Clear the session"} {
		tick(t, file, line, strings.Replace(line, "[ ]", "[x]", 1))
	}
	if !sh(TickedCommand(file, two)) {
		t.Fatal("tasks-ticked of story 2 fails with every box ticked")
	}
}

func TestBMADStoryScope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	p := example(t, "bmad-story")
	fixture(t, "bmad")
	s, err := p.Read("docs/stories")
	if err != nil {
		t.Fatal(err)
	}
	base := commitAll(t)
	file := "docs/stories/1.2.story.md"
	two := unitNumbered(t, s, 2)
	env := "GOGOL_LANE_BASE=" + base
	tick(t, file, "  - [ ] Add the button", "  - [x] Add the button")
	if !sh(ScopeCommand(file, two), env) {
		t.Fatal("tasks-scope of story 2 fails when it ticks its own box")
	}
	tick(t, file, "- [ ] Not a task", "- [x] Not a task")
	if sh(ScopeCommand(file, two), env) {
		t.Fatal("tasks-scope of story 2 passes when it ticks a box of Dev Notes")
	}
}

func TestBMADStoryWithoutTheSection(t *testing.T) {
	p := example(t, "bmad-story")
	fixture(t, "bmad")
	write(t, "docs/stories/2.1.story.md", "# Story 2.1: Draft\n\n## Status\n\nDraft\n")
	if _, err := p.Read("docs/stories"); err == nil || !strings.Contains(err.Error(), `docs/stories/2.1.story.md: no section "## Tasks / Subtasks"`) {
		t.Errorf("err = %v", err)
	}
	os.Remove("docs/stories/2.1.story.md")
	for _, f := range []string{"1.1", "1.2", "1.10"} {
		os.Remove("docs/stories/" + f + ".story.md")
	}
	if _, err := p.Read("docs/stories"); err == nil || !strings.Contains(err.Error(), "no file matches") {
		t.Errorf("err = %v", err)
	}
}

const levelsProvider = "version: v2\nname: steps\ntasks: tasks.md\nunit:\n  noun: step\n  heading: \"### Step {number}: {title}\"\n"

func TestHeadingsOfLevel3(t *testing.T) {
	p := provider(t, levelsProvider)
	fixture(t, "levels")
	s, err := p.Read("plan")
	if err != nil {
		t.Fatal(err)
	}
	// A deeper heading and its boxes belong to the unit.
	sameUnits(t, s.Units, []unitSummary{
		{1, "Parse", " read the input|xreject bad input| log what was rejected"},
		{2, "Render", " print the result"},
	})
	file := "plan/tasks.md"
	one := unitNumbered(t, s, 1)
	tick(t, file, "- [ ] read the input", "- [x] read the input")
	tick(t, file, "- [ ] log what", "- [x] log what")
	if !sh(TickedCommand(file, one)) {
		t.Fatal("tasks-ticked of step 1 fails with its boxes ticked")
	}
	// A heading above the level ends the unit: a box after it is refused.
	write(t, "plan/tasks.md", strings.Replace(mustRead(t, file), "Nothing here yet.", "- [ ] orphan", 1))
	if _, err := p.Read("plan"); err == nil || !strings.Contains(err.Error(), "a checkbox outside a step") {
		t.Errorf("err = %v", err)
	}
}

func TestHeadingLevelChecksOnlyItsRegion(t *testing.T) {
	p := provider(t, levelsProvider)
	fixture(t, "levels")
	write(t, "plan/tasks.md", strings.Replace(mustRead(t, "plan/tasks.md"), "Nothing here yet.", "### Step 3: Later\n- [ ] later", 1))
	s, err := p.Read("plan")
	if err != nil {
		t.Fatal(err)
	}
	two := unitNumbered(t, s, 2)
	tick(t, "plan/tasks.md", "- [ ] print", "- [x] print")
	if !sh(TickedCommand("plan/tasks.md", two)) {
		t.Fatal("tasks-ticked of step 2 fails although the open box is under ## Milestone B")
	}
}

func mustRead(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const sectionsProvider = "version: v2\nname: backlog\ntasks: tasks.md\nunit:\n  noun: section\n  heading: \"## {title}\"\n"

func TestUnnumberedSections(t *testing.T) {
	p := provider(t, sectionsProvider)
	fixture(t, "sections")
	s, err := p.Read("backlog")
	if err != nil {
		t.Fatal(err)
	}
	sameUnits(t, s.Units, []unitSummary{
		{1, "Search", " index the titles| query the index"},
		{2, "Export", " write CSV"},
		{3, "Notes", ""},
	})
	if d := s.Units[1].DependsOn; d == nil || len(d) != 0 {
		t.Errorf("Export depends on %v", d)
	}
	out, err := Generate(s, profile(t, plainProfile), "plans/x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(out.Tasks, " "); got != "group-1 group-2" {
		t.Errorf("tasks = %s", got)
	}
	export := unitNumbered(t, s, 2)
	tick(t, "backlog/tasks.md", "- [ ] write CSV", "- [x] write CSV")
	if !sh(TickedCommand("backlog/tasks.md", export)) {
		t.Fatal("tasks-ticked of Export fails once ticked")
	}
	// A repeated heading, and an empty one.
	write(t, "backlog/tasks.md", mustRead(t, "backlog/tasks.md")+"\n## Search\n- [ ] again\n")
	if _, err := p.Read("backlog"); err == nil || !strings.Contains(err.Error(), `the heading "## Search" is already on line 3`) {
		t.Errorf("err = %v", err)
	}
	write(t, "backlog/tasks.md", "##\n- [ ] orphan\n")
	if _, err := p.Read("backlog"); err == nil || !strings.Contains(err.Error(), "a checkbox outside a section") {
		t.Errorf("err = %v", err)
	}
}

func TestSeveralTasksFiles(t *testing.T) {
	p := provider(t, "version: v2\nname: parts\ntasks: [backend.md, frontend.md]\nunit:\n  noun: group\n  heading: \"## {number}. {title}\"\n")
	t.Chdir(t.TempDir())
	write(t, "f/backend.md", "## 1. API\n- [ ] a\n\n## 2. Store\n- [ ] b\n")
	write(t, "f/frontend.md", "## 3. Page\nDepends on: 1\n- [ ] c\n")
	s, err := p.Read("f")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "f/backend.md f/frontend.md" {
		t.Errorf("sources = %s", got)
	}
	out, err := Generate(s, profile(t, "version: v1\ntask:\n  runner: claude\n  writes: [\"src/**\"]\n"), "plans/x")
	if err != nil {
		t.Fatal(err)
	}
	if got := out.DependsOn["group-3"]; len(got) != 1 || got[0] != "group-1" {
		t.Errorf("group-3 depends on %v", got)
	}
	three := unitNumbered(t, s, 3)
	if three.File != "f/frontend.md" {
		t.Errorf("unit 3 is in %s", three.File)
	}
	tick(t, "f/frontend.md", "- [ ] c", "- [x] c")
	if !sh(TickedCommand(three.File, three)) {
		t.Error("tasks-ticked of group 3 fails once ticked")
	}
	// The header hashes both files as sha256sum prints them.
	want := sum([]byte(sum([]byte("## 1. API\n- [ ] a\n\n## 2. Store\n- [ ] b\n")) + "  f/backend.md\n" + sum([]byte("## 3. Page\nDepends on: 1\n- [ ] c\n")) + "  f/frontend.md\n"))
	if !strings.Contains(string(out.Workflow), " sha256 "+want+", profile") {
		t.Errorf("header:\n%s", strings.SplitN(string(out.Workflow), "\n", 3)[1])
	}

	write(t, "f/frontend.md", "## 1. Page\n- [ ] c\n")
	if _, err := p.Read("f"); err == nil || !strings.Contains(err.Error(), "f/frontend.md:1: group 1 is already defined on f/backend.md:1") {
		t.Errorf("err = %v", err)
	}
	os.Remove("f/frontend.md")
	if _, err := p.Read("f"); err == nil || !strings.Contains(err.Error(), "f/frontend.md: no such file") {
		t.Errorf("err = %v", err)
	}
}

func TestV2FeaturesRefusedInV1(t *testing.T) {
	for name, text := range map[string]string{
		"level 3":    "version: v1\nname: x\ntasks: t.md\nunit:\n  noun: step\n  heading: \"### {number}. {title}\"\n",
		"no number":  "version: v1\nname: x\ntasks: t.md\nunit:\n  noun: step\n  heading: \"## {title}\"\n",
		"tasks list": "version: v1\nname: x\ntasks: [a.md, b.md]\nunit:\n  noun: step\n  heading: \"## {number}. {title}\"\n",
		"tasks glob": "version: v1\nname: x\ntasks:\n  glob: \"*.md\"\nunit:\n  noun: step\n  heading: \"## {number}. {title}\"\n",
		"item":       "version: v1\nname: x\ntasks: t.md\nunit:\n  noun: step\n  item: \"{number}. {title}\"\n",
		"section":    "version: v1\nname: x\ntasks: t.md\nunit:\n  noun: step\n  section: \"## Tasks\"\n",
	} {
		if _, err := DecodeProvider(strings.NewReader(text)); err == nil || !strings.Contains(err.Error(), "needs version: v2") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestV2Refusals(t *testing.T) {
	head := "version: v2\nname: x\n"
	for name, c := range map[string]struct{ body, want string }{
		"seven hashes":         {"tasks: t.md\nunit:\n  noun: s\n  heading: \"####### {number}. {title}\"\n", "one to six"},
		"no placeholder":       {"tasks: t.md\nunit:\n  noun: s\n  heading: \"## Tasks\"\n", "must end with"},
		"zeros without number": {"tasks: t.md\nunit:\n  noun: s\n  heading: \"## {title}\"\n  leading_zeros: accept\n", "goes only with"},
		"two shapes":           {"tasks: t.md\nunit:\n  noun: s\n  heading: \"## {title}\"\n  item: \"{title}\"\n", "exactly one of heading, item and section"},
		"empty list":           {"tasks: []\nunit:\n  noun: s\n  heading: \"## {title}\"\n", "the list is empty"},
		"repeated path":        {"tasks: [a.md, a.md]\nunit:\n  noun: s\n  heading: \"## {title}\"\n", "listed twice"},
		"bad glob":             {"tasks:\n  glob: \"[a\"\nunit:\n  noun: s\n  heading: \"## {title}\"\n", "not a valid pattern"},
		"glob leaves":          {"tasks:\n  glob: \"../*.md\"\nunit:\n  noun: s\n  heading: \"## {title}\"\n", `".." element`},
		"section template":     {"tasks: t.md\nunit:\n  noun: s\n  section: \"## {title}\"\n", "literal"},
		"item heading":         {"tasks: t.md\nunit:\n  noun: s\n  item: \"## {number}\"\n", "top-level checkbox"},
		"recursive glob":       {"tasks:\n  glob: \"**/*.story.md\"\nunit:\n  noun: s\n  section: \"## Tasks\"\n", "** is not supported"},
		"recursive element":    {"tasks:\n  glob: \"stories/**.md\"\nunit:\n  noun: s\n  section: \"## Tasks\"\n", "** is not supported"},
	} {
		if _, err := DecodeProvider(strings.NewReader(head + c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestNaturalOrder(t *testing.T) {
	got := []string{"1.10.story.md", "2.1.story.md", "1.2.story.md", "1.9.story.md", "1.02.story.md"}
	sortNatural(got)
	if s := strings.Join(got, " "); s != "1.02.story.md 1.2.story.md 1.9.story.md 1.10.story.md 2.1.story.md" {
		t.Errorf("order = %s", s)
	}
}

// A second section in one file is refused however it is spaced: the
// template matches any run of spaces, the check the line as written.
func TestBMADSectionTwiceInOneFile(t *testing.T) {
	p := example(t, "bmad-story")
	for name, second := range map[string]string{
		"same":        "## Tasks / Subtasks",
		"two spaces":  "## Tasks  / Subtasks",
		"a tab":       "##\tTasks / Subtasks",
		"spaces both": "##  Tasks  /  Subtasks",
	} {
		t.Run(name, func(t *testing.T) {
			fixture(t, "bmad")
			write(t, "docs/stories/1.2.story.md", "# Story 1.2: Sign out\n\n## Tasks / Subtasks\n\n- [ ] Implement API\n\n"+second+"\n\n- [ ] Add tests\n")
			_, err := p.Read("docs/stories")
			if err == nil || !strings.Contains(err.Error(), `docs/stories/1.2.story.md:7: the section "## Tasks / Subtasks" is already on line 3`) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// A directory the pattern has to read and cannot fails the plan instead
// of leaving its files out.
func TestGlobFailsOnAnUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	p := provider(t, "version: v2\nname: parts\ntasks:\n  glob: \"*/tasks.md\"\nunit:\n  noun: part\n  section: \"## Tasks\"\n")
	t.Chdir(t.TempDir())
	write(t, "s/a/tasks.md", "## Tasks\n- [ ] a\n")
	write(t, "s/b/tasks.md", "## Tasks\n- [ ] b\n")
	write(t, "s/notes.md", "not a directory\n")
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Units) != 2 {
		t.Fatalf("units = %+v", summarize(s.Units))
	}
	if err := os.Chmod("s/b", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod("s/b", 0o755) })
	if _, err := p.Read("s"); err == nil || !strings.Contains(err.Error(), "s/b: permission denied") {
		t.Errorf("err = %v", err)
	}
}

// A directory reached through a link is entered by the pattern, and the
// file below it refused as a tasks file reached through a link.
func TestGlobThroughALink(t *testing.T) {
	p := provider(t, "version: v2\nname: parts\ntasks:\n  glob: \"*/tasks.md\"\nunit:\n  noun: part\n  section: \"## Tasks\"\n")
	t.Chdir(t.TempDir())
	write(t, "s/a/tasks.md", "## Tasks\n- [ ] a\n")
	write(t, "elsewhere/tasks.md", "## Tasks\n- [ ] b\n")
	link(t, "../elsewhere", "s/b")
	if _, err := p.Read("s"); err == nil || !strings.Contains(err.Error(), "s/b is a symbolic link") {
		t.Errorf("err = %v", err)
	}
}
