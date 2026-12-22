//go:build unix

package group

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ErrLocked is returned when another group command acts on the group.
var ErrLocked = errors.New("another gogol group command is acting on this group")

// Dir is the directory of a group in a state directory: its lock and the
// lock files of its operations.
func Dir(stateDir, id string) string { return filepath.Join(stateDir, "groups", id) }

// Lock takes the group's lock for a command that changes the group. The
// kernel releases it when the holder exits. ErrLocked means another command
// holds it.
func Lock(stateDir, id string) (release func(), err error) {
	dir := Dir(stateDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create group directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "group.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open group lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock group: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// OpLockPath is the lock file of an operation. Every operation has a file
// of its own, which is never removed, renamed or replaced: a probe of a new
// file at the same path would find it free while the old one is held.
func OpLockPath(stateDir, id, member, kind string, number int, check bool) string {
	if check {
		kind = "check"
	}
	return filepath.Join(Dir(stateDir, id), "ops", fmt.Sprintf("%s.%s.%d.lock", member, kind, number))
}

// CreateOpLock creates the lock file of an operation and takes an exclusive
// lock on it. The lock belongs to the open file: it is held while this
// process or a child that inherited the descriptor has it open. The caller
// passes the file to the child and then only closes it; it must never
// unlock it, which would release the lock for the child too.
func CreateOpLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create the directory of operation locks: %w", err)
	}
	// O_EXCL: an existing file is never reused. O_APPEND: the child's
	// receipt lines go to the end whoever writes.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create operation lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock operation: %w", err)
	}
	return f, nil
}

// OpLockHeld probes an operation's lock: a non-blocking shared lock,
// released at once. A file that does not exist is not held: its operation
// was recorded and its child never started.
func OpLockHeld(path string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, err
	}
	// This descriptor is a file description of its own: unlocking it gives
	// up only the probe's shared lock.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, nil
}

// InheritedLock is the operation lock a command was started with by a group
// (the descriptor named by GOGOL_GROUP_LOCK_FD), or nil. It marks the
// descriptor close-on-exec, so that no task, agent or process a task leaves
// behind holds the lock, and removes the variable from the environment
// tasks inherit. It must be called before the command starts anything.
func InheritedLock() *os.File {
	v := os.Getenv(EnvLockFD)
	if v == "" {
		return nil
	}
	os.Unsetenv(EnvLockFD)
	fd, err := strconv.Atoi(v)
	if err != nil || fd < 3 {
		return nil
	}
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil {
		return nil
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "group-operation-lock")
}

// WriteReceipt appends a line of the receipt to the operation's lock file:
// the run id and its journal head when the command has taken ownership of
// the run, and the head again just before it gives ownership up.
func WriteReceipt(f *os.File, runID, head string, end bool) {
	if f == nil {
		return
	}
	word := "begin"
	if end {
		word = "end"
	}
	if head == "" {
		head = "-"
	}
	_, _ = fmt.Fprintf(f, "%s %s %s\n", word, runID, head)
	_ = f.Sync()
}

// ReadReceipt reads the receipt a child left in an operation's lock file:
// the run id, the first head and the second ("" when the child wrote none).
// Only whole lines count. A command that takes ownership more than once
// leaves the first begin and the last end.
func ReadReceipt(path string) (runID, begin, end string, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			break // a line without its end was not written whole
		}
		p := strings.Fields(line)
		if len(p) != 3 {
			continue
		}
		head := p[2]
		if head == "-" {
			head = ""
		}
		switch p[0] {
		case "begin":
			if begin == "" {
				runID, begin = p[1], head
			}
			end = ""
		case "end":
			if p[1] == runID {
				end = head
			}
		}
	}
	return runID, begin, end, nil
}
