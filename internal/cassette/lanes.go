package cassette

import "github.com/gogol-ai/gogol/internal/workflow"

// LaneTask is the first task of w that works in a lane: a run
// with lanes is neither exported nor replayed, since its attempts run at
// the same time and its merges depend on their order.
func LaneTask(w *workflow.Workflow) (string, bool) {
	for _, t := range w.Tasks {
		if t.Lane() {
			return t.ID, true
		}
	}
	return "", false
}
