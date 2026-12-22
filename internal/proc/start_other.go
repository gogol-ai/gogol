//go:build unix && !linux

package proc

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// kernelStart is Linux-only; elsewhere StartTime uses ps.
func kernelStart(int) string { return "" }

// Getsid returns the session id of process pid.
func Getsid(pid int) (int, error) { return syscall.Getsid(pid) }

// groupHoldsMarker reports whether a process of group and session pgid has
// the marker file open, using lsof to find the processes that have it open.
func groupHoldsMarker(pgid int, marker string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "lsof", "-t", "--", marker)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// lsof exits 1 with no output and no message when no process has
		// the file open.
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && len(out) == 0 && stderr.Len() == 0 {
			return false, nil
		}
		return false, err
	}
	for _, line := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(line); err == nil && inAttemptGroup(pid, pgid) {
			return true, nil
		}
	}
	return false, nil
}
