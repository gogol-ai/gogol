package plan

import (
	"fmt"
	"sort"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// graph is what the generated tasks of the units wait for. Units are named by
// their numbers, in the order of the
// specification.
type graph struct {
	tasks []int         // the units that get a task
	deps  map[int][]int // unit -> the units with a task it waits for
	// why says where each dependency came from: unit -> dependency -> the
	// comment written on it.
	why         map[int]map[int]string
	ends        []int  // the units with a task that no such unit waits for
	independent bool   // two units with a task do not wait for each other, by any path
	apart       [2]int // two such units, when independent
}

// Where a dependency came from, as the generated workflow says it.
const (
	whyDeclared  = "declared"
	whyFileOrder = "file order"
)

// buildGraph works out the dependencies of the units that get a task. noun
// is what the specification calls a unit, for messages. areas is the area
// of every unit when the plan infers dependencies, and nil otherwise.
//
// A unit that declares its dependencies (DependsOn is not nil) waits for
// the units it names. One that declares nothing waits, without inference,
// for every unit before it (fileOrderDeps), and with it for the earlier
// units whose area meets its own (inferredDeps).
//
// A unit without an open item gets no task. A dependency on it is replaced
// by what that unit waits for, until only units with a task are left
// (forward): work that was ordered after other work does not start before
// it because the step between them is already done.
func buildGraph(units []Unit, noun string, areas map[int]area) (*graph, error) {
	b := &graphBuilder{
		units:     units,
		areas:     areas,
		index:     map[int]int{},
		waitedFor: make([]bool, len(units)),
		hasTask:   make([]bool, len(units)),
		resolved:  make([]map[int]string, len(units)),
		before:    make([]map[int]bool, len(units)),
	}
	g := &graph{deps: map[int][]int{}, why: map[int]map[int]string{}}
	last := -1 // place of the latest unit with a task
	for i, u := range units {
		var direct []int
		var why map[int]string
		switch {
		case u.DependsOn != nil:
			var err error
			if direct, why, err = b.declaredDeps(u, noun); err != nil {
				return nil, err
			}
		case areas != nil:
			direct, why = b.inferredDeps(i)
		default:
			direct, why = b.fileOrderDeps(i)
		}
		b.record(i, direct)
		set := b.forward(direct, why)
		b.resolved[i] = set
		b.index[u.Number] = i

		b.hasTask[i] = u.HasOpen()
		if !b.hasTask[i] {
			continue
		}
		g.why[u.Number] = map[int]string{}
		for _, j := range sortedPlaces(set) {
			g.deps[u.Number] = append(g.deps[u.Number], units[j].Number)
			g.why[u.Number][units[j].Number] = set[j]
		}
		// The units are in dependency order, so a path from this one to the
		// one with a task before it could only pass through units with a
		// task between the two, and there is none: the two are independent
		// exactly when this one does not wait for that one directly. And
		// when every unit waits for the one before, none is independent of
		// another.
		if _, ok := set[last]; last >= 0 && !ok && !g.independent {
			g.independent = true
			g.apart = [2]int{units[last].Number, u.Number}
		}
		last = i
		g.tasks = append(g.tasks, u.Number)
	}
	waited := map[int]bool{}
	for _, deps := range g.deps {
		for _, n := range deps {
			waited[n] = true
		}
	}
	for _, n := range g.tasks {
		if !waited[n] {
			g.ends = append(g.ends, n)
		}
	}
	return g, nil
}

// graphBuilder is what buildGraph knows of the units before the current
// one, by place.
type graphBuilder struct {
	units     []Unit
	areas     map[int]area
	index     map[int]int // unit number -> its place
	waitedFor []bool      // some later unit waits for it directly
	hasTask   []bool
	// resolved holds the units with a task each waits for, with why.
	resolved []map[int]string
	// before holds every unit each waits for, by any path.
	before []map[int]bool
}

// declaredDeps is what a unit's "Depends on:" line names.
func (b *graphBuilder) declaredDeps(u Unit, noun string) ([]int, map[int]string, error) {
	var direct []int
	why := map[int]string{}
	for _, n := range u.DependsOn {
		j, ok := b.index[n]
		if !ok {
			return nil, nil, fmt.Errorf("%s %d depends on %s %d, which is not %s before it", noun, u.Number, noun, n, withArticle(noun))
		}
		direct = append(direct, j)
		why[j] = whyDeclared
	}
	return direct, why, nil
}

// fileOrderDeps is every unit before place i, named by the earlier units
// that no earlier unit waits for, which implies the rest.
func (b *graphBuilder) fileOrderDeps(i int) ([]int, map[int]string) {
	var direct []int
	why := map[int]string{}
	for j := 0; j < i; j++ {
		if !b.waitedFor[j] {
			direct = append(direct, j)
			why[j] = whyFileOrder
		}
	}
	return direct, why
}

// inferredDeps is the earlier units whose area meets that of the unit at
// place i, less those that another of them already waits for.
func (b *graphBuilder) inferredDeps(i int) ([]int, map[int]string) {
	u := b.units[i].Number
	var met []int
	why := map[int]string{}
	for j := 0; j < i; j++ {
		d := b.units[j].Number
		if ed, eu, ok := meet(b.areas[d], b.areas[u]); ok {
			met = append(met, j)
			why[j] = inferredReason(u, eu, d, ed)
		}
	}
	return dropImplied(met, b.before), why
}

// dropImplied leaves out of places those that another of them waits for,
// by any path: what is left implies the rest.
func dropImplied(places []int, before []map[int]bool) []int {
	var kept []int
	for _, j := range places {
		implied := false
		for _, k := range places {
			if k != j && before[k][j] {
				implied = true
				break
			}
		}
		if !implied {
			kept = append(kept, j)
		}
	}
	return kept
}

// record notes that the unit at place i waits for direct.
func (b *graphBuilder) record(i int, direct []int) {
	b.before[i] = map[int]bool{}
	for _, j := range direct {
		b.before[i][j] = true
		for k := range b.before[j] {
			b.before[i][k] = true
		}
		b.waitedFor[j] = true
	}
}

// forward turns direct dependencies into dependencies on units with a
// task: a unit without one passes on what it waits for, and the comment
// names it. The first reason for a unit is kept.
func (b *graphBuilder) forward(direct []int, why map[int]string) map[int]string {
	set := map[int]string{}
	for _, j := range direct {
		if b.hasTask[j] {
			if _, ok := set[j]; !ok {
				set[j] = why[j]
			}
			continue
		}
		for _, k := range sortedPlaces(b.resolved[j]) {
			if _, ok := set[k]; !ok {
				set[k] = fmt.Sprintf("%s, through %s (done)", why[j], TaskID(b.units[j].Number))
			}
		}
	}
	return set
}

func sortedPlaces(m map[int]string) []int {
	places := make([]int, 0, len(m))
	for j := range m {
		places = append(places, j)
	}
	sort.Ints(places)
	return places
}

// keptApart refuses a workflow whose independent unit tasks would not be
// kept apart by the engine. apart names two of them. All tasks of a run
// share one working tree, so:
//
//   - two that could run at the same time would see each other's unfinished
//     work in their checks and edit the tasks files (edits says which).
//     The engine runs a task alone when it is exclusive; otherwise
//     max_parallel decides;
//   - a task that rolls back puts the whole tree back to where it started.
//     While it waits for a retry an independent task may run, and the
//     rollback before the next attempt would remove that task's work.
//
// It reads the parsed workflow, not the profile: what a task field means
// stays defined in one place.
func keptApart(w *workflow.Workflow, profilePath, edits, noun string, apart [2]int) error {
	pair := fmt.Sprintf("%s and %s", TaskID(apart[0]), TaskID(apart[1]))
	declare := fmt.Sprintf("declare an order between the %ss with %q lines", noun, DependsPrefix)
	for _, t := range w.Tasks {
		if !groupIDRE.MatchString(t.ID) {
			continue
		}
		if t.RollsBack() {
			return fmt.Errorf("profile %s: task.rollback: a rollback puts the whole working tree back to where the task started, and the plan has %ss that do not depend on each other (%s): it could remove the work of %s that ran between two attempts of another. Remove rollback from the profile, or %s", profilePath, noun, pair, withArticle(noun), declare)
		}
		if w.MaxParallel > 1 && !t.Exclusive() {
			return fmt.Errorf("profile %s: execution.max_parallel is %d, and the plan has %ss that do not depend on each other (%s): they would run at the same time in one working tree, see each other's unfinished work in their checks and edit %s. Set max_parallel to 1, give the tasks a write boundary (writes or protected_files) so that each runs alone, run each %s in a worktree of its own with lanes: true, or %s", profilePath, w.MaxParallel, noun, pair, edits, noun, declare)
		}
	}
	return nil
}
