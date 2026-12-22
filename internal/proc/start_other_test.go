//go:build unix && !linux

package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestGroupHoldsMarker: a process that leads a session of its own and has
// the marker open is found by groupHoldsMarker; once it is gone the
// answer is no. lsof was once seen to find nothing under the Seatbelt sandbox;
// that could not be reproduced, and this test is what would show it if it
// happens.
func TestGroupHoldsMarker(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("lsof not installed")
	}
	marker := filepath.Join(t.TempDir(), "marker")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `exec 3<"$1"; exec sleep 60`, "sh", marker)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	var held bool
	var err error
	for i := 0; i < 50; i++ { // the shell opens the marker just after it starts
		if held, err = groupHoldsMarker(pgid, marker); err == nil && held {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || !held {
		t.Fatalf("groupHoldsMarker(%d) = %v, %v; want true, nil", pgid, held, err)
	}

	// Another group id does not own the holder.
	if other, err := groupHoldsMarker(pgid+1, marker); err != nil || other {
		t.Fatalf("groupHoldsMarker(other group) = %v, %v; want false, nil", other, err)
	}

	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if held, err = groupHoldsMarker(pgid, marker); err != nil || held {
		t.Fatalf("after the holder exited: %v, %v; want false, nil", held, err)
	}
}
