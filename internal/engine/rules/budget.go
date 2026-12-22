package rules

import "github.com/gogol-ai/gogol/internal/workflow"

// AttemptRuns is the number of agent runs an attempt of t may start, and
// reserves when it starts: its work, and its review.
func AttemptRuns(t workflow.Task) int {
	if t.Review != nil {
		return 2
	}
	return 1
}
