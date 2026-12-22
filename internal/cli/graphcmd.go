//go:build unix

package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// graphCmd prints the task graph of a workflow: every task with its direct
// dependencies and its effective trigger rule, in an order in which each
// task comes after the tasks it depends on. It checks the workflow as
// validate does, makes none of run's start checks and starts nothing.
func (e *env) graphCmd(args []string) int {
	c := e.newCommand("graph", false)
	pos, code, ok := e.args(c, args, 1, "graph <workflow.yaml>")
	if !ok {
		return code
	}
	w, warnings, err := loadWorkflow(pos[0])
	e.warn(warnings)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	order, err := graphOrder(w)
	if err != nil {
		return e.fail("%v", err)
	}
	if err := writeGraph(e.stdout, w, order); err != nil {
		return e.fail("write graph: %v", err)
	}
	return ExitOK
}

// writeGraph writes the header and the task table, and returns the first
// write error.
func writeGraph(out io.Writer, w *workflow.Workflow, order []workflow.Task) error {
	ew := &errWriter{w: out}
	fmt.Fprintf(ew, "Workflow %q: %d tasks, max_parallel %d\n\n", w.Name, len(w.Tasks), w.MaxParallel)
	tw := tabwriter.NewWriter(ew, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tDEPENDS ON\tTRIGGER")
	for _, t := range order {
		deps := "-"
		if len(t.DependsOn) > 0 {
			deps = strings.Join(t.DependsOn, ", ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", t.ID, deps, graphRule(t))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	return ew.err
}

// errWriter keeps the first error of its writer and writes nothing after it.
type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) Write(p []byte) (int, error) {
	if ew.err != nil {
		return 0, ew.err
	}
	n, err := ew.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	ew.err = err
	return n, err
}

// graphRule is the task's effective trigger rule, with always_run named.
func graphRule(t workflow.Task) string {
	if t.AlwaysRun {
		return t.Rule() + " (always_run)"
	}
	return t.Rule()
}

// graphOrder returns the tasks of a valid (acyclic) workflow so that each
// comes after its dependencies; among the tasks that are ready, the one
// written first comes first, so a workflow already written in that order
// is printed as written. A workflow whose tasks cannot all be ordered is
// an error: Validate refuses one, so it means a broken invariant.
func graphOrder(w *workflow.Workflow) ([]workflow.Task, error) {
	placed := make(map[string]bool, len(w.Tasks))
	out := make([]workflow.Task, 0, len(w.Tasks))
	for len(out) < len(w.Tasks) {
		next := -1
		for i, t := range w.Tasks {
			if !placed[t.ID] && allPlaced(t.DependsOn, placed) {
				next = i
				break
			}
		}
		if next < 0 {
			return nil, errors.New("internal error: the task graph has a cycle or an unknown dependency")
		}
		placed[w.Tasks[next].ID] = true
		out = append(out, w.Tasks[next])
	}
	return out, nil
}

func allPlaced(ids []string, placed map[string]bool) bool {
	for _, id := range ids {
		if !placed[id] {
			return false
		}
	}
	return true
}
