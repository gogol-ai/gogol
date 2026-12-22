//go:build unix

package cli

import (
	"context"
	"strings"

	"github.com/gogol-ai/gogol/internal/adapters/groupenv"
	"github.com/gogol-ai/gogol/internal/group"
)

// A group command's view of its group and of its members' runs.
// A member's run lives in the member's own state directory: the group reads
// it there and writes only its own state. What reads and records is
// groupenv; here is what a command prints of it.

// groupCtx is a group command at work: its world (groupenv.Env) and where
// the command prints.
type groupCtx struct {
	e *env
	*groupenv.Env
	verbose bool
}

// newGroupCtx is the command's context on group g of the store s.
func (e *env) newGroupCtx(ctx context.Context, s groupenv.Store, stateDir string, g *group.Group, verbose bool) *groupCtx {
	return &groupCtx{e: e, Env: groupenv.New(ctx, s, stateDir, g, members(false), e.stdout, e.stderr), verbose: verbose}
}

// refusal is a group command refused before it changed anything of the
// kind it refuses (exit code 2).
type refusal = group.Refusal

func refusef(format string, a ...any) error { return group.Refusef(format, a...) }

// memberState is a member's run as its own state shows it now.
type memberState = groupenv.MemberState

// members reads members' runs from their default state directories;
// readOnly for a reader that never writes a state (gogol serve).
func members(readOnly bool) groupenv.Members {
	return groupenv.Members{StateDirFor: stateDirFor, ReadOnly: readOnly}
}

func readMember(ctx context.Context, m group.Member, runID string) (*memberState, error) {
	return members(false).Read(ctx, m, runID)
}

func readMemberReadOnly(ctx context.Context, m group.Member, runID string) (*memberState, error) {
	return members(true).Read(ctx, m, runID)
}

// leftoverRemoval is the shell command that removes the leftovers, each argument
// quoted: the worktree before its branch, and the snapshots by their exact
// directory, given their write bits back first.
func leftoverRemoval(l groupenv.Leftovers, m group.Member) string {
	var cmds []string
	if l.Snapshots != "" {
		cmds = append(cmds, shellCommand([]string{"chmod", "-R", "--", "u+w", l.Snapshots}), shellCommand([]string{"rm", "-rf", "--", l.Snapshots}))
	}
	if l.Worktree != "" {
		cmds = append(cmds, shellCommand([]string{"git", "-C", m.Dir, "worktree", "remove", "--force", l.Worktree}))
	}
	if l.Branch != "" {
		cmds = append(cmds, shellCommand([]string{"git", "-C", m.Dir, "branch", "-D", l.Branch}))
	}
	return strings.Join(cmds, " && ")
}

// leftoverHint is how to remove what a failed launch left, found again from
// what exists now rather than read from the recorded text, which may name
// paths and reasons with any words in them. The group removes nothing
// itself.
func leftoverHint(ctx context.Context, m group.Member, groupID, runID string) string {
	if cmd := leftoverRemoval(members(false).Leftovers(ctx, m, groupID, runID), m); cmd != "" {
		return "remove with: " + cmd
	}
	return "nothing of it is left now"
}
