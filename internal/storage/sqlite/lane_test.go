package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func lane(run, task string, gen int, state runmodel.LaneState) *runmodel.LaneRecord {
	return &runmodel.LaneRecord{RunID: run, TaskID: task, Generation: gen, State: state,
		Path: "/state/worktrees/" + run + ".lanes/" + task + ".1", Branch: "gogol/lane/" + run + "/" + task + "/1", ExpectedTip: "tip0"}
}

func eventTypes(t *testing.T, s *Store, run string) []string {
	t.Helper()
	evs, err := s.Events(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

// A database at migration 28 migrates: an old run has no expected tree,
// no halt and no lanes.
func TestLaneMigrationFrom28(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 28)
	newRun(t, s, "old", "a")
	s.Close()
	s = open(t, path)
	r, err := s.GetRun(ctx, "old")
	if err != nil || r.ExpectedTree != nil || r.Halt != nil {
		t.Fatalf("old run: %+v, %v", r, err)
	}
	if ls, err := s.Lanes(ctx, "old"); err != nil || len(ls) != 0 {
		t.Fatalf("lanes: %+v, %v", ls, err)
	}
}

// A binary that knows only migrations up to 28 refuses a database at 29.
func TestOlderBinaryRefusesMigration29(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	rollback(t, s, 29)
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:28]
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 29 is newer than this binary supports (28)") {
		t.Fatalf("err = %v", err)
	}
}

// Every step stores its row and its events together, and the journal
// verifies.
func TestLaneStepsChained(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	at := time.Now()
	if _, err := s.Transition(ctx, start("r", "a")); err != nil {
		t.Fatal(err)
	}
	l := lane("r", "a", 1, runmodel.LaneReserved)
	steps := []runmodel.LaneStep{
		{RunID: "r", At: at, Lane: l, Events: []runmodel.StepEvent{{TaskID: "a", Type: runmodel.EventLaneReserved, Detail: map[string]any{"generation": 1}}}},
		{RunID: "r", At: at, Tree: &runmodel.ExpectedTree{TreeSHA256: "t0", Tip: "tip0"}},
	}
	for _, st := range steps {
		if _, err := s.RecordLaneStep(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	intended := *l
	intended.State = runmodel.LaneIntended
	intended.Attempt, intended.LaneTip, intended.MergeInto, intended.Candidate, intended.TreeSHA256 = 1, "lt", "tip0", "cand", "ct"
	code := 0
	intended.Checks = []runmodel.LaneCheck{{Name: "tests", Outcome: "passed", ExitCode: &code}}
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: at, Lane: &intended,
		Events: []runmodel.StepEvent{{TaskID: "a", Type: runmodel.EventLaneIntent, Detail: map[string]any{"candidate": "cand"}}}}); err != nil {
		t.Fatal(err)
	}
	ls, err := s.Lanes(ctx, "r")
	if err != nil || len(ls) != 1 || !reflect.DeepEqual(ls[0], intended) {
		t.Fatalf("lanes: %+v, %v", ls, err)
	}
	r, err := s.GetRun(ctx, "r")
	if err != nil || r.ExpectedTree == nil || *r.ExpectedTree != (runmodel.ExpectedTree{TreeSHA256: "t0", Tip: "tip0"}) {
		t.Fatalf("expected tree: %+v, %v", r.ExpectedTree, err)
	}
	if got := eventTypes(t, s, "r"); !reflect.DeepEqual(got[len(got)-3:], []string{runmodel.EventLaneReserved, runmodel.EventTreeExpected, runmodel.EventLaneIntent}) {
		t.Errorf("events: %v", got)
	}
	verifyChain(t, s, "r")
}

// A second open intent in the run is refused, with nothing written.
func TestOneOpenIntent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), Lane: lane("r", "a", 1, runmodel.LaneIntended)}); err != nil {
		t.Fatal(err)
	}
	before := eventCount(t, s, "r")
	_, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), Lane: lane("r", "b", 1, runmodel.LaneIntended),
		Events: []runmodel.StepEvent{{TaskID: "b", Type: runmodel.EventLaneIntent}}})
	if !errors.Is(err, ErrIntentOpen) {
		t.Fatalf("err = %v", err)
	}
	if n := eventCount(t, s, "r"); n != before {
		t.Errorf("events %d, want %d", n, before)
	}
	// Once the first is merged, the second may open.
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), Lane: lane("r", "a", 1, runmodel.LaneMerged)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), Lane: lane("r", "b", 1, runmodel.LaneIntended)}); err != nil {
		t.Fatal(err)
	}
}

