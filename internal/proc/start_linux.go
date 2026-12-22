//go:build linux

package proc

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// kernelStart returns "<boot id>:<start ticks>" for process pid from /proc,
// or "" if it cannot be read. The start time is field 22 of
// /proc/<pid>/stat, in clock ticks since boot; the boot id tells boots apart.
func kernelStart(pid int) string {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	// The command name (field 2) is in parentheses and may contain spaces
	// and parentheses: the fields after it start after the last ")".
	i := strings.LastIndexByte(string(stat), ')')
	if i < 0 {
		return ""
	}
	f := strings.Fields(string(stat[i+1:]))
	const startField = 22 - 3 // fields after the name start at field 3
	if len(f) <= startField {
		return ""
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(boot)) + ":" + f[startField]
}

// Getsid returns the session id of process pid (the syscall package has no
// Getsid on Linux).
func Getsid(pid int) (int, error) {
	sid, _, errno := syscall.RawSyscall(syscall.SYS_GETSID, uintptr(pid), 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(sid), nil
}

// procRoot is /proc; tests point it at a fake tree.
var procRoot = "/proc"

// groupHasLiveMember reports whether a process of group pgid is in a state
// other than zombie or dead. If /proc cannot be read it assumes so. Only
// called for a group that can be signalled, i.e. has members.
func groupHasLiveMember(pgid int) bool {
	want := strconv.Itoa(pgid)
	// Callers poll while waiting for a group to exit: check the member found
	// alive last time first, before scanning every process.
	if pid, ok := lastLive.Load(pgid); ok {
		if member, live := memberState(pid.(string), want); member && live {
			return true
		}
		lastLive.Delete(pgid)
	}
	// A scan races with the group: members may be reaped during it (then
	// none is seen) or fork and exit (then only a zombie is seen while its
	// child lives). Whatever a scan did not settle is looked at again.
	for try := 0; try < 2; try++ {
		found, live, err := scanGroup(pgid, want)
		switch {
		case err != nil:
			return true
		case live:
			return true
		case !found && !signallable(pgid):
			return false // reaped meanwhile
		}
		if try == 1 {
			// Only zombies seen twice: gone. Nothing seen twice although
			// the group can still be signalled: its members are hidden
			// from us (hidepid), so alive.
			return !found
		}
	}
	return true
}

// scanGroup looks at every process for members of group pgrp.
func scanGroup(pgid int, pgrp string) (found, live bool, err error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false, false, err
	}
	for _, e := range entries {
		if e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		member, alive := memberState(e.Name(), pgrp)
		found = found || member
		if alive {
			lastLive.Store(pgid, e.Name())
			return true, true, nil
		}
	}
	return found, false, nil
}

// signallable reports whether group pgid has any member, zombies included.
// Tests with a fake /proc tree treat every group as signallable.
var signallable = func(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// lastLive maps a group id to the pid of a member last seen alive.
var lastLive sync.Map

// memberState reports whether process pid is in group pgrp, and if so
// whether it is alive (not a zombie, or a zombie leader with threads still
// running, as after its main thread called pthread_exit).
func memberState(pid, pgrp string) (member, live bool) {
	stat, err := os.ReadFile(procRoot + "/" + pid + "/stat")
	if err != nil {
		return false, false // exited meanwhile
	}
	i := strings.LastIndexByte(string(stat), ')')
	if i < 0 {
		return false, false
	}
	// After the name: state (field 3), ppid (4), pgrp (5), ...,
	// num_threads (20).
	f := strings.Fields(string(stat[i+1:]))
	if len(f) < 3 || f[2] != pgrp {
		return false, false
	}
	if f[0] != "Z" && f[0] != "X" && f[0] != "x" {
		return true, true
	}
	return true, len(f) > 17 && f[17] != "1" && f[17] != "0"
}

// groupHoldsMarker reports whether a process of group and session pgid has
// the marker file open, by looking through the open files of the group's
// processes in /proc. The links are read, not followed: following one to a
// file on a hung network mount would block.
func groupHoldsMarker(pgid int, marker string) (bool, error) {
	want, err := filepath.EvalSymlinks(marker)
	if err != nil {
		return false, err
	}
	if want, err = filepath.Abs(want); err != nil {
		return false, err
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !inAttemptGroup(pid, pgid) {
			continue
		}
		dir := procRoot + "/" + e.Name() + "/fd"
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // exited meanwhile, or not ours to read
		}
		for _, fd := range fds {
			if link, err := os.Readlink(dir + "/" + fd.Name()); err == nil && link == want {
				return true, nil
			}
		}
	}
	return false, nil
}
