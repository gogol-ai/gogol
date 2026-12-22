//go:build unix

package worktree

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

// netCommand is a git command that contacts a destination. It
// runs in a session of its own, without a controlling terminal, so that
// neither git, ssh, a credential helper nor the pre-push hook can prompt
// on the operator's terminal; cancelling kills its whole process group,
// the hook's processes included.
func netCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}
