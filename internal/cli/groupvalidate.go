//go:build unix

package cli

import (
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/group"
)

func (e *env) groupValidate(args []string) int {
	c := e.newCommand("validate", false)
	pos, code, ok := e.args(c, args, 1, "group validate <group.yaml>")
	if !ok {
		return code
	}
	f, _, ok := e.loadGroup(pos[0])
	if !ok {
		return ExitUsage
	}
	order := group.Order(f.Members)
	fmt.Fprintf(e.stdout, "OK: group %q is valid (%s); order:\n", f.Name, count(len(order), "member"))
	for i, m := range order {
		line := fmt.Sprintf("  %d. %-12s %s  (workflow %s)", i+1, m.ID, m.Dir, m.Workflow)
		if len(m.DependsOn) > 0 {
			line += "  after " + strings.Join(m.DependsOn, ", ")
		}
		fmt.Fprintln(e.stdout, line)
	}
	return ExitOK
}
