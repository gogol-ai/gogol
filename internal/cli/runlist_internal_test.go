//go:build unix

package cli

import (
	"context"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// fakeRuns is a runReader with no database: the methods a test does not
// set panic on the nil embedded interface.
type fakeRuns struct {
	runReader
	runs   []runmodel.RunRecord
	tasks  map[string][]runmodel.TaskRecord
	landed map[string]runmodel.EventRecord
}

func (f fakeRuns) ListRuns(context.Context) ([]runmodel.RunRecord, error) { return f.runs, nil }

func (f fakeRuns) TaskRuns(_ context.Context, runID string) ([]runmodel.TaskRecord, error) {
	return f.tasks[runID], nil
}

func (f fakeRuns) LastEvent(_ context.Context, runID, typ string) (runmodel.EventRecord, bool, error) {
	ev, ok := f.landed[runID]
	return ev, ok && typ == runmodel.EventLanded, nil
}

// The run list reads through runReader, so it is built without SQLite:
// a landed run shows its mode, waiting tasks are counted, and the status
// filter "landed" keeps only the landed run.
func TestBuildRunListWithoutDatabase(t *testing.T) {
	t.Parallel()
	wt := &runmodel.Worktree{Root: t.TempDir(), Branch: "gogol/b"}
	s := fakeRuns{
		runs: []runmodel.RunRecord{
			{ID: "a", Name: "wf", Status: runmodel.RunSucceeded, Worktree: wt},
			{ID: "b", Name: "wf", Status: runmodel.RunNeedsHuman},
		},
		tasks: map[string][]runmodel.TaskRecord{
			"b": {{TaskID: "x", State: runmodel.NeedsHuman}, {TaskID: "y", State: runmodel.Succeeded}},
		},
		landed: map[string]runmodel.EventRecord{"a": {Type: runmodel.EventLanded, Payload: `{"mode":"squash"}`}},
	}
	ctx := context.Background()
	all, err := buildRunList(ctx, s, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Runs) != 2 || all.Runs[0].Landed != runmodel.LandModeSquash || all.Runs[1].Waiting != 1 {
		t.Fatalf("list = %+v", all.Runs)
	}
	landed, err := buildRunList(ctx, s, t.TempDir(), "landed")
	if err != nil {
		t.Fatal(err)
	}
	if len(landed.Runs) != 1 || landed.Runs[0].RunID != "a" {
		t.Fatalf("landed = %+v", landed.Runs)
	}
}
