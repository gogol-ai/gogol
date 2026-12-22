package sqlite

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// eligibleStart starts a rollback-eligible attempt of task.
func eligibleStart(run, task string, from runmodel.TaskState, rollbackFrom int) runmodel.Transition {
	return runmodel.Transition{RunID: run, TaskID: task, From: from, To: runmodel.Running, Event: "task.running",
		At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e", RollbackEligible: true, RollbackFrom: rollbackFrom}}
}

func intentRecord(n int) runmodel.RollbackRecord {
	return runmodel.RollbackRecord{Cause: runmodel.RollbackCauseInterrupted, RolledBackAttempt: n, BaseAttempt: n,
		BaseTreeSHA256: "base", ObservedHead: "c1",
		Checkpoint: &runmodel.Checkpoint{Branch: "gogol/r", Head: "c1", HEAD: "refs/heads/gogol/r"}}
}

func events(t *testing.T, s *Store, run, typ string) []runmodel.EventRecord {
	t.Helper()
	evs, err := s.Events(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	var out []runmodel.EventRecord
	for _, e := range evs {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// Eligibility is stored with the attempt's start; an attempt that is not
// eligible reads as nil, as one of an older binary does.
func TestRollbackEligibleStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	if _, err := s.Transition(ctx, eligibleStart("r", "a", runmodel.Pending, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, start("r", "b")); err != nil {
		t.Fatal(err)
	}
	a, _ := s.Attempts(ctx, "r", "a")
	b, _ := s.Attempts(ctx, "r", "b")
	if !a[0].Eligible() || b[0].RollbackEligible != nil || b[0].Eligible() {
		t.Fatalf("a = %v, b = %v", a[0].RollbackEligible, b[0].RollbackEligible)
	}
	if ev := events(t, s, "r", "task.running"); !strings.Contains(ev[0].Payload, `"rollback_eligible":true`) {
		t.Fatalf("start event = %s", ev[0].Payload)
	}
}

// The intent is written with the interruption, after its event, and its
// sequence number completes the record; one outcome per intent; the loop
// rollback the attempt started with is kept apart.
func TestInterruptedRollbackRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	// Attempt 1 fails and attempt 2 starts with a loop rollback of it.
	if _, err := s.Transition(ctx, eligibleStart("r", "a", runmodel.Pending, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.RetryWaiting, Event: "task.retry_waiting",
		At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, eligibleStart("r", "a", runmodel.RetryWaiting, 1)); err != nil {
		t.Fatal(err)
	}
	loop := &runmodel.RollbackRecord{RolledBackAttempt: 1, BaseAttempt: 1, BaseTreeSHA256: "start", TreeAfter: "start"}
	rec := intentRecord(2)
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Interrupted, Event: "task.interrupted",
		At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 2, Outcome: executor.OutcomeUnknown, Rollback: loop, InterruptedRollback: &rec}}); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.Events(ctx, "r")
	last, prev := evs[len(evs)-1], evs[len(evs)-2]
	if prev.Type != "task.interrupted" || last.Type != runmodel.EventRollbackIntent {
		t.Fatalf("events end with %s, %s", prev.Type, last.Type)
	}
	atts, _ := s.Attempts(ctx, "r", "a")
	got := atts[1].InterruptedRollback
	if got == nil || got.IntentSeq != last.Seq || got.Checkpoint.Head != "c1" || atts[1].Rollback.BaseAttempt != 1 {
		t.Fatalf("attempt 2 = %+v / %+v", got, atts[1].Rollback)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(last.Payload), &m)
	if m["checkpoint_head"] != "c1" || m["attempt"] != float64(2) {
		t.Fatalf("intent = %v", m)
	}
	// A second intent is refused.
	if _, err := s.RecordRollbackIntent(ctx, "r", "a", 2, intentRecord(2), time.Now()); err == nil {
		t.Fatal("second intent stored")
	}
	done := *got
	done.Outcome, done.TreeAfter, done.IntentSeq = runmodel.RollbackDone, "base", 0
	out := &runmodel.RollbackOutcome{N: 2, Event: runmodel.EventRolledBack, Record: done, Detail: map[string]any{"tree_after": "base"}}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Interrupted, To: runmodel.Pending, Event: "task.pending",
		At: time.Now(), Attempts: runmodel.AttemptChanges{RollbackOutcome: out}}); err != nil {
		t.Fatal(err)
	}
	atts, _ = s.Attempts(ctx, "r", "a")
	if r := atts[1].InterruptedRollback; r.Outcome != runmodel.RollbackDone || r.IntentSeq != last.Seq || r.TreeAfter != "base" ||
		atts[1].Rollback.TreeAfter != "start" {
		t.Fatalf("after outcome = %+v / %+v", r, atts[1].Rollback)
	}
	rb := events(t, s, "r", runmodel.EventRolledBack)
	if len(rb) != 1 || !strings.Contains(rb[0].Payload, `"cause":"interrupted"`) || !strings.Contains(rb[0].Payload, `"intent_seq":`) {
		t.Fatalf("rolled_back = %+v", rb)
	}
	// A second outcome for the intent is refused, changing nothing.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Pending, To: runmodel.Failed, Event: "task.failed",
		At: time.Now(), Attempts: runmodel.AttemptChanges{RollbackOutcome: &runmodel.RollbackOutcome{N: 2, Event: runmodel.EventRollbackAbandoned,
			Record: runmodel.RollbackRecord{Outcome: runmodel.RollbackAbandonedOutcome}}}}); err == nil {
		t.Fatal("second outcome stored")
	}
	if tr, _ := s.TaskRuns(ctx, "r"); tr[0].State != runmodel.Pending {
		t.Fatalf("state = %s", tr[0].State)
	}
	verifyChain(t, s, "r")
}

