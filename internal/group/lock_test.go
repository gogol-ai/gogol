//go:build unix

package group_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/gogol-ai/gogol/internal/group"
)

func TestGroupLock(t *testing.T) {
	state := t.TempDir()
	const id = "group-20261215-101500-ab12cd"
	if !group.ValidID(id) || group.ValidID("20261215-101500-ab12cd") || group.ValidID("group-x") {
		t.Error("ValidID")
	}
	release, err := group.Lock(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := group.Lock(state, id); !errors.Is(err, group.ErrLocked) {
		t.Fatalf("a second holder: %v", err)
	}
	// Another group is not locked by it.
	other, err := group.Lock(state, "group-20261215-101500-ffffff")
	if err != nil {
		t.Fatal(err)
	}
	other()
	release()
	release, err = group.Lock(state, id)
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	release()
}

func TestOperationLockAndReceipt(t *testing.T) {
	path := group.OpLockPath(t.TempDir(), "group-20261215-101500-ab12cd", "web", group.KindLanding, 2, true)
	if filepath.Base(path) != "web.check.2.lock" {
		t.Errorf("path %s", path)
	}
	// Recorded and never created: not held, no receipt.
	if held, err := group.OpLockHeld(path); held || err != nil {
		t.Fatalf("missing file: %v %v", held, err)
	}
	if run, b, e, err := group.ReadReceipt(path); run != "" || b != "" || e != "" || err != nil {
		t.Fatalf("missing file: %q %q %q %v", run, b, e, err)
	}
	f, err := group.CreateOpLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := group.CreateOpLock(path); err == nil {
		t.Fatal("an existing lock file was reused")
	}
	for range 2 { // a probe leaves the lock as it was
		if held, err := group.OpLockHeld(path); !held || err != nil {
			t.Fatalf("held = %v, %v", held, err)
		}
	}
	// The child's side: the receipt, through the same open file.
	group.WriteReceipt(f, "20261215-101500-aaaaaa", "", false)
	if run, b, e, _ := group.ReadReceipt(path); run != "20261215-101500-aaaaaa" || b != "" || e != "" {
		t.Errorf("an empty first head: %q %q %q", run, b, e)
	}
	group.WriteReceipt(f, "20261215-101500-aaaaaa", "h2", true)
	// A line that was not written whole does not count.
	if _, err := f.WriteString("end 20261215-101500-aaaaaa h3"); err != nil {
		t.Fatal(err)
	}
	run, b, e, err := group.ReadReceipt(path)
	if run != "20261215-101500-aaaaaa" || b != "" || e != "h2" || err != nil {
		t.Errorf("receipt %q %q %q %v", run, b, e, err)
	}
	// Closing the descriptor, never unlocking, frees the lock; the file
	// stays.
	f.Close()
	if held, _ := group.OpLockHeld(path); held {
		t.Error("held after its only descriptor was closed")
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("the lock file is gone")
	}
	group.WriteReceipt(nil, "x", "y", false) // a command not started by a group
}
