//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// runList is the JSON of gogol list --json and of the console's run list
// (schema version 1).
type runList struct {
	SchemaVersion int          `json:"schema_version"`
	Runs          []runSummary `json:"runs"`
}

// runSummary is one run of a list: what list shows, and how many of its
// tasks wait for a person.
type runSummary struct {
	RunID              string             `json:"run_id"`
	Workflow           string             `json:"workflow"`
	Status             runmodel.RunStatus `json:"status"`
	Landed             string             `json:"landed,omitempty"`
	GateOverridden     bool               `json:"gate_overridden,omitempty"`
	Replayed           bool               `json:"replayed"`
	StartedAt          time.Time          `json:"started_at"`
	FinishedAt         *time.Time         `json:"finished_at,omitempty"`
	OrchestratorActive *bool              `json:"orchestrator_active,omitempty"`
	Waiting            int                `json:"waiting"`
}

// buildRunList lists the runs of the store, newest first, keeping those
// with status want ("" keeps all; the values of listStatuses, checked by
// the caller).
func buildRunList(ctx context.Context, s runReader, stateDir, want string) (runList, error) {
	out := runList{SchemaVersion: 1, Runs: []runSummary{}}
	runs, err := s.ListRuns(ctx)
	if err != nil {
		return out, err
	}
	for _, r := range runs {
		if want != "" && !matchesStatus(ctx, s, r, want) {
			continue
		}
		sum := runSummary{
			RunID: r.ID, Workflow: r.Name, Status: r.Status, Replayed: r.Replay != nil,
			StartedAt: r.CreatedAt, FinishedAt: r.FinishedAt,
		}
		if l, ok := landedOf(ctx, s, r); ok {
			sum.Landed = l.Mode
			sum.GateOverridden = l.Gate != nil && l.Gate.Overridden
		}
		if r.Status == runmodel.RunRunning {
			sum.OrchestratorActive = new(rundir.IsOwned(stateDir, r.ID))
		}
		tasks, err := s.TaskRuns(ctx, r.ID)
		if err != nil {
			return out, err
		}
		for _, t := range tasks {
			if t.State == runmodel.NeedsHuman || t.State == runmodel.Interrupted {
				sum.Waiting++
			}
		}
		out.Runs = append(out.Runs, sum)
	}
	return out, nil
}

// printRunListJSON writes the run list as one JSON object.
func (e *env) printRunListJSON(ctx context.Context, s runReader, stateDir, want string) int {
	var list runList
	if s == nil {
		list = runList{SchemaVersion: 1, Runs: []runSummary{}}
	} else {
		var err error
		if list, err = buildRunList(ctx, s, stateDir, want); err != nil {
			return e.fail("%v", err)
		}
	}
	if err := json.NewEncoder(e.stdout).Encode(list); err != nil {
		return e.fail("write JSON list: %v", err)
	}
	return ExitOK
}
