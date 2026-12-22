//go:build unix

package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/gogol-ai/gogol/internal/serve"
)

// Once a decision was applied, no end of resume but the acceptance writes
// an acknowledgement.
func TestResumeAckNothingAfterApplied(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ack.json")
	a := &resumeAck{path: path, applied: true, reason: serve.RefusalError}
	a.finish(ExitFailure, io.Discard)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an acknowledgement was written: %v", err)
	}

	a = &resumeAck{path: path}
	a.said.Write([]byte("gogol: note: something\ngogol: invalid decision: task x is pending\nusage: gogol resume ...\n"))
	a.finish(ExitUsage, io.Discard)
	got, ok, err := serve.ReadAck(path)
	if err != nil || !ok || got.Decision != serve.AckRefused || got.Reason != serve.RefusalBadDecision ||
		got.Message != "invalid decision: task x is pending" {
		t.Fatalf("ack = %+v, %v", got, err)
	}
	// Written once.
	if err := a.accept(9, "h"); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := serve.ReadAck(path); again != got {
		t.Errorf("rewritten: %+v", again)
	}
}
