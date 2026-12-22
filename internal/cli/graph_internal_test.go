//go:build unix

package cli

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// graphOrder refuses a graph it cannot order instead of printing tasks
// before their dependencies (Validate refuses such a workflow first).
func TestGraphOrderRefusesCycle(t *testing.T) {
	t.Parallel()
	w := &workflow.Workflow{Tasks: []workflow.Task{
		{ID: "a", DependsOn: []string{"b"}},
		{ID: "b", DependsOn: []string{"a"}},
	}}
	if order, err := graphOrder(w); err == nil {
		t.Errorf("graphOrder of a cycle: %v, no error", order)
	}
}
