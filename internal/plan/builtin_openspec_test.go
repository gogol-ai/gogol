package plan

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// change writes a change directory "c" with the given tasks.md under a new
// directory and makes that directory the current one.
func change(t *testing.T, tasks string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("c", 0o755); err != nil {
		t.Fatal(err)
	}
	if tasks != "" {
		if err := os.WriteFile("c/tasks.md", []byte(tasks), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenSpecReadChange(t *testing.T) {
	t.Chdir("testdata/openspec")
	s, err := readOpenSpec("add-greeting")
	if err != nil {
		t.Fatal(err)
	}
	if s.Provider != "openspec" || s.Name != "add-greeting" || s.Dir != "add-greeting" || s.Tasks[0].Path != "add-greeting/tasks.md" {
		t.Fatalf("spec = %+v", s)
	}
	if len(s.Units) != 3 {
		t.Fatalf("units = %d, want 3", len(s.Units))
	}
	u := s.Units[0]
	if u.Number != 1 || u.Title != "Greeting text (D1)" || len(u.Items) != 2 || len(u.Open()) != 0 {
		t.Fatalf("unit 1 = %+v", u)
	}
	if !strings.HasPrefix(u.Items[0].Text, "1.1 Add `Greeting(name string) string`") {
		t.Fatalf("item text = %q", u.Items[0].Text)
	}
	if u := s.Units[1]; len(u.Open()) != 2 || len(u.Finished()) != 1 {
		t.Fatalf("unit 2 = %+v", u)
	}
	want := []Source{
		{Path: "add-greeting/tasks.md", Note: "the task list"},
		{Path: "add-greeting/proposal.md", Note: "why the change is made and what it changes"},
		{Path: "add-greeting/design.md", Note: "the decisions the implementation must follow"},
		{Path: "add-greeting/specs/greeting/spec.md", Note: "requirements and scenarios the result must satisfy"},
	}
	if len(s.Sources) != len(want) {
		t.Fatalf("sources = %+v", s.Sources)
	}
	for i := range want {
		if s.Sources[i] != want[i] {
			t.Fatalf("source %d = %+v, want %+v", i, s.Sources[i], want[i])
		}
	}

	// A change without proposal, design and specs names only its tasks.
	s, err = readOpenSpec("bare")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Sources) != 1 || len(s.Units) != 1 {
		t.Fatalf("bare: sources %+v, units %d", s.Sources, len(s.Units))
	}
}

func TestOpenSpecCheckboxMarkers(t *testing.T) {
	change(t, `# Tasks

Some text.

## 1. Markers

- [ ] 1.1 open
- [x] 1.2 done
- [ X ] 1.3 done, spaced
- [ x] 1.4 done, leading space
- [~] 1.5 not done
- [-] 1.6 not done
- [] 1.7 not done
* [ ] 1.8 a star bullet
  - [ ] 1.9 nested
    more of 1.9
- a plain bullet

`+"```"+`
- [ ] 9.9 inside a fence
## 7. Not a group
`+"```"+`

## 2. Empty

Nothing tracked here.

### A subsection keeps the group

- [ ] 2.1 still group 2

## Workflow follow-up

- Archive the change.
`)
	s, err := readOpenSpec("c")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Units) != 2 {
		t.Fatalf("units = %+v", s.Units)
	}
	var done []string
	for _, it := range s.Units[0].Items {
		if it.Done {
			done = append(done, it.Text[:3])
		}
	}
	if got := strings.Join(done, ","); got != "1.2,1.3,1.4" {
		t.Fatalf("done = %s", got)
	}
	if n := len(s.Units[0].Items); n != 9 {
		t.Fatalf("items of group 1 = %d, want 9", n)
	}
	if got := s.Units[0].Items[8].Text; got != "1.9 nested\n    more of 1.9" {
		t.Fatalf("continuation = %q", got)
	}
	if len(s.Units[1].Items) != 1 || s.Units[1].Items[0].Text != "2.1 still group 2" {
		t.Fatalf("group 2 = %+v", s.Units[1])
	}
}

func TestOpenSpecRefusals(t *testing.T) {
	cases := []struct{ name, tasks, want string }{
		{"missing", "", "c/tasks.md: no such file"},
		{"checkbox before a group", "# Tasks\n\n- [ ] 0.1 early\n\n## 1. A\n\n- [ ] 1.1 a\n", "c/tasks.md:3: a checkbox outside a group"},
		{"checkbox in an unnumbered section", "## 1. A\n\n- [ ] 1.1 a\n\n## Later\n\n- [ ] x\n", "c/tasks.md:7: a checkbox outside a group"},
		{"repeated number", "## 1. A\n- [ ] 1.1 a\n## 2. B\n## 2. C\n", "c/tasks.md:4: group 2 is already defined on line 3"},
		{"no group", "# Tasks\n\njust text\n", "c/tasks.md: no group"},
		{"leading zero", "## 01. A\n\n- [ ] 1.1 a\n", `c/tasks.md:1: group number "01": write it without leading zeros (1)`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			change(t, c.tasks)
			_, err := readOpenSpec("c")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// A group's dependency line: what is declared, and that a group declaring
// nothing differs from one that declares to depend on nothing.
func TestOpenSpecDependsOn(t *testing.T) {
	t.Chdir("testdata/openspec")
	s, err := readOpenSpec("add-report")
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		number int
		deps   []int
		items  int
	}{
		{1, nil, 2},
		{2, []int{}, 1},
		{3, []int{1, 2}, 2},
		{4, []int{3}, 1}, // finished: its line is read all the same
		{5, []int{4}, 0}, // no checkbox: it is a group, and may be depended on
		{6, nil, 1},
	}
	if len(s.Units) != len(want) {
		t.Fatalf("units = %+v", s.Units)
	}
	for i, w := range want {
		u := s.Units[i]
		if u.Number != w.number || len(u.Items) != w.items {
			t.Errorf("unit %d = %+v", i, u)
		}
		if (u.DependsOn == nil) != (w.deps == nil) || !slices.Equal(u.DependsOn, w.deps) {
			t.Errorf("group %d: DependsOn = %#v, want %#v", u.Number, u.DependsOn, w.deps)
		}
	}
	if s.Units[0].DependsOn != nil || s.Units[1].DependsOn == nil {
		t.Errorf("no line must be nil and \"none\" must not be: %#v, %#v", s.Units[0].DependsOn, s.Units[1].DependsOn)
	}
	// After a checkbox the words are a continuation line, not a declaration.
	if got := s.Units[1].Items[0].Text; !strings.HasSuffix(got, "\n  Depends on: the locale being fixed to English for now") {
		t.Errorf("continuation = %q", got)
	}
}

// The same words where they declare nothing and are not meant to: outside
// a group, in fenced code, or as an indented continuation of a task.
func TestOpenSpecDependsOnElsewhere(t *testing.T) {
	change(t, `# Tasks

Depends on: 9

## 1. A

`+"```"+`
Depends on: 9
`+"```"+`

- [ ] 1.1 a
  Depends on: 9
- [ ] 1.2 b

## Notes

Depends on: 9

## 2. B

- [ ] 2.1 c
`)
	s, err := readOpenSpec("c")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range s.Units {
		if u.DependsOn != nil {
			t.Errorf("group %d: DependsOn = %#v, want nil", u.Number, u.DependsOn)
		}
	}
	items := s.Units[0].Items
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	// Indented: a continuation line, part of the task's text.
	if items[0].Text != "1.1 a\n  Depends on: 9" {
		t.Errorf("item 1.1 = %q", items[0].Text)
	}
}

// A dependency line that is not read as one is refused,
// naming the group and the line, rather than ignored.
func TestOpenSpecDependsOnMalformed(t *testing.T) {
	for name, c := range map[string]struct{ group, want string }{
		"another case":         {"Depends On: 1\n- [ ] b\n", "c/tasks.md:8: group 2: \"Depends On: 1\" looks like a dependency line"},
		"another spacing":      {"Depends  on : 1\n- [ ] b\n", "c/tasks.md:8: group 2"},
		"indented":             {"  Depends on: 1\n- [ ] b\n", "c/tasks.md:8: group 2"},
		"bold":                 {"**Depends on:** 1\n- [ ] b\n", "c/tasks.md:8: group 2"},
		"a list item":          {"- Depends on: 1\n- [ ] b\n", "c/tasks.md:8: group 2"},
		"after the checkbox":   {"- [ ] b\nDepends on: 1\n", "c/tasks.md:9: group 2: \"Depends on: 1\" looks like a dependency line and is not read as one: it stands after the group's first checkbox"},
		"after a blank line":   {"- [ ] b\n\n  Depends on: 1\n", "c/tasks.md:10: group 2"},
		"a second, misspelled": {"Depends on: 1\ndepends on: none\n- [ ] b\n", "c/tasks.md:9: group 2"},
	} {
		change(t, "# Tasks\n\n## 1. A\n\n- [ ] a\n\n## 2. B\n"+c.group)
		_, err := readOpenSpec("c")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestOpenSpecDependsOnForms(t *testing.T) {
	change(t, "## 1. A\n- [ ] a\n## 2. B\n- [ ] b\n## 3. C\nDepends on:2,1 \r\n- [ ] c\n## 4. D\n### Sub\n\nDepends on:\tnone\n- [ ] d\n")
	s, err := readOpenSpec("c")
	if err != nil {
		t.Fatal(err)
	}
	// The order written is kept, and a line under a subsection of the group
	// still stands before its first checkbox.
	if got := s.Units[2].DependsOn; !slices.Equal(got, []int{2, 1}) {
		t.Errorf("group 3: %#v", got)
	}
	if got := s.Units[3].DependsOn; got == nil || len(got) != 0 {
		t.Errorf("group 4: %#v", got)
	}
}

func TestOpenSpecDependsOnRefusals(t *testing.T) {
	const head = "## 1. A\n\n- [ ] 1.1 a\n\n## 2. B\n\n" // the line under test is line 7
	const tail = "\n- [ ] 2.1 b\n\n## 3. C\n\n- [ ] 3.1 c\n"
	cases := []struct{ name, line, want string }{
		{"words", "Depends on: the parser", `c/tasks.md:7: "the parser" is not a group number: write "Depends on: none" or group numbers`},
		{"empty", "Depends on:", `c/tasks.md:7: "" is not a group number`},
		{"none with a number", "Depends on: none, 1", `c/tasks.md:7: "none" is not a group number`},
		{"capital none", "Depends on: None", `c/tasks.md:7: "None" is not a group number`},
		{"leading zero", "Depends on: 01", `c/tasks.md:7: "01" is not a group number`},
		{"trailing comma", "Depends on: 1,", `c/tasks.md:7: "" is not a group number`},
		{"spaces instead of commas", "Depends on: 1 2", `c/tasks.md:7: "1 2" is not a group number`},
		{"twice", "Depends on: 1, 1", "c/tasks.md:7: group 1 is named twice"},
		{"itself", "Depends on: 2", "c/tasks.md:7: group 2 cannot depend on itself"},
		{"no such group", "Depends on: 7", "c/tasks.md:7: there is no group 7"},
		{"a later group", "Depends on: 3", "c/tasks.md:7: group 3 comes after group 2 (line 10): a group can depend only on groups before it"},
		{"a second line", "Depends on: 1\nDepends on: none", "c/tasks.md:8: group 2 already says what it depends on, on line 7"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			change(t, head+c.line+tail)
			_, err := readOpenSpec("c")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}

	// The line of a finished group, and of one without checkboxes, is
	// checked like any other.
	for name, text := range map[string]string{
		"finished":    "## 1. A\n\nDepends on: 9\n\n- [x] 1.1 a\n\n## 2. B\n\n- [ ] 2.1 b\n",
		"no checkbox": "## 1. A\n\nDepends on: 9\n\n## 2. B\n\n- [ ] 2.1 b\n",
	} {
		t.Run(name, func(t *testing.T) {
			change(t, text)
			_, err := readOpenSpec("c")
			if err == nil || !strings.Contains(err.Error(), "c/tasks.md:3: there is no group 9") {
				t.Fatalf("err = %v", err)
			}
		})
	}

	// "Earlier" is the file's order, not the numbers'.
	change(t, "## 10. A\n- [ ] a\n## 5. B\nDepends on: 10\n- [ ] b\n")
	if s, err := readOpenSpec("c"); err != nil || !slices.Equal(s.Units[1].DependsOn, []int{10}) {
		t.Fatalf("a smaller number after a larger one: %v", err)
	}
	change(t, "## 10. A\nDepends on: 5\n- [ ] a\n## 5. B\n- [ ] b\n")
	if _, err := readOpenSpec("c"); err == nil || !strings.Contains(err.Error(), "c/tasks.md:2: group 5 comes after group 10 (line 4)") {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenSpecChangeMustBeInside(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "tasks.md"), []byte("## 1. A\n- [ ] 1.1 a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	change(t, "## 1. A\n- [ ] 1.1 a\n")
	for _, dir := range []string{outside, ".", "..", "nope"} {
		if _, err := readOpenSpec(dir); err == nil {
			t.Fatalf("readOpenSpec(%q) succeeded", dir)
		}
	}
	// An absolute path of a directory inside is as good as a relative one.
	abs, _ := filepath.Abs("c")
	s, err := readOpenSpec(abs)
	if err != nil || s.Dir != "c" {
		t.Fatalf("readOpenSpec(abs) = %+v, %v", s, err)
	}
}

// The reader and the generated tasks-ticked check read tasks.md by the same
// rules: for every group of every file here, the check passes exactly when
// the reader finds the group with every checkbox done.
func TestOpenSpecReaderAndCheckAgree(t *testing.T) {
	report, err := os.ReadFile("testdata/openspec/add-report/tasks.md")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"add-report":   string(report),
		"depends":      "## 1. A\n\nDepends on: none\n\n- [x] 1.1 a\n\n## 2. B\n\nDepends on: 1\n\n- [x] 2.1 b\n  Depends on: 1\n- [ ] 2.2 c\n\n## 3. C\nDepends on: 1, 2\n- [x] 3.1 d\n  Depends on: 1\n",
		"plain":        "# Tasks\n\n## 1. A\n\n- [x] 1.1 a\n- [ ] 1.2 b\n\n## 2. B\n\n- [x] 2.1 c\n- [ X ] 2.2 d\n",
		"markers":      "## 1. A\n\n- [~] 1.1 a\n\n## 2. B\n\n- [] 2.1 b\n\n## 3. C\n\n* [x] 3.1 c\n  - [x] nested\n",
		"sections":     "## 1. A\n\n- [x] 1.1 a\n\n### Sub\n\n- [x] 1.2 b\n\n## Notes\n\ntext\n\n## 2. B\n\n- [x] 2.1 c\n\n# Top\n\ntext\n",
		"fences":       "## 1. A\n\n- [x] 1.1 a\n\n```\n- [ ] 1.2 example\n## 2. no\n```\n\n## 3. C\n\n  ```sh\n  - [x] 3.0 example\n  ```\n- [ ] 3.1 c\n",
		"numbers":      "## 1. A\n\n- [x] 1.1 a\n\n## 10. J\n\n- [ ] 10.1 b\n\n## 11. K\n\n- [x] 11.1 c\n",
		"no title":     "## 1.\n\n- [x] 1.1 a\n\n## 2.  \n\n- [ ] 2.1 b\n",
		"tabs":         "##\t1.\tA\n\n-\t[x]\t1.1 a\n\t- [ x ] 1.2 b\n",
		"not headings": "## 1. A\n\n- [x] 1.1 a\n\n##3. C\n\n- [ ] still group 1\n\n## 2.B\n\ntext, and group 1 has ended\n",
		"crlf":         "## 1.\r\n\r\n- [x] 1.1 a\r\n\r\n## 2. B\r\n\r\n- [ ] 2.1 b\r\n\r\n```\r\n- [ ] x\r\n```\r\n## 3. C  \r\n- [x] 3.1 c \r\n",
		"nbsp":         "## 1. A\n\n- [x\u00a0] 1.1 a\n\n## 2. B\n\n- [\u00a0x] 2.1 b\n\n## 3. C\n\n- [x] 3.1\u00a0c\u00a0\n",
		"bracketed":    "## 1. A\n\n- [x] 1.1 a\n- [P] not a box\n- [1] nor this\n\n## 2. B\n\n- [-] 2.1 open\n- [x] 2.2 b\n",
		"empty heads":  "## 1. A\n\n- [x] 1.1 a\n\n## \n\n- [P] a note outside any group\n\n## 2. B\n\n- [x] 2.1 b\n\n##\n\ntext\n\n## 3. C\n\n- [x] 3.1 c\n\n#\n",
		"odd marks":    "## 1. A\n\n- [x] 1.1 a\n- [w] 1.2 b\n\n## 2. B\n\n- [TODO] 2.1 c\n\n## 3. C\n\n- [x] 3.1 d\n- [see](x) a link\n- [x]no space\n",
		"spacing":      "## 1. A\n\n- [x] 1.1 a  \n  continued  \n- [x]   1.2 b\t\n",
		"continuation": "## 1. A\n\n- [x] 1.1 a\n  more\n  - [x] 1.1.1 nested\n    [ ] not a box\n",
	}
	for name, text := range files {
		t.Run(name, func(t *testing.T) {
			change(t, text)
			s, err := readOpenSpec("c")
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
					t.Errorf("group %d: the reader says done = %v (%d items), the check says %v", u.Number, want, len(u.Items), got)
				}
			}
		})
	}
}

// awk reads an operand with = as an assignment: a change directory named
// like one is still read as a file.
func TestOpenSpecCheckWithAnAssignmentLikePath(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, dir := range []string{"a=b", "-v"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tasks.md"), []byte("## 1. A\n\n- [x] 1.1 a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := readOpenSpec(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.Command("/bin/sh", "-c", TickedCommand(s.Tasks[0].Path, s.Units[0])).Run(); err != nil {
			t.Errorf("%s: the check fails for a finished group: %v", dir, err)
		}
	}
}

// Inside a group a box of any content is a task, so no marker makes work
// vanish; and the text of a task is kept as written.
func TestOpenSpecMarkersAndSpacing(t *testing.T) {
	change(t, "## 1. A\n\n- [x] 1.1 done\n- [w] 1.2 in progress  \n  a second line  \n- [TODO] 1.3 later\n- [see](x) a link\n\n## \n\n- [P] a note\n")
	s, err := readOpenSpec("c")
	if err != nil {
		t.Fatal(err)
	}
	u := s.Units[0]
	var open []string
	for _, it := range u.Open() {
		open = append(open, it.Text)
	}
	want := []string{"1.2 in progress  \n  a second line  ", "1.3 later"}
	if len(u.Items) != 3 || !reflect.DeepEqual(open, want) {
		t.Errorf("items = %+v\nopen = %q\nwant   %q", u.Items, open, want)
	}
	// Outside a group a real checkbox is still refused.
	change(t, "## 1. A\n\n- [x] 1.1 a\n\n##\n\n- [ ] stray\n")
	if _, err := readOpenSpec("c"); err == nil || !strings.Contains(err.Error(), "c/tasks.md:7: a checkbox outside a group") {
		t.Errorf("a checkbox after an empty heading: %v", err)
	}
}

// tasks.md is read as a regular file: a link in its place is refused, so
// what is planned is what a prompt names.
func TestOpenSpecTasksFileIsNotALink(t *testing.T) {
	change(t, "## 1. A\n\n- [ ] 1.1 a\n")
	if err := os.Rename("c/tasks.md", "real.md"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../real.md", "c/tasks.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := readOpenSpec("c"); err == nil || !strings.Contains(err.Error(), "c/tasks.md: not a regular file (a symbolic link is not followed)") {
		t.Errorf("error = %v", err)
	}
}
