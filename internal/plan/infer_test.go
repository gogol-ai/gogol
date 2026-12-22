package plan

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestNamedPaths(t *testing.T) {
	for text, want := range map[string][]string{
		"1.1 Add `internal/format/amount.go` and a test":        {"internal/format/amount.go"},
		"Run `go test ./...` and `go vet ./...`":                nil,
		"Add `FormatAmount` and `Report{}`":                     {"FormatAmount"},
		"Add a target to `Makefile` and `Dockerfile`":           {"Makefile", "Dockerfile"},
		"Add a target to the Makefile, then the Dockerfile.":    {"Makefile", "Dockerfile"},
		"Keep `LICENSE`, `README`, `scripts` and `migrations/`": {"LICENSE", "README", "scripts", "migrations"},
		"Run it with `--force` or `-n`":                         nil,
		"Mention a makefile and a readme in prose":              nil,
		"Fix the parser and/or the printer":                     nil,
		"T010 [P] Create User model in src/models/user.py":      {"src/models/user.py"},
		"Document it in docs/ (see docs/format.md).":            {"docs", "docs/format.md"},
		"Keep `./internal/cli/` as it is":                       {"internal/cli"},
		"Bump `go.mod`":                                         {"go.mod"},
		"Never touch `/etc/passwd` or `../x/y.go`":              nil,
		"All `internal/*/doc.go` files":                         {"internal/*/doc.go"},
		"Update `design.md`, then\n  continue in `cmd/gogol/`":  {"design.md", "cmd/gogol"},
		"See https://example.com/a/b.html for the format":       nil,
	} {
		got := namedPaths(text)
		if want == nil && len(got) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("namedPaths(%q) = %q, want %q", text, got, want)
		}
	}
}

// lanesWith is a lanes profile that infers dependencies, with the given
// group_writes and task.writes (nil leaves task.writes out).
func lanesWith(writes []string, groups map[int][]string) string {
	var b strings.Builder
	b.WriteString("version: v1\nlanes: true\ninfer_dependencies: true\nexecution:\n  worktree: true\n  max_parallel: 2\ntask:\n  runner: claude\n  allowed_tools: [Read, Edit]\n")
	if writes != nil {
		fmt.Fprintf(&b, "  writes: [%s]\n", quoted(writes))
	}
	if len(groups) > 0 {
		b.WriteString("group_writes:\n")
		for n := 1; n <= 9; n++ {
			if g, ok := groups[n]; ok {
				fmt.Fprintf(&b, "  %d: [%s]\n", n, quoted(g))
			}
		}
	}
	return b.String()
}

func quoted(globs []string) string {
	var q []string
	for _, g := range globs {
		q = append(q, fmt.Sprintf("%q", g))
	}
	return strings.Join(q, ", ")
}

