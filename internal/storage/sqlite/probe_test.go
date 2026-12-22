package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Probe records (migration 28).

func interrupted(t *testing.T, s *Store, run, task string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Transition(ctx, start(run, task)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: run, TaskID: task, From: runmodel.Running, To: runmodel.Interrupted,
		Event: "task.interrupted", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeUnknown, Error: "interrupted"}}); err != nil {
		t.Fatal(err)
	}
}

func probeRecord(id, result string, exit int) runmodel.ProbeRecord {
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	return runmodel.ProbeRecord{ID: id, Command: "test -f marker", Result: result, ExitCode: &exit,
		StartedAt: at, FinishedAt: at.Add(time.Second), StdoutPath: "logs/p." + id + ".out", StderrPath: "logs/p." + id + ".err"}
}

// A state directory at the previous schema migrates; attempts stored before
// read as never probed and as not known not to have started, and the run
// goes on.
func TestProbeMigrationFrom27(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 27)
	newRun(t, s, "old", "a")
	if _, err := s.Transition(ctx, start("old", "a")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 27 -> 28
	var v int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("schema version %d, err %v", v, err)
	}
	for _, read := range []func() ([]runmodel.AttemptRecord, error){
		func() ([]runmodel.AttemptRecord, error) { return s.Attempts(ctx, "old", "a") },
		func() ([]runmodel.AttemptRecord, error) { return s.OpenAttempts(ctx, "old") },
	} {
		atts, err := read()
		if err != nil || len(atts) != 1 || atts[0].Probe != nil || atts[0].NotStarted {
			t.Fatalf("old attempt: %+v, %v", atts, err)
		}
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Running, To: runmodel.Interrupted,
		Event: "task.interrupted", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeUnknown}}); err != nil {
		t.Fatal(err)
	}
}

// A binary that knows one migration fewer refuses the migrated database.
func TestOlderBinaryRefusesMigration28(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:27]
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE version > 28`); err != nil {
		t.Fatal(err)
	}
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 28 is newer than this binary supports (27)") {
		t.Fatalf("err = %v", err)
	}
}

// An attempt's finish stores that its program did not run.
func TestNotStartedStoredWithFinish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	for _, c := range []struct {
		task string
		not  bool
	}{{"a", true}, {"b", false}} {
		if _, err := s.Transition(ctx, start("r", c.task)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: c.task, From: runmodel.Running, To: runmodel.Cancelled,
			Event: "task.cancelled", At: time.Now(),
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeCancelled, NotStarted: c.not}}); err != nil {
			t.Fatal(err)
		}
		atts, err := s.Attempts(ctx, "r", c.task)
		if err != nil || len(atts) != 1 || atts[0].NotStarted != c.not || atts[0].Outcome != executor.OutcomeCancelled {
			t.Fatalf("task %s: %+v, %v", c.task, atts, err)
		}
	}
}

// An adoption stores the state, the probe record and the event together,
// and gives the attempt no anchor; a failure after the event leaves none of
// them.
func TestAdoptionStoredAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "publish")
	interrupted(t, s, "r", "publish")
	rec := probeRecord("aa", runmodel.ProbeDone, 0)
	adopt := runmodel.Transition{RunID: "r", TaskID: "publish", From: runmodel.Interrupted, To: runmodel.Succeeded,
		Event: runmodel.EventAdopted, At: time.Now(), Attempts: runmodel.AttemptChanges{Probe: &runmodel.AttemptProbe{N: 1, Record: rec}},
		Detail: map[string]any{"attempt": 1, "reason": "done_if", "probe": rec.Payload()}}

	if _, err := s.db.Exec(`CREATE TRIGGER boom AFTER INSERT ON execution_events BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	events := eventCount(t, s, "r")
	if _, err := s.Transition(ctx, adopt); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("injected failure: %v", err)
	}
	recs, _ := s.TaskRuns(ctx, "r")
	atts, _ := s.Attempts(ctx, "r", "publish")
	if recs[0].State != runmodel.Interrupted || atts[0].Probe != nil || eventCount(t, s, "r") != events {
		t.Fatalf("a failed adoption left something: state %s, probe %+v", recs[0].State, atts[0].Probe)
	}
	if _, err := s.db.Exec(`DROP TRIGGER boom`); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Transition(ctx, adopt); err != nil {
		t.Fatal(err)
	}
	recs, _ = s.TaskRuns(ctx, "r")
	atts, _ = s.Attempts(ctx, "r", "publish")
	a := atts[0]
	if recs[0].State != runmodel.Succeeded || recs[0].Attempts != 1 || a.Outcome != executor.OutcomeUnknown || a.Error != "interrupted" {
		t.Fatalf("adopted: task %+v attempt %+v", recs[0], a)
	}
	if a.Probe == nil || a.Probe.ID != "aa" || a.Probe.Result != runmodel.ProbeDone || a.Probe.ExitCode == nil || *a.Probe.ExitCode != 0 ||
		a.Probe.Command != rec.Command || !a.Probe.StartedAt.Equal(rec.StartedAt) || a.Probe.StdoutPath != rec.StdoutPath || a.Probe.RetryGranted {
		t.Fatalf("probe record = %+v", a.Probe)
	}
	if a.TreeSHA256 != "" || a.CommitSHA != "" {
		t.Errorf("an adopted attempt has an anchor: tree %q commit %q", a.TreeSHA256, a.CommitSHA)
	}
	var tree, commit any
	if err := s.db.QueryRow(`SELECT tree_sha256, commit_sha FROM task_attempts WHERE run_id = 'r'`).Scan(&tree, &commit); err != nil || tree != nil || commit != nil {
		t.Errorf("anchor columns: %v %v, %v", tree, commit, err)
	}
	evs, _ := s.Events(ctx, "r")
	last := evs[len(evs)-1]
	if last.Type != runmodel.EventAdopted || last.TaskID != "publish" || !strings.Contains(last.Payload, `"result":"done"`) ||
		!strings.Contains(last.Payload, `"id":"aa"`) || strings.Contains(last.Payload, "tree_sha256") {
		t.Errorf("event = %s %s", last.Type, last.Payload)
	}
	verifyChain(t, s, "r")
	// A transition the table does not have is still refused.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "publish", From: runmodel.Succeeded, To: runmodel.Interrupted,
		Event: "task.interrupted", At: time.Now()}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("succeeded -> interrupted: %v", err)
	}
}

