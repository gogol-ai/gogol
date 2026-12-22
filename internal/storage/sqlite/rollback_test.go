package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Rollback records (migration 23).

// Attempts stored before migration 23 read as having no rollback, and the
// run can go on after it.
func TestRollbackMigrationFrom22(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 22)
	newRun(t, s, "old", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 22 -> 23
	atts, err := s.Attempts(ctx, "old", "a")
	if err != nil || len(atts) != 1 || atts[0].RollbackFrom != 0 || atts[0].Rollback != nil {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed}}); err != nil {
		t.Fatal(err)
	}
}

// The attempt that rolls back names the attempt it rolls back in its start,
// and the rollback's result in its end; both events say so.
func TestRollbackStoredWithAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "fix")
	steps := []runmodel.Transition{
		{From: runmodel.Pending, To: runmodel.Running, Event: "task.running", StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}},
		{From: runmodel.Running, To: runmodel.RetryWaiting, Event: "task.iteration",
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, ErrorClass: executor.ClassUnmet}},
		{From: runmodel.RetryWaiting, To: runmodel.Running, Event: "task.running",
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e", Iteration: 2, RollbackFrom: 1}},
	}
	for _, tr := range steps {
		tr.RunID, tr.TaskID, tr.At = "r", "fix", time.Now()
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	atts, _ := s.Attempts(ctx, "r", "fix")
	if atts[1].RollbackFrom != 1 || atts[1].Rollback != nil || atts[0].RollbackFrom != 0 {
		t.Fatalf("started attempts: %+v", atts)
	}
	between := 0
	rec := &runmodel.RollbackRecord{RolledBackAttempt: 1, BaseAttempt: 1, BaseTreeSHA256: "b", TreeBefore: "x", TreeAfter: "b",
		Paths: 5, Restored: 2, Removed: 3, DirsRemoved: 1, BetweenChanged: &between, Patch: "p", Changes: "c", PatchBytes: 42,
		Errors: []runmodel.RollbackError{{Path: "a.go", Error: "boom"}}}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "fix", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 2, Outcome: executor.OutcomeSucceeded,
			ErrorClass: executor.ClassUnmet, Rollback: rec}}); err != nil {
		t.Fatal(err)
	}
	atts, _ = s.Attempts(ctx, "r", "fix")
	got := atts[1].Rollback
	if got == nil || got.RolledBackAttempt != 1 || got.TreeAfter != "b" || got.Restored != 2 || got.Removed != 3 ||
		got.BetweenChanged == nil || *got.BetweenChanged != 0 || got.PatchBytes != 42 || len(got.Errors) != 1 || got.Errors[0].Path != "a.go" {
		t.Fatalf("rollback = %+v", got)
	}
	evs, _ := s.Events(ctx, "r")
	if p := evs[len(evs)-2].Payload; !strings.Contains(p, `"rollback_from":1`) {
		t.Errorf("start event lacks rollback_from: %s", p)
	}
	if p := evs[len(evs)-1].Payload; !strings.Contains(p, `"rollback":{`) || !strings.Contains(p, `"restored":2`) || !strings.Contains(p, `"errors":1`) {
		t.Errorf("end event lacks the rollback: %s", p)
	}
}

// A binary that knows one migration fewer refuses the migrated database.
func TestOlderBinaryRefusesMigration23(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:22]
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE version > 23`); err != nil {
		t.Fatal(err)
	}
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 23 is newer than this binary supports (22)") {
		t.Fatalf("err = %v", err)
	}
}

// A task event is chained into the run's journal, carries its task, and
// needs the task to exist; concurrent appends keep the chain whole.
func TestAppendTaskEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "fix", "other")
	if err := s.AppendTaskEvent(ctx, "r", "fix", runmodel.EventRolledBack, map[string]any{"attempt": 2}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTaskEvent(ctx, "r", "nope", runmodel.EventRolledBack, nil, time.Now()); !errors.Is(err, runmodel.ErrNotFound) {
		t.Errorf("unknown task: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 10 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- s.AppendTaskEvent(ctx, "r", "fix", runmodel.EventRolledBack, map[string]any{"attempt": i}, time.Now())
		}()
		go func() {
			defer wg.Done()
			errs <- s.AppendRunEvent(ctx, "r", "run.note", map[string]any{"n": i}, time.Now())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if r := verifyChain(t, s, "r"); !r.OK() {
		t.Fatalf("report = %+v", r)
	}
	evs, _ := s.Events(ctx, "r")
	n := 0
	for _, ev := range evs {
		if ev.Type == runmodel.EventRolledBack {
			n++
			if ev.TaskID != "fix" || ev.Hash == "" {
				t.Errorf("event = %+v", ev)
			}
		}
	}
	if n != 11 {
		t.Errorf("%d rolled_back events, want 11", n)
	}

}