// Without an intent only an abandonment is an outcome; a branch put back
// gets its intent without a transition.
func TestRollbackOutcomeWithoutIntent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	for _, id := range []string{"a", "b"} {
		if _, err := s.Transition(ctx, eligibleStart("r", id, runmodel.Pending, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: id, From: runmodel.Running, To: runmodel.Interrupted, Event: "task.interrupted",
			At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeUnknown, ErrorClass: executor.ClassBranchMoved}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Interrupted, To: runmodel.Pending, Event: "task.pending",
		At: time.Now(), Attempts: runmodel.AttemptChanges{RollbackOutcome: &runmodel.RollbackOutcome{N: 1, Event: runmodel.EventRolledBack,
			Record: runmodel.RollbackRecord{Outcome: runmodel.RollbackDone}}}}); err == nil {
		t.Fatal("completion without intent stored")
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Interrupted, To: runmodel.Failed, Event: "task.failed",
		At: time.Now(), Attempts: runmodel.AttemptChanges{RollbackOutcome: &runmodel.RollbackOutcome{N: 1, Event: runmodel.EventRollbackAbandoned,
			Record: runmodel.RollbackRecord{Cause: runmodel.RollbackCauseInterrupted, Outcome: runmodel.RollbackAbandonedOutcome, CurrentHead: "c2"}}}}); err != nil {
		t.Fatal(err)
	}
	if ab := events(t, s, "r", runmodel.EventRollbackAbandoned); len(ab) != 1 || !strings.Contains(ab[0].Payload, `"intent_seq":0`) {
		t.Fatalf("abandoned = %+v", ab)
	}
	seq, err := s.RecordRollbackIntent(ctx, "r", "b", 1, intentRecord(1), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	atts, _ := s.Attempts(ctx, "r", "b")
	if atts[0].InterruptedRollback.IntentSeq != seq {
		t.Fatalf("intent seq %d, record %+v", seq, atts[0].InterruptedRollback)
	}
	if tr, _ := s.TaskRuns(ctx, "r"); tr[1].State != runmodel.Interrupted {
		t.Fatalf("b = %s", tr[1].State)
	}
	verifyChain(t, s, "r")
}

// A binary that knows migrations up to 30 refuses a database this binary
// has used (no older binary retries a task a pending rollback has
// not restored).
func TestOlderBinaryRefusesMigration31(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	var v int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != 31 {
		t.Fatalf("version %d %v", v, err)
	}
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:30]
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 31 is newer than this binary supports (30)") {
		t.Fatalf("err = %v", err)
	}
}
