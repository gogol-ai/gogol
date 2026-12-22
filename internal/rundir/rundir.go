//go:build unix

// Package rundir knows where a run's directory is in a state directory and
// who owns the run: the lock a command holds while it orchestrates a run or
// does anything that must not overlap one. It reads and writes nothing else
// of a run, so a command that only needs the directory or the lock (prune,
// verify, a cassette's export) does not need the engine.
package rundir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// ErrOwned is returned when another process orchestrates the run.
var ErrOwned = errors.New("run is being orchestrated by another process")

// Dir is the directory holding a run's logs and artifacts.
func Dir(stateDir, runID string) string { return filepath.Join(stateDir, "runs", runID) }

// acquire takes an exclusive, non-blocking flock on the run's lock
// file. The kernel releases it when the holder exits or crashes, so no
// heartbeat or expiry is needed. flock conflicts between separate open file
// descriptions, including within one process. Works on local filesystems only.
//
// IsOwned probes the lock with a shared flock for an instant, so a probe
// can collide with taking the lock. A conflict is therefore retried for a
// short while: an orchestrator holds the lock for the whole run, a probe
// for microseconds.
//
// The retry is real elapsed time, not the engine's Clock: it waits for
// another process, and is no time of the run.
func acquire(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open run lock: %w", err)
	}
	for deadline := time.Now().Add(lockRetry); ; {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrOwned
		}
		return nil, fmt.Errorf("lock run: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// Lock takes the run's ownership lock, creating the run's directory if it
// is not there: for a run or resume, and for any other operation that must
// not overlap one, such as removing the run's worktree. ErrOwned means
// another process holds it.
func Lock(stateDir, runID string) (release func(), err error) {
	if !workflow.ValidID(runID) {
		return nil, fmt.Errorf("invalid run id %q", runID)
	}
	dir := Dir(stateDir, runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return acquire(filepath.Join(dir, "owner.lock"))
}

// lockRetry is how long acquire retries a conflicting lock.
const lockRetry = 500 * time.Millisecond

// IsOwned reports whether some process currently orchestrates the run. It
// takes a shared lock, read-only, for an instant: concurrent probes do not
// conflict with each other, it needs no write access to the lock file, and
// an orchestrator taking the lock at that moment retries (acquire).
func IsOwned(stateDir, runID string) bool {
	if !workflow.ValidID(runID) {
		return false
	}
	f, err := os.Open(filepath.Join(Dir(stateDir, runID), "owner.lock"))
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
