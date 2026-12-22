package plan

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func provider(t *testing.T, text string) *ProviderFile {
	t.Helper()
	p, err := DecodeProvider(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func paths(s *Spec) string {
	var out []string
	for _, src := range s.Sources {
		out = append(out, src.Path)
	}
	return strings.Join(out, " ")
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

const stepTasks = "## Step 1: One\n\n- [ ] a\n"

// first_of takes the first path that is a regular file: a directory, a
// symbolic link and an absent path are passed over.
func TestFirstOfTakesTheFirstRegularFile(t *testing.T) {
	p := provider(t, stepsProvider+"files:\n  - first_of: [a.md, b.md, c.md, d.md]\n    note: the rules\n")
	for _, first := range []string{"a directory", "a symbolic link", "absent"} {
		t.Run(first, func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, "s/tasks.md", stepTasks)
			write(t, "s/c.md", "c\n")
			write(t, "s/d.md", "d\n")
			switch first {
			case "a directory":
				write(t, "s/a.md/x", "x\n")
			case "a symbolic link":
				link(t, "d.md", "s/a.md")
				link(t, "nowhere", "s/b.md")
			}
			s, err := p.Read("s")
			if err != nil {
				t.Fatal(err)
			}
			if got := paths(s); got != "s/tasks.md s/c.md" {
				t.Errorf("sources = %s", got)
			}
		})
	}
	t.Run("none", func(t *testing.T) {
		t.Chdir(t.TempDir())
		write(t, "s/tasks.md", stepTasks)
		s, err := p.Read("s")
		if err != nil || paths(s) != "s/tasks.md" {
			t.Errorf("sources = %v, %v", s, err)
		}
	})
}

// Below "under" only regular files are named, sorted by path; a link to a
// file is not, and a directory is not entered through a link.
func TestUnderDoesNotFollowLinks(t *testing.T) {
	p := provider(t, stepsProvider+"files:\n  - under: docs\n    note: a document\n")
	t.Chdir(t.TempDir())
	write(t, "s/tasks.md", stepTasks)
	write(t, "s/docs/b.md", "b\n")
	write(t, "s/docs/a/deep.md", "deep\n")
	write(t, "elsewhere/x.md", "x\n")
	link(t, "b.md", "s/docs/c.md")
	link(t, "../../elsewhere", "s/docs/linked")
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "s/tasks.md s/docs/a/deep.md s/docs/b.md" {
		t.Errorf("sources = %s", got)
	}
	// "under" that is itself a link has no files.
	os.RemoveAll("s/docs")
	link(t, "../elsewhere", "s/docs")
	if s, err = p.Read("s"); err != nil || paths(s) != "s/tasks.md" {
		t.Errorf("sources = %s, %v", paths(s), err)
	}
}

// A tasks file with another name, below a directory of the specification,
// is planned, and the generated check passes once its boxes are ticked.
func TestNestedTasksFile(t *testing.T) {
	p := provider(t, strings.Replace(stepsProvider, "tasks: tasks.md", "tasks: work/todo.md", 1))
	t.Chdir(t.TempDir())
	write(t, "s/work/todo.md", stepTasks)
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if s.Tasks[0].Path != "s/work/todo.md" || paths(s) != "s/work/todo.md" || s.Name != "s" || s.UnitNoun != "step" {
		t.Fatalf("spec = %+v", s)
	}
	prof, err := ParseProfile("p.yaml", []byte("version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  writes: [\"src/**\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(s, prof, "plans/s")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out.Workflow), "s/work/todo.md") {
		t.Errorf("the workflow does not name the tasks file:\n%s", out.Workflow)
	}
	check := TickedCommand(s.Tasks[0].Path, s.Units[0])
	if exec.Command("/bin/sh", "-c", check).Run() == nil {
		t.Error("the check passes with an open box")
	}
	write(t, "s/work/todo.md", strings.Replace(stepTasks, "[ ]", "[x]", 1))
	if out, err := exec.Command("/bin/sh", "-c", check).CombinedOutput(); err != nil {
		t.Errorf("the check fails with every box ticked: %v\n%s", err, out)
	}
}

// No element of the tasks path below the specification directory is a
// symbolic link, even one that stays inside the project.
func TestTasksPathWithoutLinks(t *testing.T) {
	p := provider(t, strings.Replace(stepsProvider, "tasks: tasks.md", "tasks: work/tasks.md", 1))
	t.Chdir(t.TempDir())
	write(t, "real/tasks.md", stepTasks)
	if err := os.Mkdir("s", 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, "../real", "s/work")
	_, err := p.Read("s")
	if err == nil || !strings.Contains(err.Error(), "s/work/tasks.md: s/work is a symbolic link") {
		t.Fatalf("err = %v", err)
	}
}

// A specification directory given through a link is planned under the path
// the link resolves to.
func TestSpecificationDirectoryThroughALink(t *testing.T) {
	p := provider(t, stepsProvider)
	t.Chdir(t.TempDir())
	write(t, "specs/one/tasks.md", stepTasks)
	link(t, "specs/one", "current")
	s, err := p.Read("current")
	if err != nil {
		t.Fatal(err)
	}
	if s.Dir != "specs/one" || s.Tasks[0].Path != "specs/one/tasks.md" || s.Name != "one" {
		t.Errorf("spec = %+v", s)
	}
}

// A file is named once: the tasks file first, with its own note, and any
// other file by the first entry that reaches it.
func TestAFileIsNamedOnce(t *testing.T) {
	p := provider(t, stepsProvider+`files:
  - path: tasks.md
    note: the tasks again
  - path: notes.md
    note: the notes
  - under: s
    root: project
    note: everything
  - first_of: [notes.md, other.md]
    note: one of two
`)
	t.Chdir(t.TempDir())
	write(t, "s/tasks.md", stepTasks)
	write(t, "s/notes.md", "n\n")
	write(t, "s/other.md", "o\n")
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "s/tasks.md s/notes.md s/other.md" {
		t.Errorf("sources = %s", got)
	}
	if s.Sources[0].Note != "the task list" || s.Sources[1].Note != "the notes" || s.Sources[2].Note != "everything" {
		t.Errorf("notes = %+v", s.Sources)
	}
}

// Two paths that resolve to one are one file: the tasks file and another
// file reached again through a linked directory are not named a second time.
func TestAFileBehindALinkedDirectoryIsNamedOnce(t *testing.T) {
	p := provider(t, stepsProvider+`files:
  - path: notes.md
    note: the notes
  - path: again/tasks.md
    note: the tasks through a link
  - first_of: [again/notes.md]
    note: the notes through a link
`)
	t.Chdir(t.TempDir())
	write(t, "s/tasks.md", stepTasks)
	write(t, "s/notes.md", "n\n")
	link(t, ".", "s/again")
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "s/tasks.md s/notes.md" {
		t.Errorf("sources = %s", got)
	}
}

// A hard link is a file of its own: files are told apart by path, so that
// the plan does not depend on which of them share an inode.
func TestHardLinksAreSeparateFiles(t *testing.T) {
	p := provider(t, stepsProvider+"files:\n  - under: docs\n    note: a document\n  - path: copy.md\n    note: a copy\n")
	t.Chdir(t.TempDir())
	write(t, "s/tasks.md", stepTasks)
	write(t, "s/docs/a.md", "a\n")
	if err := os.Link("s/docs/a.md", "s/docs/b.md"); err != nil {
		t.Skip(err)
	}
	if err := os.Link("s/tasks.md", "s/copy.md"); err != nil {
		t.Skip(err)
	}
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "s/tasks.md s/docs/a.md s/docs/b.md s/copy.md" {
		t.Errorf("sources = %s", got)
	}
}

// With the character in the last element the plan says so too when the
// profile sets writes, before the workflow's name is refused.
func TestPatternCharacterInTheDirectoryName(t *testing.T) {
	t.Chdir(t.TempDir())
	const dir = "openspec/changes/add[1]"
	write(t, dir+"/tasks.md", "## 1. A\n\n- [ ] 1.1 a\n")
	s, err := readOpenSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	prof, _ := ParseProfile("p.yaml", []byte("version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  writes: [\"src/**\"]\n"))
	if _, err := Generate(s, prof, "plans/x"); err == nil || !strings.Contains(err.Error(), "holds a pattern character") {
		t.Errorf("err = %v", err)
	}
}

// A required file must be a regular file inside the project; one reached
// through a link that leaves it is refused, an optional one is not named.
func TestFilesAreReadInsideTheProjectOnly(t *testing.T) {
	outside := t.TempDir()
	write(t, outside+"/plan.md", "plan\n")
	write(t, outside+"/tasks.md", stepTasks)
	t.Chdir(t.TempDir())
	write(t, "s/tasks.md", stepTasks)
	link(t, outside, "s/shared")

	optional := provider(t, stepsProvider+"files:\n  - path: shared/plan.md\n    note: the plan\n  - under: shared\n    note: shared\n  - first_of: [shared/plan.md]\n    note: first\n")
	s, err := optional.Read("s")
	if err != nil || paths(s) != "s/tasks.md" {
		t.Errorf("optional entries: %s, %v", paths(s), err)
	}
	required := provider(t, stepsProvider+"files:\n  - path: shared/plan.md\n    note: the plan\n    required: true\n")
	if _, err := required.Read("s"); err == nil || !strings.Contains(err.Error(), "s/shared/plan.md: ") {
		t.Errorf("required file outside: %v", err)
	}
	tasks := provider(t, strings.Replace(stepsProvider, "tasks: tasks.md", "tasks: shared/tasks.md", 1))
	if _, err := tasks.Read("s"); err == nil || !strings.Contains(err.Error(), "s/shared is a symbolic link") {
		t.Errorf("tasks file outside: %v", err)
	}
}

// The tasks path goes into writes as it is, where a pattern character
// would make it mean other files: such a plan is refused when the profile
// sets writes, for a built-in provider as for any other.
func TestPatternCharacterInTheTasksPath(t *testing.T) {
	with := "version: v1\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  writes: [\"src/**\"]\n"
	// The character is in a parent directory: the last element is the
	// workflow's name, which allows none of them whatever the profile says.
	for _, dir := range []string{"openspec/changes[1]/add", "open*/changes/add", "what?/add", `back\slash/add`} {
		t.Run(dir, func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, dir+"/tasks.md", "## 1. A\n\n- [ ] 1.1 a\n")
			s, err := readOpenSpec(dir)
			if err != nil {
				t.Fatal(err)
			}
			prof, _ := ParseProfile("p.yaml", []byte(with))
			_, err = Generate(s, prof, "plans/x")
			if err == nil || !strings.Contains(err.Error(), dir+"/tasks.md: the path of the tasks file holds a pattern character") || !strings.Contains(err.Error(), "p.yaml") {
				t.Errorf("with writes: %v", err)
			}
			prof, _ = ParseProfile("p.yaml", []byte(minimalProfile))
			if _, err := Generate(s, prof, "plans/x"); err != nil {
				t.Errorf("without writes: %v", err)
			}
		})
	}
}

