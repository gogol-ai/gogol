package cli

import (
	"context"
	"fmt"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// eligibilityLines say, for each retry_safe agent task of the run, whether
// an interrupted attempt of it is rolled back on resume and, if not, the
// first missing condition, and which runners are trusted for it. latest holds
// each task's latest attempt, whose stored decision
// is what counts once it exists.
func eligibilityLines(ctx context.Context, run runmodel.RunRecord, wf *workflow.Workflow, latest map[string]runmodel.AttemptRecord) []string {
	els := engine.RollbackEligibility(ctx, gitrepo.New(), local.FrozenRunners(), run, wf)
	var out, trusted []string
	for _, t := range wf.Tasks {
		el, ok := els[t.ID]
		if !ok {
			continue
		}
		if a, ok := latest[t.ID]; ok && a.Eligible() != el.Eligible {
			// Decided when the attempt was created; never again.
			el.Eligible, el.Trusted = a.Eligible(), a.Eligible() && !wf.Sandbox
			if !el.Eligible {
				el.Missing = "its latest attempt was not created rollback-eligible"
			}
		}
		if !el.Eligible {
			out = append(out, fmt.Sprintf("Rollback: %s: an interrupted attempt is not rolled back: %s", t.ID, el.Missing))
			continue
		}
		out = append(out, fmt.Sprintf("Rollback: %s: an interrupted attempt is rolled back on resume", t.ID))
		if el.Trusted {
			runner := el.Runner
			if runner == "" {
				runner = t.Config[workflow.ConfigRunner]
			}
			trusted = append(trusted, fmt.Sprintf("Sandbox:  runner %s of %s confines itself (trusted, not checked by gogol)", runner, t.ID))
		}
	}
	return append(out, trusted...)
}
