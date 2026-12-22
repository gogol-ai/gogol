package cli_test

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runner"
)

// Preparation reserves room in argv prompts for the feedback the engine
// builds; both must use the same bound.
func TestFeedbackBoundsAgree(t *testing.T) {
	t.Parallel()
	if engine.MaxFeedbackBytes != runner.MaxFeedbackBytes {
		t.Fatalf("engine %d, runner %d", engine.MaxFeedbackBytes, runner.MaxFeedbackBytes)
	}
	if engine.MaxHistoryBytes != runner.MaxHistoryBytes {
		t.Fatalf("earlier attempts: engine %d, runner %d", engine.MaxHistoryBytes, runner.MaxHistoryBytes)
	}
}