// A directory on the way to a file may be a link, relative or absolute,
// that stays inside the project; the file is named by the path written.
func TestLinkedDirectoryInsideTheProject(t *testing.T) {
	p := provider(t, stepsProvider+`files:
  - path: shared/plan.md
    note: the plan
    required: true
    non_empty: true
  - first_of: [.config/rules/main.md, RULES.md]
    root: project
    note: the rules
`)
	for _, kind := range []string{"relative", "absolute"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				dir = real
			}
			t.Chdir(dir)
			write(t, "s/tasks.md", stepTasks)
			write(t, "common/plan.md", "plan\n")
			write(t, "common/rules/main.md", "rules\n")
			if kind == "relative" {
				link(t, "../common", "s/shared")
				link(t, "common", ".config")
			} else {
				link(t, filepath.Join(dir, "common"), "s/shared")
				link(t, filepath.Join(dir, "common"), ".config")
			}
			s, err := p.Read("s")
			if err != nil {
				t.Fatal(err)
			}
			if got := paths(s); got != "s/tasks.md s/shared/plan.md .config/rules/main.md" {
				t.Errorf("sources = %s", got)
			}
		})
	}
}

// The Spec Kit constitution behind an absolute link to a directory of the
// project is named, as it always was.
func TestSpecKitConstitutionBehindAnAbsoluteLink(t *testing.T) {
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	t.Chdir(dir)
	write(t, "f/tasks.md", "## Phase 1: Setup\n\n- [ ] T001 a\n")
	write(t, "f/plan.md", "plan\n")
	write(t, "shared/constitution.md", "# Constitution\n")
	if err := os.Mkdir(".specify", 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(dir, "shared"), ".specify/memory")
	s, err := readSpecKit("f")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "f/tasks.md f/plan.md .specify/memory/constitution.md" {
		t.Errorf("sources = %s", got)
	}
}

// "under" goes through no link: not in an element of its own path either,
// also when the link stays inside the project.
func TestUnderWithALinkInItsPath(t *testing.T) {
	p := provider(t, stepsProvider+"files:\n  - under: linked/contracts\n    note: a contract\n  - under: real/contracts\n    note: a contract\n")
	t.Chdir(t.TempDir())
	write(t, "s/tasks.md", stepTasks)
	write(t, "s/real/contracts/api.md", "api\n")
	write(t, "elsewhere/contracts/other.md", "other\n")
	link(t, "../elsewhere", "s/linked")
	s, err := p.Read("s")
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(s); got != "s/tasks.md s/real/contracts/api.md" {
		t.Errorf("sources = %s", got)
	}
}
