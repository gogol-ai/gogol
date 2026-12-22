package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestReadStatusUsesOneSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	reader, writer := open(t, path), open(t, path)
	newRun(t, writer, "run", "a")
	now := time.Now()
	if _, err := writer.Transition(ctx, runmodel.Transition{
		RunID: "run", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: now, StartAttempt: &runmodel.AttemptStart{},
	}); err != nil {
		t.Fatal(err)
	}
	events, _, head, err := writer.JournalSummary(ctx, "run")
	if err != nil || head == "" {
		t.Fatalf("initial journal: %d %q %v", events, head, err)
	}

	before, err := reader.readStatus(ctx, "run", func() {
		_, err := writer.Transition(ctx, runmodel.Transition{
			RunID: "run", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded", At: now,
			FinishAttempt: &runmodel.AttemptFinish{
				N: 1, Outcome: executor.OutcomeSucceeded,
				Checks: []runmodel.CheckRecord{{N: 1, Name: "test", Outcome: executor.OutcomeSucceeded, StartedAt: now, FinishedAt: now}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Tasks) != 1 {
		t.Fatalf("before tasks: %+v", before.Tasks)
	}
	old := before.Tasks[0]
	if old.Task.State != runmodel.Running || old.LastAttempt == nil || old.LastAttempt.Outcome != "" || len(old.Checks) != 0 ||
		before.JournalHead != head || before.JournalEvents != events {
		t.Fatalf("mixed snapshot: task %+v, attempt %+v, journal %d %q", old, old.LastAttempt, before.JournalEvents, before.JournalHead)
	}

	after, err := reader.ReadStatus(ctx, "run")
	if err != nil || len(after.Tasks) != 1 {
		t.Fatalf("after: %+v, %v", after, err)
	}
	finished := after.Tasks[0]
	if finished.Task.State != runmodel.Succeeded || finished.LastAttempt == nil || finished.LastAttempt.Outcome != executor.OutcomeSucceeded ||
		len(finished.Checks) != 1 || finished.Checks[0].Name != "test" ||
		after.JournalHead == head || after.JournalHead == "" || after.JournalEvents != events+1 {
		t.Fatalf("committed snapshot: task %+v, attempt %+v, journal %d %q", finished, finished.LastAttempt, after.JournalEvents, after.JournalHead)
	}
}
