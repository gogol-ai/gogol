//go:build unix

package procrun

import (
	"context"
	"testing"
	"time"
)

// A cancel that comes while the program is exiting is reported, whichever
// of the two Capture sees first.
func TestCaptureKeepsACancelThatMeetsTheExit(t *testing.T) {
	for i := 0; i < 30; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		captureBeforeWait = func() {
			time.Sleep(100 * time.Millisecond) // the program has exited by now
			cancel()
		}
		res, err := Capture(ctx, Captured{
			Path: "/bin/sh", Args: []string{"sh", "-c", `printf '{}'`},
			Timeout: 10 * time.Second, MaxStdout: 1 << 20, StderrTail: 1 << 10, KillGrace: time.Second,
		})
		captureBeforeWait = nil
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if !res.Cancelled {
			t.Fatalf("run %d: the cancel was lost: %+v", i, res)
		}
	}
}
