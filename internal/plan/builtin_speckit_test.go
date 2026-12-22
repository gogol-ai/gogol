package plan

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// feature makes a feature directory "f" in a new current directory, with
// the given tasks.md and the two files Spec Kit requires.
func feature(t *testing.T, tasks string) {
	t.Helper()
	t.Chdir(t.TempDir())
	write(t, "f/tasks.md", tasks)
	write(t, "f/spec.md", "spec\n")
	write(t, "f/plan.md", "plan\n")
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSpecKitReadFeature(t *testing.T) {
	t.Chdir("testdata/speckit")
	s, err := readSpecKit("001-search")
	if err != nil {
		t.Fatal(err)
	}
	if s.Provider != "speckit" || s.Name != "001-search" || s.Dir != "001-search" || s.UnitNoun != "phase" || s.Tasks[0].Path != "001-search/tasks.md" {
		t.Errorf("spec = %+v", s)
	}
	type unit struct {
		n       int
		title   string
		heading string
		open    []string
		done    []string
	}
	want := []unit{
		{1, "Setup (Shared Infrastructure)", "## Phase 1: Setup (Shared Infrastructure)", nil,
			[]string{"T001 Create the package layout in `search/`", "T002 [P] Configure the linter"}},
		{2, "Foundational (Blocking Prerequisites)", "## Phase 2: Foundational (Blocking Prerequisites)",
			[]string{"T003 Add the index type in `search/index.go`"}, []string{"T004 [P] Add the tokenizer in `search/token.go`"}},
		{3, "User Story 1 - Search by word (Priority: P1) 🎯 MVP", "## Phase 3: User Story 1 - Search by word (Priority: P1) 🎯 MVP",
			[]string{
				"T005 [P] [US1] Contract test for the query in `search/query_test.go`",
				"T006 [US1] Implement `Query` in `search/query.go` (depends on T003)\n  with the ranking the plan describes",
				"T007 [US1] Wire the command in `cmd/search/main.go`",
			}, nil},
		{4, "Polish & Cross-Cutting Concerns", "## Phase 4: Polish & Cross-Cutting Concerns", []string{"T008 [P] Documentation updates in `docs/`"}, nil},
	}
	texts := func(items []Item) []string {
		var out []string
		for _, it := range items {
			out = append(out, it.Text)
		}
		return out
	}
	if len(s.Units) != len(want) {
		t.Fatalf("%d units, want %d: %+v", len(s.Units), len(want), s.Units)
	}
	for i, w := range want {
		u := s.Units[i]
		if u.Number != w.n || u.Title != w.title || u.Heading != w.heading || !reflect.DeepEqual(texts(u.Open()), w.open) || !reflect.DeepEqual(texts(u.Finished()), w.done) {
			t.Errorf("unit %d = %+v\nwant %+v", i, u, w)
		}
	}
	var paths []string
	for _, src := range s.Sources {
		if src.Note == "" {
			t.Errorf("%s has no note", src.Path)
		}
		paths = append(paths, src.Path)
	}
	wantPaths := []string{"001-search/tasks.md", "001-search/spec.md", "001-search/plan.md", "001-search/research.md", "001-search/contracts/query.yaml"}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Errorf("sources = %v\nwant      %v (no checklist, no missing file)", paths, wantPaths)
	}
}

// The constitution is the project's, not the feature's: it is named when
// it is under the directory the plan is made in.
func TestSpecKitConstitution(t *testing.T) {
	feature(t, "## Phase 1: Setup\n\n- [ ] T001 a\n")
	last := func() Source {
		s, err := readSpecKit("f")
		if err != nil {
			t.Fatal(err)
		}
		return s.Sources[len(s.Sources)-1]
	}
	if got := last(); got.Path != "f/plan.md" {
		t.Errorf("without a constitution the last source is %s", got.Path)
	}
	write(t, "memory/constitution.md", "# Constitution\n")
	if got := last(); got.Path != "memory/constitution.md" || !strings.Contains(got.Note, "principles") {
		t.Errorf("the constitution is not the last source: %+v", got)
	}
	write(t, ".specify/memory/constitution.md", "# Constitution\n")
	if got := last(); got.Path != ".specify/memory/constitution.md" {
		t.Errorf("the installed constitution does not come first: %+v", got)
	}
	// spec.md is named when it is there, and is not required.
	os.Remove("f/spec.md")
	s, err := readSpecKit("f")
	if err != nil {
		t.Fatalf("without spec.md: %v", err)
	}
	for _, src := range s.Sources {
		if src.Path == "f/spec.md" {
			t.Errorf("a missing spec.md is named")
		}
	}
}

