//go:build unix

package rundir

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Status probes running in a tight loop must never make taking the run
// lock fail, and must see the run as owned while it is held.
func TestOwnershipProbesDoNotBlockLock(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "20260101-000000-abcdef"
	if err := os.MkdirAll(Dir(stateDir, id), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(Dir(stateDir, id), "owner.lock")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				IsOwned(stateDir, id)
			}
		}()
	}
	defer func() { stop.Store(true); wg.Wait() }()

	for i := 0; i < 50; i++ {
		release, err := acquire(path)
		if err != nil {
			t.Fatalf("acquire %d with probes running: %v", i, err)
		}
		if !IsOwned(stateDir, id) {
			t.Fatal("IsOwned = false while the lock is held")
		}
		release()
		time.Sleep(time.Millisecond)
	}
}

// A probe works on a read-only lock file and never creates one.
func TestIsOwnedReadOnly(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "20260101-000000-abcdef"
	if IsOwned(stateDir, id) {
		t.Fatal("owned without a lock file")
	}
	if _, err := os.Stat(Dir(stateDir, id)); !os.IsNotExist(err) {
		t.Fatalf("probe created the run directory: %v", err)
	}
	if err := os.MkdirAll(Dir(stateDir, id), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(Dir(stateDir, id), "owner.lock")
	release, err := acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if !IsOwned(stateDir, id) {
		t.Fatal("IsOwned = false on a read-only lock file while held")
	}
}
