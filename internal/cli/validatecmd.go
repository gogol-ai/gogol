//go:build unix

package cli

import (
	"fmt"
)

func (e *env) validate(args []string) int {
	c := e.newCommand("validate", false)
	pos, code, ok := e.args(c, args, 1, "validate <workflow.yaml>")
	if !ok {
		return code
	}
	w, warnings, err := loadWorkflow(pos[0])
	e.warn(warnings)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	fmt.Fprintf(e.stdout, "OK: workflow %q is valid (%d tasks, max_parallel %d)\n", w.Name, len(w.Tasks), w.MaxParallel)
	return ExitOK
}