func TestSpecKitRefusals(t *testing.T) {
	const ok = "## Phase 1: Setup\n\n- [ ] T001 a\n"
	cases := []struct {
		name  string
		setup func(t *testing.T)
		want  string
	}{
		{"no tasks.md", func(t *testing.T) { feature(t, ok); os.Remove("f/tasks.md") }, "f/tasks.md: no such file: the speckit provider reads the tasks of a specification from it"},
		{"no plan.md", func(t *testing.T) { feature(t, ok); os.Remove("f/plan.md") }, "f/plan.md: no such file"},
		{"empty plan.md", func(t *testing.T) { feature(t, ok); write(t, "f/plan.md", " \n\n") }, "f/plan.md: the file is empty"},
		// A required file that is a link would be read and never named in a prompt.
		{"plan.md is a link", func(t *testing.T) {
			feature(t, ok)
			write(t, "real-plan.md", "a plan\n")
			os.Remove("f/plan.md")
			if err := os.Symlink("../real-plan.md", "f/plan.md"); err != nil {
				t.Fatal(err)
			}
		}, "f/plan.md: not a regular file (a symbolic link is not followed)"},
		{"tasks.md is a link", func(t *testing.T) {
			feature(t, ok)
			os.Rename("f/tasks.md", "real-tasks.md")
			if err := os.Symlink("../real-tasks.md", "f/tasks.md"); err != nil {
				t.Fatal(err)
			}
		}, "f/tasks.md: not a regular file (a symbolic link is not followed)"},
		{"a checkbox before the phases", func(t *testing.T) { feature(t, "# Tasks\n\n- [ ] T000 stray\n\n"+ok) },
			`f/tasks.md:3: a checkbox outside a phase (a heading like "## Phase 1: Title"): it would belong to no task`},
		{"an unfilled template", func(t *testing.T) {
			feature(t, ok+"\n## Phase N: Polish & Cross-Cutting Concerns\n\n- [ ] TXXX [P] Documentation updates\n")
		},
			"f/tasks.md:7: a checkbox outside a phase"},
		{"a phase twice", func(t *testing.T) { feature(t, ok+"\n## Phase 01: Again\n\n- [ ] T002 b\n") }, "f/tasks.md:5: phase 1 is already defined on line 1"},
		{"no phase", func(t *testing.T) { feature(t, "# Tasks\n\n## Notes\n\ntext\n") }, `f/tasks.md: no phase (a heading like "## Phase 1: Title") found`},
		{"outside the current directory", func(t *testing.T) {
			feature(t, ok)
			if err := os.Mkdir("sub", 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir("sub")
		}, "the specification directory must be inside the current directory"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.setup(t)
			dir := "f"
			if c.name == "outside the current directory" {
				dir = "../f"
			}
			_, err := readSpecKit(dir)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v\nwant it to contain %q", err, c.want)
			}
		})
	}
}

// The reader and the generated tasks-ticked check read tasks.md by the same
// rules: for every phase of every file here, the check passes exactly when
// the reader finds the phase with every checkbox done.
func TestSpecKitReaderAndCheckAgree(t *testing.T) {
	fixture, err := os.ReadFile("testdata/speckit/001-search/tasks.md")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"fixture":      string(fixture),
		"fixture done": strings.ReplaceAll(string(fixture), "- [ ] T00", "- [X] T00"),
		"marks":        "## Phase 1: A\n\n- [X] T001 a\n- [x] T002 b\n\n## Phase 2: B\n\n- [ X ] T003 c\n- [~] T004 d\n",
		"crlf":         "## Phase 1: A\r\n\r\n- [X] T001 a\r\n\r\n## Phase 2: B  \r\n\r\n- [ ] T002 b\r\n",
		"trailing":     "## Phase 1: A \t \n\n- [X] T001 a  \n\n## Phase 2:\n\n- [X] T002 b\n\n## Phase 3:  \n\n- [ ] T003 c\n",
		"subheadings":  "## Phase 1: A\n\n### Tests\n\n- [X] T001 a\n\n### Implementation\n\n- [X] T002 b\n\n## Notes\n\ntext\n",
		"not phases":   "## Phase 1: A\n\n- [X] T001 a\n\n## Phase two: B\n\ntext\n\n## Phase 3 C\n\ntext\n",
		"markers":      "## Phase 1: A\n\n- [X] T001 a\n- [w] T002 b\n\n## Phase 2: B\n\n- [X] T003 c\n\n## \n\n- [P] tasks = different files\n",
		"quoted":       "## Phase 1: A\n\n- [X] T001 a\n\n```\n## Phase 1: A\n- [ ] T001 a\n```\n\n## Phase 2: It's \"a=b\" \\n é\n\n- [X] T002 b\n",
	}
	for name, text := range files {
		t.Run(name, func(t *testing.T) {
			feature(t, text)
			s, err := readSpecKit("f")
			if err != nil {
				t.Fatal(err)
			}
			for _, u := range s.Units {
				if len(u.Items) == 0 {
					continue // no task is generated for it
				}
				want := len(u.Open()) == 0
				got := exec.Command("/bin/sh", "-c", TickedCommand(s.Tasks[0].Path, u)).Run() == nil
				if got != want {
					t.Errorf("phase %d: the reader says done = %v (%d items), the check says %v", u.Number, want, len(u.Items), got)
				}
			}
		})
	}
}

