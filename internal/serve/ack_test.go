//go:build unix

package serve

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// An acknowledgement is written once and never over another file.
func TestWriteAckNeverReplaces(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ack.json")
	if err := WriteAck(p, Ack{Decision: AckRefused, Reason: RefusalError}); err != nil {
		t.Fatal(err)
	}
	if err := WriteAck(p, Ack{Decision: AckAccepted, JournalSeq: 9}); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second write: %v", err)
	}
	a, ok, err := ReadAck(p)
	if err != nil || !ok || a.Decision != AckRefused {
		t.Errorf("ack = %+v %v %v", a, ok, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}
