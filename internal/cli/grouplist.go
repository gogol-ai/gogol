//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
)

func (e *env) groupList(ctx context.Context, args []string) int {
	c := e.newCommand("group list", false)
	if _, code, ok := e.args(c, args, 0, "group list"); !ok {
		return code
	}
	s, _, err := openStore(ctx, *c.stateDir, false)
	if errors.Is(err, errNoState) {
		fmt.Fprintln(e.stdout, "no groups")
		return ExitOK
	} else if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	gs, err := s.ListGroups(ctx)
	if err != nil {
		return e.fail("%v", err)
	}
	if len(gs) == 0 {
		fmt.Fprintln(e.stdout, "no groups")
		return ExitOK
	}
	fmt.Fprintf(e.stdout, "%-30s %-20s %-20s %-22s %s\n", "GROUP", "NAME", "STATUS", "LANDING", "MEMBERS")
	for _, g := range gs {
		fmt.Fprintf(e.stdout, "%-30s %-20s %-20s %-22s %d\n", g.ID, g.Name, g.Status, nonEmpty(g.Landing, "-"), g.Members)
	}
	return ExitOK
}