// The plan of the fixture: the workflow and every prompt, byte for byte.
func TestSpecKitGenerateGolden(t *testing.T) {
	t.Chdir("testdata/speckit")
	s, err := readSpecKit("001-search")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseProfile("profile.yaml", []byte("version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read, Edit]\n  writes: [\"search/**\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(s, p, "plans/001-search")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(out.Tasks, " "), "group-2 group-3 group-4"; got != want {
		t.Errorf("tasks = %s, want %s (phase 1 is finished)", got, want)
	}
	var b strings.Builder
	b.WriteString("=== workflow.yaml\n")
	b.Write(out.Workflow)
	for _, f := range out.Prompts {
		b.WriteString("=== " + f.Name + "\n")
		b.Write(f.Data)
	}
	const file = "001-search.golden"
	if *update {
		if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("the plan differs from %s; run the test with -update and read the diff\n%s", file, b.String())
	}
}

// The same feature planned under assumption approval: every prompt asks
// for the assumptions.
func TestSpecKitGenerateAssumptionsGolden(t *testing.T) {
	t.Chdir("testdata/speckit")
	s, err := readSpecKit("001-search")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseProfile("profile.yaml", []byte("version: v1\nexecution:\n  assumption_approval: task\ntask:\n  runner: claude\n  allowed_tools: [Read, Edit]\n  writes: [\"search/**\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(s, p, "plans/001-search")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("=== workflow.yaml\n")
	b.Write(out.Workflow)
	for _, f := range out.Prompts {
		if !strings.Contains(string(f.Data), "\n## Assumptions\n") {
			t.Errorf("%s does not ask for assumptions", f.Name)
		}
		b.WriteString("=== " + f.Name + "\n")
		b.Write(f.Data)
	}
	const file = "001-search-assumptions.golden"
	if *update {
		if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("the plan differs from %s; run the test with -update and read the diff\n%s", file, b.String())
	}
}

const storiesTasks = `# Tasks: Stories

## Phase 1: Setup

- [ ] T001 Create the layout

## Phase 2: Foundational

**Purpose**: what every story needs

- [ ] T002 Add the index

## Phase 3: User Story 1

Depends on: 2

- [ ] T003 [US1] Search by word

## Phase 4: User Story 2

Depends on: 2

- [ ] T004 [US2] Search by phrase

## Phase 5: Polish

- [ ] T005 Update the docs
`

// A phase declares what it depends on as a group of any other format does:
// the line is read by the shared reader, and the prompt and the messages
// call the unit a phase.
func TestSpecKitPhasesDeclareDependencies(t *testing.T) {
	feature(t, storiesTasks)
	s, err := readSpecKit("f")
	if err != nil {
		t.Fatal(err)
	}
	var deps []string
	for _, u := range s.Units {
		if u.DependsOn == nil {
			deps = append(deps, "-")
		} else {
			deps = append(deps, fmt.Sprint(u.DependsOn))
		}
	}
	if got := strings.Join(deps, " "); got != "- - [2] [2] -" {
		t.Fatalf("declared = %s", got)
	}
	profile := func(text string) *Profile {
		p, err := ParseProfile("profile.yaml", []byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	const minimal = "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n"
	out, err := Generate(s, profile(minimal), "plans/f")
	if err != nil {
		t.Fatal(err)
	}
	// The two stories wait for the foundation only; the last phase, which
	// says nothing, for both of them.
	want := map[string]string{"group-2": "group-1", "group-3": "group-2", "group-4": "group-2", "group-5": "group-3,group-4"}
	for id, w := range want {
		if got := strings.Join(out.DependsOn[id], ","); got != w {
			t.Errorf("%s waits for %q, want %q", id, got, w)
		}
	}
	if len(out.DependsOn["group-1"]) != 0 || !out.Independent {
		t.Errorf("group-1 waits for %v; independent = %v", out.DependsOn["group-1"], out.Independent)
	}
	const builds = "\n## Builds on\n\n- Phase 2: Foundational\n\nUse the results of these phases.\n\n## Your tasks\n"
	for _, f := range out.Prompts {
		if has := strings.Contains(string(f.Data), builds); has != (f.Name == PromptName(3) || f.Name == PromptName(4)) {
			t.Errorf("%s: Builds on section = %v\n%s", f.Name, has, f.Data)
		}
	}

	// The refusals speak of phases.
	_, err = Generate(s, profile("version: v1\nexecution:\n  max_parallel: 2\ntask:\n  runner: claude\n  allowed_tools: [Read]\n"), "plans/f")
	if err == nil || !strings.Contains(err.Error(), "the plan has phases that do not depend on each other (group-3 and group-4)") || !strings.Contains(err.Error(), `declare an order between the phases with "Depends on:" lines`) {
		t.Errorf("max_parallel 2: err = %v", err)
	}
	for line, want := range map[string]string{
		"Depends on: 9":     "f/tasks.md:15: there is no phase 9",
		"Depends on: 4":     "f/tasks.md:15: phase 4 comes after phase 3 (line 19): a phase can depend only on phases before it in the file",
		"Depends on: story": `f/tasks.md:15: "story" is not a phase number: write "Depends on: none" or phase numbers separated by commas`,
	} {
		feature(t, strings.Replace(storiesTasks, "Depends on: 2", line, 1))
		if _, err := readSpecKit("f"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", line, err, want)
		}
	}
}