// RecordProbe changes the attempt's record and the journal, never the task.
func TestRecordProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "publish")
	interrupted(t, s, "r", "publish")
	before, _ := s.TaskRuns(ctx, "r")
	first := probeRecord("aa", runmodel.ProbeUndetermined, 127)
	first.Error = "exit 127"
	second := probeRecord("bb", runmodel.ProbeNotDone, 1)
	for _, rec := range []runmodel.ProbeRecord{first, second} {
		if err := s.RecordProbe(ctx, "r", "publish", runmodel.AttemptProbe{N: 1, Record: rec},
			map[string]any{"attempt": 1, "probe": rec.Payload()}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := s.TaskRuns(ctx, "r")
	if len(after) != 1 || after[0].State != runmodel.Interrupted || after[0].Attempts != before[0].Attempts ||
		after[0].MaxAttempts != nil || after[0].NextRetryAt != nil {
		t.Fatalf("task row changed: %+v -> %+v", before, after)
	}
	atts, _ := s.Attempts(ctx, "r", "publish")
	if p := atts[0].Probe; p == nil || p.ID != "bb" || p.Result != runmodel.ProbeNotDone || p.Error != "" {
		t.Fatalf("stored record = %+v", atts[0].Probe)
	}
	evs, _ := s.Events(ctx, "r")
	var probed []runmodel.EventRecord
	for _, e := range evs {
		if e.Type == runmodel.EventProbed {
			probed = append(probed, e)
		}
	}
	if len(probed) != 2 || !strings.Contains(probed[0].Payload, `"id":"aa"`) || !strings.Contains(probed[0].Payload, `"error":"exit 127"`) ||
		!strings.Contains(probed[1].Payload, `"id":"bb"`) || probed[1].TaskID != "publish" {
		t.Fatalf("task.probed events = %+v", probed)
	}
	verifyChain(t, s, "r")
	// Only a finished attempt carries a record.
	if err := s.RecordProbe(ctx, "r", "publish", runmodel.AttemptProbe{N: 2, Record: second}, nil, time.Now()); err == nil {
		t.Error("a probe of an attempt that does not exist was stored")
	}
}

// The grant of a retry and its lapse are stored with their transitions.
func TestProbeGrantStoredWithTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "publish")
	interrupted(t, s, "r", "publish")
	rec := probeRecord("aa", runmodel.ProbeNotDone, 1)
	if err := s.RecordProbe(ctx, "r", "publish", runmodel.AttemptProbe{N: 1, Record: rec}, map[string]any{"attempt": 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	granted := rec
	granted.RetryGranted = true
	steps := []struct {
		from, to runmodel.TaskState
		event    string
		rec      runmodel.ProbeRecord
		detail   map[string]any
	}{
		{runmodel.Interrupted, runmodel.Pending, "task.pending", granted, map[string]any{"reason": "retry_safe", "after_probe": "aa"}},
		{runmodel.Pending, runmodel.Interrupted, "task.interrupted", rec, map[string]any{"reason": "probed_retry_not_started"}},
		{runmodel.Interrupted, runmodel.Pending, "task.pending", granted, nil},
		{runmodel.Pending, runmodel.Cancelled, "task.cancelled", granted, nil},
		{runmodel.Cancelled, runmodel.Interrupted, "task.interrupted", rec, nil},
		{runmodel.Interrupted, runmodel.Pending, "task.pending", granted, nil},
		{runmodel.Pending, runmodel.Blocked, "task.blocked", granted, nil},
		{runmodel.Blocked, runmodel.Interrupted, "task.interrupted", rec, nil},
	}
	for i, st := range steps {
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "publish", From: st.from, To: st.to, Event: st.event,
			At: time.Now(), Detail: st.detail, Attempts: runmodel.AttemptChanges{Probe: &runmodel.AttemptProbe{N: 1, Record: st.rec}}}); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		atts, _ := s.Attempts(ctx, "r", "publish")
		if len(atts) != 1 || atts[0].Probe == nil || atts[0].Probe.RetryGranted != st.rec.RetryGranted {
			t.Fatalf("step %d: attempts %+v", i, atts)
		}
	}
	evs, _ := s.Events(ctx, "r")
	found := false
	for _, e := range evs {
		found = found || (e.Type == "task.interrupted" && strings.Contains(e.Payload, `"reason":"probed_retry_not_started"`))
	}
	if !found {
		t.Error("no task.interrupted event with reason probed_retry_not_started")
	}
	verifyChain(t, s, "r")
}