// A conflict fails its task, closes its lane and halts the run in one
// transaction; a later halt keeps the first cause; a clear removes it.
func TestHaltWithItsCause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	for _, task := range []string{"a", "b"} {
		if _, err := s.Transition(ctx, start("r", task)); err != nil {
			t.Fatal(err)
		}
	}
	// The lane's attempt finished when its lane commit was made; the task
	// stays Running until its integration.
	if _, err := s.db.Exec(`UPDATE task_attempts SET outcome = 'succeeded' WHERE run_id = 'r'`); err != nil {
		t.Fatal(err)
	}
	fail := func(task string, reason string) runmodel.LaneStep {
		return runmodel.LaneStep{RunID: "r", At: time.Now(),
			Transition: &runmodel.Transition{RunID: "r", TaskID: task, From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: time.Now(),
				Attempts: runmodel.AttemptChanges{Class: &runmodel.AttemptClass{N: 1, Class: executor.ClassMergeConflict}}},
			Lane:   lane("r", task, 1, runmodel.LaneConflict),
			Events: []runmodel.StepEvent{{TaskID: task, Type: runmodel.EventLaneConflict}},
			Halt:   &runmodel.Halt{Reason: reason, Task: task},
		}
	}
	if _, err := s.RecordLaneStep(ctx, fail("a", runmodel.HaltMergeConflict)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordLaneStep(ctx, fail("b", runmodel.HaltRunTreeChanged)); err != nil {
		t.Fatal(err)
	}
	r, err := s.GetRun(ctx, "r")
	if err != nil || r.Halt == nil || r.Halt.Task != "a" || r.Halt.Reason != runmodel.HaltMergeConflict {
		t.Fatalf("halt: %+v, %v", r.Halt, err)
	}
	trs, _ := s.TaskRuns(ctx, "r")
	for _, tr := range trs {
		if tr.State != runmodel.Failed {
			t.Errorf("task %s: %s", tr.TaskID, tr.State)
		}
	}
	halted := 0
	for _, typ := range eventTypes(t, s, "r") {
		if typ == runmodel.EventHalted {
			halted++
		}
	}
	if halted != 1 {
		t.Errorf("run.halted %d times", halted)
	}
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), ClearHalt: true}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, "r"); r.Halt != nil {
		t.Errorf("halt not cleared: %+v", r.Halt)
	}
	if got := eventTypes(t, s, "r"); got[len(got)-1] != runmodel.EventHaltCleared {
		t.Errorf("events: %v", got)
	}
	verifyChain(t, s, "r")
}

// A step whose transition is refused writes nothing: not the lane, not the
// halt, not an event.
func TestLaneStepAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	before := eventCount(t, s, "r")
	_, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(),
		Transition: &runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: time.Now()},
		Lane:       lane("r", "a", 1, runmodel.LaneConflict),
		Events:     []runmodel.StepEvent{{TaskID: "a", Type: runmodel.EventLaneConflict}},
		Halt:       &runmodel.Halt{Reason: runmodel.HaltMergeConflict, Task: "a"},
	})
	if !errors.Is(err, runmodel.ErrStateConflict) {
		t.Fatalf("err = %v", err)
	}
	if n := eventCount(t, s, "r"); n != before {
		t.Errorf("events %d, want %d", n, before)
	}
	if ls, _ := s.Lanes(ctx, "r"); len(ls) != 0 {
		t.Errorf("lanes: %+v", ls)
	}
	if r, _ := s.GetRun(ctx, "r"); r.Halt != nil {
		t.Errorf("halt: %+v", r.Halt)
	}
}

// A ready lane finishes its attempt and keeps its task Running; without
// the lane's row Running -> Running is refused.
func TestReadyKeepsTaskRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	if _, err := s.Transition(ctx, start("r", "a")); err != nil {
		t.Fatal(err)
	}
	hold := &runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Running, Event: "task.lane_ready", At: time.Now(),
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded}}
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), Transition: hold}); err == nil {
		t.Fatal("Running -> Running without a lane was accepted")
	}
	if _, err := s.RecordLaneStep(ctx, runmodel.LaneStep{RunID: "r", At: time.Now(), Transition: hold, Lane: lane("r", "a", 1, runmodel.LaneReady),
		Events: []runmodel.StepEvent{{TaskID: "a", Type: runmodel.EventLaneReady}}}); err != nil {
		t.Fatal(err)
	}
	trs, _ := s.TaskRuns(ctx, "r")
	atts, _ := s.Attempts(ctx, "r", "a")
	if trs[0].State != runmodel.Running || len(atts) != 1 || atts[0].Outcome != executor.OutcomeSucceeded {
		t.Fatalf("task %s, attempts %+v", trs[0].State, atts)
	}
	if open, err := s.OpenAttempts(ctx, "r"); err != nil || len(open) != 0 {
		t.Fatalf("open attempts: %+v, %v", open, err)
	}
	verifyChain(t, s, "r")
}
