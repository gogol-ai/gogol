package procrun

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Found by review (eighth round): a binary rewritten in place with its
// modification time set back passed the gate check, which compared only
// the file, its size and its modification time.
func TestChangeTimeSeesRestoredModTime(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bin")
	os.WriteFile(p, []byte("aaaa"), 0o700)
	before, _ := os.Stat(p)
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(p, []byte("bbbb"), 0o700)
	os.Chtimes(p, before.ModTime(), before.ModTime())
	after, _ := os.Stat(p)
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatal("setup: modification time or size differ")
	}
	if changeTime(after) == changeTime(before) {
		t.Error("the status change time did not change")
	}
}