// Lanes infer independent groups from their areas.
func TestInferredGraph(t *testing.T) {
	a, b, c := todo("1.1 a"), todo("2.1 b"), todo("3.1 c")
	cases := []struct {
		name    string
		profile string
		units   []Unit
		want    string
		indep   bool
	}{
		{"areas that do not meet",
			lanesWith(nil, map[int][]string{1: {"internal/parser/**"}, 2: {"internal/format/**"}, 3: {"docs/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)},
			"group-1 group-2 group-3", true},
		{"areas that meet",
			lanesWith(nil, map[int][]string{1: {"src/**"}, 2: {"src/a/**"}, 3: {"src/a/b.go"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)},
			"group-1 group-2<-group-1 group-3<-group-2", false},
		{"one shared task.writes",
			lanesWith([]string{"**/*.go"}, nil),
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)},
			"group-1 group-2<-group-1 group-3<-group-2", false},
		{"a named path orders two groups",
			lanesWith(nil, map[int][]string{1: {"internal/format/**"}, 2: {"internal/cli/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", todo("2.1 call `internal/format/amount.go`"))},
			"group-1 group-2<-group-1", false},
		{"patterns that may meet",
			lanesWith(nil, map[int][]string{1: {"src/*/x.go"}, 2: {"src/a*/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b)},
			"group-1 group-2<-group-1", false},
		{"a literal against a pattern",
			lanesWith(nil, map[int][]string{1: {"src/*.go"}, 2: {"src/doc.md"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b)},
			"group-1 group-2", true},
		{"a group with no area is the whole tree",
			lanesWith([]string{}, map[int][]string{1: {"a/**"}, 3: {"b/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)},
			"group-1 group-2<-group-1 group-3<-group-2", false},
		{"the specification's own files do not count",
			lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"b/**"}}),
			[]Unit{unit(1, "A", todo("1.1 see `design.md`")), unit(2, "B", todo("2.1 see `openspec/changes/add-x/design.md`"))},
			"group-1 group-2", true},
		{"a declaration wins over areas that meet",
			lanesWith(nil, map[int][]string{1: {"src/**"}, 2: {"src/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b).on()},
			"group-1 group-2", true},
		{"what another dependency implies is left out",
			lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"b/**", "a/x"}, 3: {"a/**", "b/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)},
			"group-1 group-2<-group-1 group-3<-group-2", false},
		{"a declared dependency is not implied away",
			lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"b/**"}, 3: {"a/**", "b/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(1), unit(3, "C", c)},
			"group-1 group-2<-group-1 group-3<-group-2", false},
		{"through a finished group",
			lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"a/**", "b/**"}, 3: {"b/**"}}),
			[]Unit{unit(1, "A", a), unit(2, "B", done("2.1 b")), unit(3, "C", c)},
			"group-1 group-3<-group-1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Generate(spec(c.units...), profile(t, c.profile), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got := edges(t, out); got != c.want {
				t.Errorf("graph %s, want %s", got, c.want)
			}
			if out.Independent != c.indep {
				t.Errorf("independent = %v", out.Independent)
			}
		})
	}
}

// Inference is a policy of its own: lanes alone keep the file's order, and
// infer_dependencies without lanes is refused.
func TestInferenceIsOptIn(t *testing.T) {
	units := []Unit{unit(1, "A", todo("a")), unit(2, "B", todo("b"))}
	prof := strings.Replace(lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"b/**"}}), "infer_dependencies: true\n", "", 1)
	out, err := Generate(spec(units...), profile(t, prof), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := edges(t, out); got != "group-1 group-2<-group-1" {
		t.Errorf("lanes without infer_dependencies: graph %s", got)
	}
	if !strings.Contains(string(out.Workflow), "- group-1 # file order\n") {
		t.Errorf("want file order:\n%s", out.Workflow)
	}
	_, err = ParseProfile("plan.yaml", []byte(minimalProfile+"infer_dependencies: true\n"))
	if err == nil || !strings.Contains(err.Error(), "infer_dependencies") || !strings.Contains(err.Error(), "lanes: true") {
		t.Errorf("infer_dependencies without lanes: err = %v", err)
	}
	_, err = ParseProfile("plan.yaml", []byte(minimalProfile+"infer_dependencies: yes\n"))
	if err == nil || !strings.Contains(err.Error(), "infer_dependencies: expected true or false") {
		t.Errorf("infer_dependencies: yes: err = %v", err)
	}
}

// Without lanes nothing is inferred, whatever the tasks name.
func TestNothingInferredWithoutLanes(t *testing.T) {
	units := []Unit{unit(1, "A", todo("1.1 `a/x.go`")), unit(2, "B", todo("2.1 `b/y.go`")), unit(3, "C", todo("3.1 `c/z.go`"))}
	out, err := Generate(spec(units...), profile(t, minimalProfile), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := edges(t, out); got != "group-1 group-2<-group-1 group-3<-group-2" {
		t.Errorf("graph %s", got)
	}
}

// The workflow says where a dependency came from.
func TestDependencyComments(t *testing.T) {
	prof := lanesWith(nil, map[int][]string{1: {"internal/parser/**"}, 2: {"internal/format/**"}, 3: {"docs/**"}, 4: {"cmd/**"}})
	units := []Unit{
		unit(1, "A", todo("1.1 a")),
		unit(2, "B", todo("2.1 b")).on(1),
		unit(3, "C", todo("3.1 describe `internal/format/amount.go`")),
		unit(4, "D", done("4.1 d")).on(3),
		unit(5, "E", todo("5.1 e")).on(4),
	}
	prof += "  5: [\"x/**\"]\n"
	out, err := Generate(spec(units...), profile(t, prof), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := string(out.Workflow)
	for _, want := range []string{
		"depends_on:\n      - group-1 # declared\n",
		"depends_on:\n      - group-2 # inferred: group-2 writes internal/format/**, group-3 names internal/format/amount.go\n",
		"depends_on:\n      - group-3 # declared, through group-4 (done)\n",
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("workflow lacks %q:\n%s", want, wf)
		}
	}

	// Without lanes, the file's order.
	out, err = Generate(spec(unit(1, "A", todo("a")), unit(2, "B", todo("b"))), profile(t, minimalProfile), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if want := "depends_on:\n      - group-1 # file order\n"; !strings.Contains(string(out.Workflow), want) {
		t.Errorf("workflow lacks %q:\n%s", want, out.Workflow)
	}

	// A group with no area.
	out, err = Generate(spec(unit(1, "A", todo("a")), unit(2, "B", todo("b"))), profile(t, lanesWith([]string{}, map[int][]string{1: {"a/**"}})), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if want := "group-1 # inferred: group-1 writes a/**, group-2 has no area (the whole tree)\n"; !strings.Contains(string(out.Workflow), want) {
		t.Errorf("workflow lacks %q:\n%s", want, out.Workflow)
	}
}

// A dependency the areas do not show: group 2 implements a client of the
// API group 1 changes, writes only its own package and names no file of
// the API. Inferred, the two are independent, which is why inference is
// opt-in; naming the API, or a Depends on: line, orders them, and without
// infer_dependencies the file's order holds.
func TestHiddenReadAfterWrite(t *testing.T) {
	areas := map[int][]string{1: {"internal/api/**"}, 2: {"internal/client/**"}}
	api := unit(1, "API", todo("1.1 change the contract of the API"))
	for _, c := range []struct {
		name, profile string
		client        Unit
		want          string
	}{
		{"inferred, nothing named", lanesWith(nil, areas),
			unit(2, "Client", todo("2.1 implement the client")), "group-1 group-2"},
		{"inferred, the API named", lanesWith(nil, areas),
			unit(2, "Client", todo("2.1 implement the client of `internal/api/contract.go`")), "group-1 group-2<-group-1"},
		{"inferred, declared", lanesWith(nil, areas),
			unit(2, "Client", todo("2.1 implement the client")).on(1), "group-1 group-2<-group-1"},
		{"not inferred", strings.Replace(lanesWith(nil, areas), "infer_dependencies: true\n", "", 1),
			unit(2, "Client", todo("2.1 implement the client")), "group-1 group-2<-group-1"},
	} {
		out, err := Generate(spec(api, c.client), profile(t, c.profile), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if got := edges(t, out); got != c.want {
			t.Errorf("%s: graph %s, want %s", c.name, got, c.want)
		}
	}
}

// Files without an extension order the groups that name them.
func TestExtensionlessNamesOrder(t *testing.T) {
	prof := lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"b/**"}, 3: {"c/**"}})
	units := []Unit{
		unit(1, "A", todo("1.1 add a target to the Makefile")),
		unit(2, "B", todo("2.1 copy `scripts` into the image")),
		unit(3, "C", todo("3.1 call it from `Makefile` and `scripts/run`")),
	}
	out, err := Generate(spec(units...), profile(t, prof), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := edges(t, out); got != "group-1 group-2 group-3<-group-1,group-2" {
		t.Errorf("graph %s", got)
	}
	for _, want := range []string{
		"- group-1 # inferred: group-1 names Makefile, group-3 names Makefile\n",
		"- group-2 # inferred: group-2 names scripts, group-3 names scripts/run\n",
	} {
		if !strings.Contains(string(out.Workflow), want) {
			t.Errorf("workflow lacks %q:\n%s", want, out.Workflow)
		}
	}
}

// An inferred dependency on a finished group is passed on to what that
// group waits for, and the comment says through which group.
func TestInferredThroughFinishedGroup(t *testing.T) {
	prof := lanesWith(nil, map[int][]string{1: {"a/**"}, 2: {"a/**", "b/**"}, 3: {"b/**"}, 4: {"b/x"}})
	units := []Unit{
		unit(1, "A", todo("1.1 a")),
		unit(2, "B", done("2.1 b")),
		unit(3, "C", done("3.1 c")),
		unit(4, "D", todo("4.1 d")),
	}
	out, err := Generate(spec(units...), profile(t, prof), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := edges(t, out); got != "group-1 group-4<-group-1" {
		t.Errorf("graph %s", got)
	}
	if want := "- group-1 # inferred: group-3 writes b/**, group-4 writes b/x, through group-3 (done)\n"; !strings.Contains(string(out.Workflow), want) {
		t.Errorf("workflow lacks %q:\n%s", want, out.Workflow)
	}
}

// With several tasks files, none of them is part of an area: a write area
// that names one, and a task that names one, do not order two groups.
func TestInferredAcrossTasksFiles(t *testing.T) {
	one, two := "openspec/changes/add-x/tasks/one.md", "openspec/changes/add-x/tasks/two.md"
	s := spec()
	s.Tasks = []TasksFile{{Path: one, Data: []byte("one")}, {Path: two, Data: []byte("two")}}
	u1, u2 := unit(1, "A", todo("1.1 tick it in `"+two+"`")), unit(2, "B", todo("2.1 b"))
	u1.File, u2.File = one, two
	s.Units = []Unit{u1, u2}
	p := lanesWith(nil, map[int][]string{1: {"a/**", one, two}, 2: {"b/**", one, two}})
	out, err := Generate(s, profile(t, p), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := edges(t, out); got != "group-1 group-2" || !out.Independent {
		t.Errorf("graph %s, independent %v", got, out.Independent)
	}
}
