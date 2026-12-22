//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"testing"
)

// A group whose remaining processes are all zombies is not alive; one with a
// running process is. Command names may hold spaces and parentheses.
func TestGroupHasLiveMemberIgnoresZombies(t *testing.T) {
	root := t.TempDir()
	write := func(pid, stat string) {
		os.MkdirAll(filepath.Join(root, pid), 0o755)
		os.WriteFile(filepath.Join(root, pid, "stat"), []byte(stat), 0o644)
	}
	write("100", "100 (sleep) Z 1 4242 4242 0 -1 0 0 0 0 0")
	write("101", "101 (odd (name) x) Z 1 4242 4242 0 -1 0 0 0 0 0")
	write("200", "200 (sleep) S 1 5000 5000 0 -1 0 0 0 0 0")
	write("201", "201 (sh) Z 1 5000 5000 0 -1 0 0 0 0 0")
	// Main thread exited, a second thread still runs (num_threads = 2).
	write("300", "300 (t) Z 1 6000 6000 0 -1 0 0 0 0 0 0 0 0 0 0 0 2 0 99")
	write("301", "301 (t) Z 1 7000 7000 0 -1 0 0 0 0 0 0 0 0 0 0 0 1 0 99")
	os.MkdirAll(filepath.Join(root, "self"), 0o755)
	old, oldSig := procRoot, signallable
	procRoot = root
	signallable = func(pgid int) bool { return pgid != 9000 }
	t.Cleanup(func() { procRoot, signallable = old, oldSig })
	if groupHasLiveMember(4242) {
		t.Error("zombie-only group reported alive")
	}
	if !groupHasLiveMember(5000) {
		t.Error("group with a sleeping process reported gone")
	}
	if !groupHasLiveMember(6000) {
		t.Error("zombie leader with a running thread reported gone")
	}
	if groupHasLiveMember(7000) {
		t.Error("single-threaded zombie reported alive")
	}
	// Signallable but invisible (hidepid): alive.
	if !groupHasLiveMember(8000) {
		t.Error("group with no visible members reported gone")
	}
	// Found by review: a group reaped during the scan (nothing seen, and
	// no longer signallable) is gone, not hidden.
	if groupHasLiveMember(9000) {
		t.Error("group reaped during the scan reported alive")
	}
}
