package cassette

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
)

// An attempt failed as fatal without an exit code (gogol's stop for a
// forbidden tool) is a forbidden_tool end with its reason; one with no reason is
// not replayable.
func TestProcessEndForbiddenTool(t *testing.T) {
	e, why := processEnd(executor.OutcomeFailed, nil, executor.ClassFatal, "the agent called x", nil, nil)
	if why != "" || e == nil || e.Kind != EndForbiddenTool || e.Message != "the agent called x" {
		t.Fatalf("end %+v, why %q", e, why)
	}
	if e, why := processEnd(executor.OutcomeFailed, nil, executor.ClassFatal, "", nil, nil); e != nil || why == "" {
		t.Fatalf("no reason: end %+v, why %q", e, why)
	}
	if e, why := processEnd(executor.OutcomeFailed, nil, executor.ClassUnknown, "x", nil, nil); e != nil || why == "" {
		t.Fatalf("another failure without an exit code: end %+v, why %q", e, why)
	}
}
