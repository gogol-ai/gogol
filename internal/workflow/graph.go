package workflow

import "strings"

// validateGraph checks the dependencies: each names another known task
// once, a lane depends only on what is committed when it is made, and
// there are no cycles.
func validateGraph(w *Workflow, add func(string, ...any)) {
	ids := map[string]bool{}
	for _, t := range w.Tasks {
		ids[t.ID] = true
	}
	for i, t := range w.Tasks {
		seen := map[string]bool{}
		for _, d := range t.DependsOn {
			switch {
			case d == t.ID:
				add("%s: depends on itself", TaskLabel(i, t.ID))
			case !ids[d]:
				add("%s: depends on unknown task %q", TaskLabel(i, t.ID), d)
			case seen[d]:
				add("%s: dependency %q listed more than once", TaskLabel(i, t.ID), d)
			}
			seen[d] = true
		}
	}
	// A lane is made from the run's branch: what it depends on
	// must be committed there by then, by a lane's merge or by an
	// exclusive task's run commit.
	byID := map[string]Task{}
	for _, t := range w.Tasks {
		byID[t.ID] = t
	}
	for i, t := range w.Tasks {
		if !t.Lane() {
			continue
		}
		for _, d := range t.DependsOn {
			if dt, ok := byID[d]; ok && d != t.ID && !dt.Lane() && !dt.Exclusive() {
				add("%s: isolation: %s depends on task %q, which works in the run's tree without protected_files, writes, review or rollback: its changes would not be committed when the lane is made", TaskLabel(i, t.ID), IsolationWorktree, d)
			}
		}
	}
	// Cycles among the valid edges are reported along with bad ones.
	for _, c := range findCycles(w) {
		add("dependency cycle: %s", strings.Join(c, " -> "))
	}
}

// findCycles returns one path per back edge found by a depth-first search,
// in deterministic (task declaration) order. Self-dependencies and unknown
// tasks are left out (reported on their own); with duplicate ids, the
// last task of an id counts.
func findCycles(w *Workflow) [][]string {
	deps := map[string][]string{}
	for _, t := range w.Tasks {
		deps[t.ID] = nil
	}
	for _, t := range w.Tasks {
		var ok []string
		for _, d := range t.DependsOn {
			if _, known := deps[d]; known && d != t.ID {
				ok = append(ok, d)
			}
		}
		deps[t.ID] = ok
	}
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var cycles [][]string
	var visit func(id string)
	visit = func(id string) {
		color[id] = grey
		stack = append(stack, id)
		for _, d := range deps[id] {
			switch color[d] {
			case white:
				visit(d)
			case grey:
				start := 0
				for i, s := range stack {
					if s == d {
						start = i
					}
				}
				c := append(append([]string{}, stack[start:]...), d)
				cycles = append(cycles, c)
			}
		}
		stack = stack[:len(stack)-1]
		color[id] = black
	}
	for _, t := range w.Tasks {
		if color[t.ID] == white {
			visit(t.ID)
		}
	}
	return cycles
}
