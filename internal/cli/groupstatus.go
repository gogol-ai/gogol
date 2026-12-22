//go:build unix

package cli

import (
	"context"
)

func (e *env) groupStatus(ctx context.Context, args []string) int {
	c := e.newCommand("group status", false)
	pos, code, ok := e.args(c, args, 1, "group status <group-id>")
	if !ok {
		return code
	}
	gc, release, code, ok := e.openGroup(ctx, c, pos[0], false)
	if !ok {
		return code
	}
	defer release()
	v, err := buildGroupStatus(ctx, gc.Store, gc.Group(), readMember)
	if err != nil {
		return e.fail("%v", err)
	}
	if err := writeGroupStatus(e.stdout, v); err != nil {
		return e.fail("write group status: %v", err)
	}
	return ExitOK
}
