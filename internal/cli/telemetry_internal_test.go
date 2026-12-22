//go:build unix

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// A trace that cannot be written to stdout is a failure.
func TestTelemetryWriteFailure(t *testing.T) {
	t.Parallel()
	state, id := reportRun(t)
	var errb bytes.Buffer
	code := Run(context.Background(), []string{"telemetry", "export", id, "--state-dir", state}, failingWriter{}, &errb)
	if code != 1 || !strings.Contains(errb.String(), "the trace of run "+id+" could not be written: disk full") {
		t.Errorf("write failure: %d %s", code, errb.String())
	}
}
