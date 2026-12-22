//go:build unix

package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// storedRun records a run with tasks a and b in a new state database: a
// has a finished attempt, b none yet.
func storedRun(t *testing.T) (path string, s *sqlite.Store) {
	t.Helper()
	ctx := context.Background()
	path = filepath.Join(t.TempDir(), "state.db")
	s, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	snap, _ := json.Marshal(workflow.Workflow{Name: "g", Tasks: []workflow.Task{shell("a"), shell("b")}})
	if err := s.CreateRun(ctx, runmodel.NewRun{ID: "r1", Name: "g", Snapshot: snap, SHA256: "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e", TaskIDs: []string{"a", "b"}, At: at(0)}); err != nil {
		t.Fatal(err)
	}
	recordAttempt(t, s, "a", at(1), at(2))
	return path, s
}

func recordAttempt(t *testing.T, s *sqlite.Store, task string, start, end time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: task, From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: start, StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: task, From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: end, FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded}}); err != nil {
		t.Fatal(err)
	}
}

func export(t *testing.T, s *sqlite.Store) []byte {
	t.Helper()
	var r *Run
	if err := s.ReadSnapshot(context.Background(), func(v *sqlite.Store) error {
		var err error
		r, err = Gather(context.Background(), v, "r1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tr := Build(r, "test")
	checkInvariants(t, r, tr)
	if r.Chain.Break != nil || !r.Chain.OK() {
		t.Errorf("chain of a stored run: %+v", r.Chain)
	}
	return mustEncode(t, tr)
}

// An attempt recorded by another process between the task and journal
// reads is wholly out of the export made meanwhile and wholly in the next.
func TestGatherOneSnapshot(t *testing.T) {
	path, s := storedRun(t)
	before := export(t, s)
	called := false
	gatherRead = func(string) {
		called = true
		other, err := sqlite.Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		recordAttempt(t, other, "b", at(3), at(4))
	}
	t.Cleanup(func() { gatherRead = nil })
	during := export(t, s)
	gatherRead = nil
	if !called || !bytes.Equal(before, during) {
		t.Errorf("a write during the export changed it (hook called: %v)", called)
	}
	after := export(t, s)
	if bytes.Equal(after, before) || !bytes.Contains(after, []byte(`"stringValue": "b"`)) {
		t.Errorf("the next export lacks the attempt:\n%s", after)
	}
}

func TestGatherUnknownRun(t *testing.T) {
	_, s := storedRun(t)
	if _, err := Gather(context.Background(), s, "nope"); !errors.Is(err, runmodel.ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
}
