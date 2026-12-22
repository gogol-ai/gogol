package engine

import (
	"context"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Eligibility: an agent attempt that was interrupted before
// it was judged is undone and repeated by resume only for tasks whose tree
// gogol owns. Whether an attempt qualifies is decided when it is created,
// from the run's stored settings, the workflow snapshot and the
// repository, and stored with it; resume never decides again.

// Eligibility is whether a task's attempts are rollback-eligible in a run,
// and if not, the first missing condition. Trusted is set when the task's
// runner confining itself (own_sandbox) is what stands in for gogol's
// sandbox: its confinement is trusted, not checked by gogol.
type Eligibility struct {
	Eligible bool
	Missing  string
	Trusted  bool
	Runner   string
}

// rollbackEligible decides, condition by condition and the ref store last,
// whether an attempt of t is rollback-eligible. spec is what is
// known of the task's runner from the snapshot (nil when it cannot be
// read), refFormat the repository's ref store ("" when unknown).
func rollbackEligible(run runmodel.RunRecord, wf *workflow.Workflow, t workflow.Task, spec *RunnerFacts, refFormat string) Eligibility {
	el := Eligibility{}
	if spec != nil {
		el.Runner = spec.Name
	}
	switch {
	case !t.Caps().Rollback:
		el.Missing = "it is not an agent task"
	case run.Worktree == nil:
		el.Missing = "the run has no worktree"
	case spec == nil:
		el.Missing = "its runner cannot be read from the run's workflow"
	case !wf.Sandbox && !spec.OwnSandbox:
		el.Missing = "the run has no sandbox and its runner does not confine itself (own_sandbox)"
	case !t.Exclusive() && !t.Lane():
		el.Missing = "it does not run alone: it is neither guarded, reviewed, rolling back nor a lane"
	case !t.RetrySafe:
		el.Missing = "it is not retry_safe"
	case refFormat != "files":
		if refFormat == "" {
			el.Missing = "the repository's ref store could not be read"
		} else {
			el.Missing = "the repository keeps its refs in " + refFormat + ", which gogol cannot lock"
		}
	default:
		el.Eligible = true
		el.Trusted = !wf.Sandbox && spec.OwnSandbox
	}
	return el
}

// runnerOf is what is known of a task's runner as frozen in the workflow
// snapshot, nil when it is not an agent task or the runner cannot be read.
func runnerOf(runners Runners, t workflow.Task) *RunnerFacts {
	if !t.Caps().Runner {
		return nil
	}
	f, ok := runners.Facts(t.Config)
	if !ok {
		return nil
	}
	return &f
}

// EligibilityRepository is what RollbackEligibility reads of the run's
// repository: its ref store.
type EligibilityRepository interface {
	RefFormat(ctx context.Context, root string) (string, error)
}

// refFormatOf is the ref store of the run's repository, "" when it has no
// worktree or git cannot say.
func refFormatOf(ctx context.Context, repo EligibilityRepository, run runmodel.RunRecord) string {
	if run.Worktree == nil {
		return ""
	}
	f, err := repo.RefFormat(ctx, run.Worktree.Root)
	if err != nil {
		return ""
	}
	return f
}

// RollbackEligibility reports, for each retry_safe agent task of the run,
// whether its attempts are rollback-eligible in it, for run
// and status. It decides as an attempt's creation does; what an attempt
// that exists was decided is stored with it. repo reads the run's
// repository, runners the tasks' frozen runners.
func RollbackEligibility(ctx context.Context, repo EligibilityRepository, runners Runners, run runmodel.RunRecord, wf *workflow.Workflow) map[string]Eligibility {
	out := map[string]Eligibility{}
	format := ""
	for _, t := range wf.Tasks {
		if !t.Caps().Rollback || !t.RetrySafe {
			continue
		}
		if format == "" {
			format = refFormatOf(ctx, repo, run)
		}
		out[t.ID] = rollbackEligible(run, wf, t, runnerOf(runners, t), format)
	}
	return out
}
