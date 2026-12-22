package plan

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// edges is the generated workflow's graph in one line: every task in the
// file's order, with what it depends on.
func edges(t *testing.T, out *Output) string {
	t.Helper()
	w, err := workflowfile.Parse(bytes.NewReader(out.Workflow))
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, task := range w.Tasks {
		part := task.ID
		if len(task.DependsOn) > 0 {
			part += "<-" + strings.Join(task.DependsOn, ",")
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

func TestGenerateGraph(t *testing.T) {
	a, b, c, d := todo("a"), todo("b"), todo("c"), todo("d")
	const suite = "final:\n  - id: suite\n    command: 'true'\n"
	const cleanup = "  - id: cleanup\n    command: 'true'\n    trigger_rule: all_done\n"
	cases := []struct {
		name    string
		final   string
		units   []Unit
		want    string
		skipped string
	}{
		{"no declaration is a chain", suite,
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)},
			"group-1 group-2<-group-1 group-3<-group-2 suite<-group-3", ""},
		{"two independent groups and one that needs both", suite,
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(), unit(3, "C", c).on(1, 2)},
			"group-1 group-2 group-3<-group-1,group-2 suite<-group-3", ""},
		{"the example of the documentation", "",
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(), unit(3, "C", c).on(1, 2), unit(4, "D", d)},
			"group-1 group-2 group-3<-group-1,group-2 group-4<-group-3", ""},
		{"a group that skips its neighbour", suite,
			[]Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c).on(1)},
			"group-1 group-2<-group-1 group-3<-group-1 suite<-group-2,group-3", ""},
		{"no declaration after independent groups", "",
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(1), unit(3, "C", c).on(), unit(4, "D", d)},
			"group-1 group-2<-group-1 group-3 group-4<-group-2,group-3", ""},
		{"final tasks after independent groups", suite + "  - id: report\n    command: 'true'\n",
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(1), unit(3, "C", c).on()},
			"group-1 group-2<-group-1 group-3 suite<-group-2,group-3 report<-suite", ""},
		{"a finalizer after independent groups", suite + cleanup,
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(), unit(3, "C", c).on(1, 2)},
			"group-1 group-2 group-3<-group-1,group-2 suite<-group-3 cleanup<-group-1,group-2,group-3,suite", ""},
		{"a finalizer first, by always_run", "final:\n  - id: cleanup\n    command: 'true'\n    always_run: true\n  - id: report\n    command: 'true'\n",
			[]Unit{unit(1, "A", a), unit(2, "B", b).on()},
			"group-1 group-2 cleanup<-group-1,group-2 report<-cleanup", ""},
		{"always_run: false is not a finalizer", "final:\n  - id: last\n    command: 'true'\n    always_run: false\n",
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(), unit(3, "C", c).on(1, 2)},
			"group-1 group-2 group-3<-group-1,group-2 last<-group-3", ""},
		{"a declared dependency is finished", "",
			[]Unit{unit(1, "A", a), unit(2, "B", done("b")), unit(3, "C", c).on(2)},
			"group-1 group-3<-group-1", "2"},
		{"a finished dependency that depended on nothing", "",
			[]Unit{unit(1, "A", done("a")), unit(2, "B", b).on(1)},
			"group-2", "1"},
		{"several finished groups in a row", "",
			[]Unit{unit(1, "A", a), unit(2, "B", done("b")).on(1), unit(3, "C", done("c")).on(2), unit(4, "D", d).on(3)},
			"group-1 group-4<-group-1", "2,3"},
		{"finished groups in a diamond", "",
			[]Unit{unit(1, "A", a), unit(2, "B", done("b")).on(1), unit(3, "C", done("c")).on(1), unit(4, "D", d).on(2, 3)},
			"group-1 group-4<-group-1", "2,3"},
		{"a group without checkboxes that depends on nothing", "",
			[]Unit{unit(1, "A", a), unit(2, "B").on(), unit(3, "C", c).on(2)},
			"group-1 group-3", ""},
		{"a group without checkboxes and without a declaration", "",
			[]Unit{unit(1, "A", a), unit(2, "B"), unit(3, "C", c).on(2)},
			"group-1 group-3<-group-1", ""},
		{"the file's order, not the numbers'", "",
			[]Unit{unit(10, "A", a), unit(5, "B", b).on(), unit(20, "C", c)},
			"group-10 group-5 group-20<-group-10,group-5", ""},
		{"the order written does not matter", "",
			[]Unit{unit(1, "A", a), unit(2, "B", b).on(), unit(3, "C", c).on(2, 1)},
			"group-1 group-2 group-3<-group-1,group-2", ""},
		// What is left after the finished groups is a chain again, so final
		// tasks are attached as for any chain.
		{"finished groups leave a chain", suite + cleanup,
			[]Unit{unit(1, "A", a), unit(2, "B", done("b")).on(), unit(3, "C", c)},
			"group-1 group-3<-group-1 suite<-group-3 cleanup<-suite", "2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Generate(spec(c.units...), profile(t, minimalProfile+c.final), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got := edges(t, out); got != c.want {
				t.Errorf("graph:\n got %s\nwant %s", got, c.want)
			}
			var skipped []string
			for _, n := range out.Skipped {
				skipped = append(skipped, fmt.Sprint(n))
			}
			if got := strings.Join(skipped, ","); got != c.skipped {
				t.Errorf("skipped = %q, want %q", got, c.skipped)
			}
		})
	}

	// A specification from a provider that did not check its declarations.
	for name, units := range map[string][]Unit{
		"an unknown group": {unit(1, "A", a).on(7)},
		"itself":           {unit(1, "A", a).on(1)},
		"a later group":    {unit(1, "A", a).on(2), unit(2, "B", b)},
	} {
		if _, err := Generate(spec(units...), profile(t, minimalProfile), t.TempDir()); err == nil || !strings.Contains(err.Error(), "which is not a group before it") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// All tasks of a run share one working tree. A plan whose independent
// groups the engine would not keep apart is refused; the same profiles
// plan a chain, where no two groups are independent.
func TestIndependentGroupsAreKeptApart(t *testing.T) {
	a, b, c := todo("a"), todo("b"), todo("c")
	independent := []Unit{unit(1, "A", a), unit(2, "B", b).on(), unit(3, "C", c).on(1, 2)}
	chain := []Unit{unit(1, "A", a), unit(2, "B", b), unit(3, "C", c)}
	// Group 2 is finished: what is left is a chain.
	leftAChain := []Unit{unit(1, "A", a), unit(2, "B", done("b")).on(), unit(3, "C", c)}
	const parallel = "version: v1\nexecution:\n  max_parallel: 2\ntask:\n  runner: claude\n  allowed_tools: [Read]\n"
	const rollback = "version: v1\nexecution:\n  worktree: true\ntask:\n  runner: claude\n  allowed_tools: [Read]\n  max_iterations: 3\n  rollback: task_start\n  checks:\n    - name: tests\n      command: 'true'\n"
	cases := []struct {
		name, profile string
		units         []Unit
		want          string // part of the refusal, or "" when the plan is made
		independent   bool
	}{
		{"default max_parallel", minimalProfile, independent, "", true},
		{"max_parallel 2 without a boundary", parallel, independent,
			`profile plan.yaml: execution.max_parallel is 2, and the plan has groups that do not depend on each other (group-1 and group-2): they would run at the same time in one working tree`, false},
		{"max_parallel 2 with protected_files", parallel + "  protected_files: [go.mod]\n", independent, "", true},
		{"max_parallel 2 with writes", parallel + "  writes: [\"internal/**\"]\n", independent, "", true},
		{"max_parallel 2, a chain", parallel, chain, "", false},
		{"max_parallel 2, finished groups leave a chain", parallel, leftAChain, "", false},
		{"rollback", rollback, independent,
			`profile plan.yaml: task.rollback: a rollback puts the whole working tree back to where the task started, and the plan has groups that do not depend on each other (group-1 and group-2)`, false},
		{"rollback, a chain", rollback, chain, "", false},
		{"rollback, finished groups leave a chain", rollback, leftAChain, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Generate(spec(c.units...), profile(t, c.profile), t.TempDir())
			if c.want != "" {
				if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), `"Depends on:"`) {
					t.Fatalf("err = %v, want %q and a way out", err, c.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if out.Independent != c.independent {
				t.Errorf("Independent = %v, want %v", out.Independent, c.independent)
			}
		})
	}

	// The pair named is the first that is independent, not groups 1 and 2
	// by habit.
	_, err := Generate(spec(unit(1, "A", a), unit(2, "B", b), unit(3, "C", c).on(1)), profile(t, parallel), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "(group-2 and group-3)") {
		t.Errorf("err = %v", err)
	}

	// What each task waits for is reported with the plan.
	out, err := Generate(spec(independent...), profile(t, minimalProfile+"final:\n  - id: suite\n    command: 'true'\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(out.DependsOn); got != "map[group-3:[group-1 group-2] suite:[group-3]]" {
		t.Errorf("DependsOn = %s", got)
	}
}

// A unit that declares nothing and one that declares to depend on nothing
// are different units.
func TestDeclaredNothingIsNotNoDeclaration(t *testing.T) {
	gen := func(second Unit) string {
		out, err := Generate(spec(unit(1, "A", todo("a")), second), profile(t, minimalProfile), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return edges(t, out)
	}
	second := unit(2, "B", todo("b"))
	if got := gen(second); got != "group-1 group-2<-group-1" {
		t.Errorf("nil DependsOn: %s", got)
	}
	second.DependsOn = []int{}
	if got := gen(second); got != "group-1 group-2" {
		t.Errorf("empty DependsOn: %s", got)
	}
}
