package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newRun(t *testing.T, s *Store, id string, tasks ...string) {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workflow_runs') WHERE name = 'run_commits'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		// A database rolled back below migration 20: the run as an older
		// build stored it.
		q := []string{
			`INSERT OR IGNORE INTO workflow_snapshots(sha256, definition) VALUES ('abc', '{}')`,
			`INSERT INTO workflow_runs(id, workflow_name, snapshot_id, workdir, status, created_at)
			 SELECT '` + id + `', 'wf', id, '/tmp', 'running', '2026-01-01T00:00:00Z' FROM workflow_snapshots WHERE sha256 = 'abc'`,
		}
		for _, task := range tasks {
			q = append(q, `INSERT INTO task_runs(run_id, task_id, state) VALUES ('`+id+`', '`+task+`', 'pending')`)
		}
		for _, stmt := range q {
			if _, err := s.db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workflow_runs') WHERE name = 'replay'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		// Rolled back below migration 25: CreateRun writes the column, which
		// an older build did not have; it holds NULL for a real run, so the
		// row is the same once the column is dropped again.
		if _, err := s.db.Exec(`ALTER TABLE workflow_runs ADD COLUMN replay TEXT`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := s.db.Exec(`ALTER TABLE workflow_runs DROP COLUMN replay`); err != nil {
				t.Fatal(err)
			}
		}()
	}
	err := s.CreateRun(context.Background(), runmodel.NewRun{
		ID: id, Name: "wf", WorkDir: "/tmp", Snapshot: []byte(`{}`), SHA256: "abc", TaskIDs: tasks, At: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenPragmasAndMigrations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sub", "state.db")
	s := open(t, path)
	ctx := context.Background()

	var fk int
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d, %v", fk, err)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v", mode, err)
	}
	var sync int
	if err := s.db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync); err != nil || sync != 2 {
		t.Errorf("synchronous = %d (want 2=FULL), %v", sync, err)
	}
	s.Close()

	// Reopening must not reapply migrations.
	s2 := open(t, path)
	var n int
	if err := s2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(migrations) {
		t.Errorf("schema_migrations rows = %d, %v", n, err)
	}
}

func TestForeignKeysEnforced(t *testing.T) {
	t.Parallel()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	_, err := s.db.Exec(`INSERT INTO task_runs(run_id, task_id, state) VALUES ('nope', 't', 'pending')`)
	if err == nil {
		t.Fatal("expected foreign key violation")
	}
}

func TestTransitionAtomicWithEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	now := time.Now()

	id, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: now,
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	})
	if err != nil || id == 0 {
		t.Fatalf("start: id=%d err=%v", id, err)
	}
	tasks, _ := s.TaskRuns(ctx, "r1")
	if tasks[0].State != runmodel.Running || tasks[0].Attempts != 1 {
		t.Fatalf("task = %+v", tasks[0])
	}

	// A conflicting transition changes nothing, including events.
	before, _ := s.Events(ctx, "r1")
	_, err = s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: now,
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	})
	if !errors.Is(err, runmodel.ErrStateConflict) {
		t.Fatalf("err = %v, want ErrStateConflict", err)
	}
	after, _ := s.Events(ctx, "r1")
	if len(after) != len(before) {
		t.Errorf("event written by failed transition")
	}
	atts, _ := s.Attempts(ctx, "r1", "a")
	if len(atts) != 1 {
		t.Errorf("attempts = %d", len(atts))
	}
}

func TestTransitionRollsBackOnPartialFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	now := time.Now()
	// Finishing an attempt that does not exist fails after the state update;
	// the whole transition (state + event) must roll back.
	_, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Cancelled, Event: "task.cancelled", At: now,
		FinishAttempt: &runmodel.AttemptFinish{N: 7, Outcome: executor.OutcomeCancelled},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	tasks, _ := s.TaskRuns(ctx, "r1")
	if tasks[0].State != runmodel.Pending {
		t.Errorf("state = %s, want pending after rollback", tasks[0].State)
	}
	evs, _ := s.Events(ctx, "r1")
	for _, e := range evs {
		if e.Type == "task.cancelled" {
			t.Error("event persisted despite rollback")
		}
	}
}

func TestFinishAttemptAndArtifacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	now := time.Now()
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: now,
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	}); err != nil {
		t.Fatal(err)
	}
	code := 0
	retry := now.Add(time.Second)
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded", At: now,
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, ExitCode: &code,
			Artifacts: []runmodel.ArtifactRecord{{Kind: "log", Path: "o", Size: 3}}},
		Task: runmodel.TaskChanges{NextRetryAt: &retry},
	}); err != nil {
		t.Fatal(err)
	}
	atts, _ := s.Attempts(ctx, "r1", "a")
	if atts[0].Outcome != executor.OutcomeSucceeded || atts[0].ExitCode == nil || *atts[0].ExitCode != 0 || atts[0].FinishedAt == nil {
		t.Errorf("attempt = %+v", atts[0])
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM artifacts`).Scan(&n)
	if n != 1 {
		t.Errorf("artifacts = %d", n)
	}
}

func TestStatePersistsAcrossReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a", "b")
	if err := s.SetRunStatus(ctx, "r1", runmodel.RunFailed, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2 := open(t, path)
	r, err := s2.GetRun(ctx, "r1")
	if err != nil || r.Status != runmodel.RunFailed || r.FinishedAt == nil || string(r.Snapshot) != "{}" {
		t.Fatalf("run = %+v, %v", r, err)
	}
	tasks, _ := s2.TaskRuns(ctx, "r1")
	if len(tasks) != 2 || tasks[0].TaskID != "a" {
		t.Errorf("tasks = %+v", tasks)
	}
	if _, err := s2.GetRun(ctx, "zzz"); !errors.Is(err, runmodel.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestProcessRecordAndOpenAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a", "b")
	now := time.Now()
	id, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: now,
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptProcess(ctx, id, 4242, "Mon Jan  1 00:00:00 2024", "runs/r1/logs/a.1.stdout.log.alive"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptProcess(ctx, id+100, 1, "x", ""); err == nil {
		t.Error("expected error for unknown attempt")
	}
	open1, err := s.OpenAttempts(ctx, "r1")
	if err != nil || len(open1) != 1 || open1[0].PGID != 4242 || open1[0].ProcStart == "" || open1[0].TaskID != "a" {
		t.Fatalf("open attempts = %+v, %v", open1, err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: now,
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed},
	}); err != nil {
		t.Fatal(err)
	}
	if open2, _ := s.OpenAttempts(ctx, "r1"); len(open2) != 0 {
		t.Errorf("finished attempt still open: %+v", open2)
	}
	if all, _ := s.Attempts(ctx, "r1", "a"); all[0].PGID != 4242 {
		t.Errorf("process info lost: %+v", all[0])
	}
}

func TestUpgradeFromSchemaV1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	// Roll the database back to version 1 and make sure reopening migrates it.
	rollback(t, s, 1)
	s.Close()
	s2 := open(t, path)
	newRun(t, s2, "r1", "a")
	if _, err := s2.OpenAttempts(ctx, "r1"); err != nil {
		t.Fatalf("schema not upgraded: %v", err)
	}
}

func TestUpgradeFromSchemaV2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 2)
	s.Close()
	s2 := open(t, path)
	newRun(t, s2, "r1", "a")
	if _, err := s2.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: time.Now(),
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	}); err != nil {
		t.Fatal(err)
	}
	cost := 1.5
	if _, err := s2.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: time.Now(),
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed, SessionID: "s", CostUSD: &cost,
			ErrorClass: executor.ClassBudget},
	}); err != nil {
		t.Fatalf("schema not upgraded: %v", err)
	}
	atts, _ := s2.Attempts(ctx, "r1", "a")
	if atts[0].SessionID != "s" || atts[0].CostUSD == nil || *atts[0].CostUSD != 1.5 || atts[0].ErrorClass != executor.ClassBudget {
		t.Fatalf("attempt = %+v", atts[0])
	}
}

func TestNullCostReadsAsUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: time.Now(),
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	}); err != nil {
		t.Fatal(err)
	}
	atts, _ := s.Attempts(ctx, "r1", "a")
	if atts[0].CostUSD != nil {
		t.Fatalf("cost = %v, want unknown", *atts[0].CostUSD)
	}
}

// rollback undoes migrations newer than version, newest first, as if the
// database had been created by an older build.
func rollback(t *testing.T, s *Store, version int) {
	t.Helper()
	// Until it is reopened, s writes events as that older build did.
	s.unchained = version < 22
	undo := map[int][]string{
		31: {`ALTER TABLE task_attempts DROP COLUMN rollback_eligible`, `ALTER TABLE task_attempts DROP COLUMN interrupted_rollback`},
		30: {`ALTER TABLE task_attempts DROP COLUMN judgement`},
		29: {`DROP TABLE lanes`, `ALTER TABLE workflow_runs DROP COLUMN tree_expected`, `ALTER TABLE workflow_runs DROP COLUMN halt`},
		28: {`ALTER TABLE task_attempts DROP COLUMN probe`, `ALTER TABLE task_attempts DROP COLUMN not_started`},
		27: {`DROP TABLE group_events`, `DROP TABLE group_landings`, `DROP TABLE group_intent_members`, `DROP TABLE group_intents`,
			`DROP TABLE group_results`, `DROP TABLE group_operations`, `DROP TABLE group_members`, `DROP TABLE groups`},
		26: {`DROP TABLE task_assumptions`, `ALTER TABLE task_attempts DROP COLUMN wait_cause`,
			`ALTER TABLE task_attempts DROP COLUMN assumptions_reported`, `ALTER TABLE task_attempts DROP COLUMN review_assumptions_reported`,
			`ALTER TABLE task_attempts DROP COLUMN assumptions_check`},
		25: {`ALTER TABLE workflow_runs DROP COLUMN replay`},
		24: {`ALTER TABLE task_attempts DROP COLUMN usage`, `ALTER TABLE task_attempts DROP COLUMN cost_estimate_micros`,
			`ALTER TABLE attempt_reviews DROP COLUMN usage`, `ALTER TABLE attempt_reviews DROP COLUMN cost_estimate_micros`},
		23: {`ALTER TABLE task_attempts DROP COLUMN rollback_from`, `ALTER TABLE task_attempts DROP COLUMN rollback`},
		22: {`ALTER TABLE execution_events DROP COLUMN prev_hash`, `ALTER TABLE execution_events DROP COLUMN hash`},
		21: {`ALTER TABLE attempt_reviews DROP COLUMN base_attempt`, `ALTER TABLE attempt_reviews DROP COLUMN base_tree_sha256`,
			`ALTER TABLE attempt_reviews DROP COLUMN attempt_changed_paths`, `ALTER TABLE attempt_reviews DROP COLUMN between_changed_paths`},
		20: {`ALTER TABLE task_attempts DROP COLUMN tree_sha256`, `ALTER TABLE task_attempts DROP COLUMN commit_sha`,
			`ALTER TABLE task_attempts DROP COLUMN commit_new`, `ALTER TABLE task_attempts DROP COLUMN approved_tree_sha256`,
			`ALTER TABLE workflow_runs DROP COLUMN run_commits`},
		19: {`ALTER TABLE task_attempts DROP COLUMN rate_limit_reset_at`, `ALTER TABLE task_attempts DROP COLUMN rate_limit_wait_until`,
			`ALTER TABLE task_runs DROP COLUMN rate_limit_waited_ms`},
		18: {`DROP TABLE attempt_reviews`},
		17: {`ALTER TABLE task_attempts DROP COLUMN result_check`},
		16: {`DROP TABLE task_inputs`, `DROP TABLE task_outputs`},
		15: {`ALTER TABLE workflow_runs DROP COLUMN max_spend_usd`, `ALTER TABLE workflow_runs DROP COLUMN max_agent_runs`,
			`ALTER TABLE task_runs DROP COLUMN refusal`},
		14: {`ALTER TABLE workflow_runs DROP COLUMN worktree_root`, `ALTER TABLE workflow_runs DROP COLUMN worktree_branch`,
			`ALTER TABLE workflow_runs DROP COLUMN base_commit`},
		13: {`ALTER TABLE task_attempts DROP COLUMN write_violations`},
		12: {`ALTER TABLE task_attempts DROP COLUMN continued_session`},
		11: {`ALTER TABLE task_attempts DROP COLUMN iteration`},
		10: {},
		9:  {`ALTER TABLE task_attempts DROP COLUMN left_running`},
		8:  {`ALTER TABLE task_runs DROP COLUMN max_attempts`},
		7:  {`ALTER TABLE task_attempts DROP COLUMN proc_marker`},
		6:  {`ALTER TABLE task_attempts DROP COLUMN permission_denials`},
		5: {`DROP TABLE attempt_checks`, `ALTER TABLE task_attempts DROP COLUMN verdict`,
			`ALTER TABLE task_attempts DROP COLUMN verdict_reason`},
		4: {`ALTER TABLE task_attempts DROP COLUMN error_class`},
		3: {`ALTER TABLE task_attempts DROP COLUMN session_id`, `ALTER TABLE task_attempts DROP COLUMN cost_usd`},
		2: {`ALTER TABLE task_attempts DROP COLUMN pgid`, `ALTER TABLE task_attempts DROP COLUMN proc_start`},
	}
	for v := len(migrations); v > version; v-- {
		qs, ok := undo[v]
		if !ok {
			t.Fatalf("no rollback for migration %d", v)
		}
		for _, q := range append(qs, fmt.Sprintf(`DELETE FROM schema_migrations WHERE version = %d`, v)) {
			if _, err := s.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestVerdictAndChecksStoredWithTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a")
	now := time.Now()
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: now,
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
	}); err != nil {
		t.Fatal(err)
	}
	zero, one := 0, 1
	checks := []runmodel.CheckRecord{
		{N: 1, Name: "tests", Command: "go test", Outcome: executor.OutcomeSucceeded, ExitCode: &zero,
			StartedAt: now, FinishedAt: now, StdoutPath: "t.o", StderrPath: "t.e"},
		{N: 2, Name: "lint", Command: "vet", Outcome: executor.OutcomeFailed, ExitCode: &one,
			StartedAt: now, FinishedAt: now, Error: "exit status 1", StdoutPath: "l.o", StderrPath: "l.e"},
	}
	fin := runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: now,
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, ErrorClass: executor.ClassUnmet,
			Verdict: runmodel.VerdictPass, VerdictReason: "tests added", Checks: checks},
	}
	// A failing transition stores no evidence: it is part of the same
	// transaction as the state change.
	bad := fin
	bad.From = runmodel.Interrupted // allowed by the table, but not the task's state
	if _, err := s.Transition(ctx, bad); !errors.Is(err, runmodel.ErrStateConflict) {
		t.Fatalf("err = %v", err)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM attempt_checks`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d checks stored by a rejected transition", n)
	}
	if _, err := s.Transition(ctx, fin); err != nil {
		t.Fatal(err)
	}

	// Evidence survives reopening the database.
	s.Close()
	s = open(t, path)
	atts, err := s.Attempts(ctx, "r1", "a")
	if err != nil {
		t.Fatal(err)
	}
	if a := atts[0]; a.Verdict != runmodel.VerdictPass || a.VerdictReason != "tests added" || a.ErrorClass != executor.ClassUnmet {
		t.Fatalf("attempt = %+v", a)
	}
	got, err := s.Checks(ctx, atts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "tests" || !got[0].Passed() || got[1].Passed() || *got[1].ExitCode != 1 ||
		got[1].Error != "exit status 1" || got[1].StdoutPath != "l.o" || !got[1].StartedAt.Equal(now) {
		t.Fatalf("checks = %+v", got)
	}
	evs, _ := s.Events(ctx, "r1")
	last := evs[len(evs)-1].Payload
	for _, want := range []string{`"verdict":"pass"`, `"verdict_reason":"tests added"`, `"name":"lint"`, `"outcome":"failed"`} {
		if !strings.Contains(last, want) {
			t.Errorf("event payload %s lacks %s", last, want)
		}
	}
}

func TestClassAttemptAfterFinish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	now := time.Now()
	for _, tr := range []runmodel.Transition{
		{RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: now,
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}},
		{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.NeedsHuman, Event: "task.needs_human", At: now,
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictMissing}},
		{RunID: "r1", TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Failed, Event: "task.rejected", At: now,
			Attempts: runmodel.AttemptChanges{Class: &runmodel.AttemptClass{N: 1, Class: executor.ClassUnmet}}},
	} {
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	atts, _ := s.Attempts(ctx, "r1", "a")
	if atts[0].ErrorClass != executor.ClassUnmet || atts[0].Verdict != runmodel.VerdictMissing {
		t.Fatalf("attempt = %+v", atts[0])
	}
}

// Processes opening a new database at the same time (e.g. run and status)
// must all succeed: each migration is applied exactly once.
func TestConcurrentOpenOfNewDatabase(t *testing.T) {
	// The openers queue for the database, on a loaded machine for longer
	// than the 5s Open waits; what counts is that each gets it in the end.
	// Not parallel, to keep that queue short.
	for round := 0; round < 10; round++ {
		path := filepath.Join(t.TempDir(), "state.db")
		const n = 6
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() {
				s, err := openWaiting(context.Background(), path, 2*time.Minute)
				if err == nil {
					err = s.Close()
				}
				errs <- err
			}()
		}
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}

// A transition the engine's table does not allow is rejected before
// anything is written.
func TestTransitionOutsideTableRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	before, _ := s.Events(ctx, "r1")
	_, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Succeeded, Event: "task.succeeded", At: time.Now(),
	})
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("err = %v", err)
	}
	if after, _ := s.Events(ctx, "r1"); len(after) != len(before) {
		t.Error("event written by a rejected transition")
	}
	if tasks, _ := s.TaskRuns(ctx, "r1"); tasks[0].State != runmodel.Pending {
		t.Errorf("state = %s", tasks[0].State)
	}
}

// Runs created within one second list newest first: stored timestamps
// have a fixed width, so they sort as text.
func TestListRunsOrderWithinSecond(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	// Created in this order; ids sort the other way, so only the time decides.
	for _, r := range []struct {
		id string
		at time.Time
	}{{"z-first", base.Add(120 * time.Millisecond)}, {"a-second", base.Add(123456 * time.Microsecond)}} {
		if err := s.CreateRun(ctx, runmodel.NewRun{ID: r.id, Name: "wf", WorkDir: "/tmp", Snapshot: []byte(`{}`),
			SHA256: "abc", TaskIDs: []string{"a"}, At: r.at}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := s.ListRuns(ctx)
	if err != nil || len(runs) != 2 || runs[0].ID != "a-second" {
		t.Fatalf("runs = %+v err = %v", runs, err)
	}
	if !runs[0].CreatedAt.Equal(base.Add(123456 * time.Microsecond)) {
		t.Errorf("created_at round trip = %v", runs[0].CreatedAt)
	}
}

// Opening an up-to-date database writes nothing: it takes no write lock.
func TestOpenUpToDateDatabaseDoesNotWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a")
	// Hold the write lock in another connection; a reopen must still work
	// at once, as status and list do while an orchestrator writes.
	tx, err := s.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	start := time.Now()
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if d := time.Since(start); d > time.Second {
		t.Errorf("open waited %v for the write lock", d)
	}
	if runs, err := s2.ListRuns(ctx); err != nil || len(runs) != 1 {
		t.Fatalf("runs=%v err=%v", runs, err)
	}
}

// Found by review (seventh round): snapshots are shared by hash, so one
// changed in the database was used by every later run of the same file.
func TestCreateRunRefusesChangedSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	snap := []byte(`{"name":"w"}`)
	run := func(id string) error {
		return s.CreateRun(ctx, runmodel.NewRun{ID: id, Name: "w", WorkDir: "/", Snapshot: snap, SHA256: "abc", TaskIDs: []string{"a"}, At: time.Now()})
	}
	if err := run("r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE workflow_snapshots SET definition = '{"name":"evil"}'`); err != nil {
		t.Fatal(err)
	}
	if err := run("r2"); err == nil || !strings.Contains(err.Error(), "does not match its hash") {
		t.Fatalf("err = %v", err)
	}
	if r, err := s.GetRun(ctx, "r1"); err != nil || r.SHA256 != "abc" {
		t.Errorf("run: %+v, %v", r, err)
	}
}

// Found by review (seventh round): attempts interrupted before migration 9
// lost the check of processes that may have been left running.
func TestUpgradeMarksUnknownAttemptsLeftRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 8)
	newRun(t, s, "r1", "a")
	// An attempt the old build left with outcome unknown.
	if _, err := s.db.Exec(`INSERT INTO task_attempts(run_id, task_id, n, outcome, started_at, error, truncated, stdout_path, stderr_path, pgid)
		VALUES ('r1', 'a', 1, 'unknown', '2026-01-01T00:00:00Z', '', 0, 'o', 'e', 4242)`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2 := open(t, path)
	atts, err := s2.Attempts(ctx, "r1", "a")
	if err != nil || len(atts) != 1 || !atts[0].LeftRunning {
		t.Fatalf("attempts = %+v, %v", atts, err)
	}
}

// Found by review (tenth round): list loaded every run's snapshot.
func TestListRunsWithoutSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	if err := s.CreateRun(ctx, runmodel.NewRun{ID: "r1", Name: "w", WorkDir: "/w", Snapshot: []byte(`{"big":"snapshot"}`),
		SHA256: "abc", TaskIDs: []string{"a"}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	runs, err := s.ListRuns(ctx)
	if err != nil || len(runs) != 1 || len(runs[0].Snapshot) != 0 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if r, err := s.GetRun(ctx, "r1"); err != nil || string(r.Snapshot) != `{"big":"snapshot"}` {
		t.Errorf("GetRun lost the snapshot: %+v, %v", r, err)
	}
}

func TestAttemptIteration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	// An attempt stored before migration 11 reads as iteration 1.
	rollback(t, s, 10)
	newRun(t, s, "old", "a")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO task_attempts(run_id, task_id, n, started_at, stdout_path, stderr_path)
		VALUES ('old', 'a', 1, ?, 'o', 'e')`, ts(time.Now())); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path)
	atts, err := s.Attempts(ctx, "old", "a")
	if err != nil || len(atts) != 1 || atts[0].Iteration != 1 {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}

	// The iteration is stored with the attempt, in the transition that
	// starts it, and named in its event.
	newRun(t, s, "r1", "a")
	start := func(from runmodel.TaskState, iter int) {
		t.Helper()
		if _, err := s.Transition(ctx, runmodel.Transition{
			RunID: "r1", TaskID: "a", From: from, To: runmodel.Running, Event: "task.running", At: time.Now(),
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e", Iteration: iter},
		}); err != nil {
			t.Fatal(err)
		}
	}
	start(runmodel.Pending, 0)
	if _, err := s.Transition(ctx, runmodel.Transition{
		RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.RetryWaiting, Event: "task.iteration", At: time.Now(),
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, ErrorClass: executor.ClassUnmet},
	}); err != nil {
		t.Fatal(err)
	}
	start(runmodel.RetryWaiting, 2)
	atts, err = s.Attempts(ctx, "r1", "a")
	if err != nil || len(atts) != 2 || atts[0].Iteration != 1 || atts[1].Iteration != 2 {
		t.Fatalf("attempts: %+v, %v", atts, err)
	}
	evs, _ := s.Events(ctx, "r1")
	last := evs[len(evs)-1]
	if last.Type != "task.running" || !strings.Contains(last.Payload, `"iteration":2`) {
		t.Fatalf("last event = %+v", last)
	}
}

func TestAttemptContinuedSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 11)
	newRun(t, s, "old", "a")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO task_attempts(run_id, task_id, n, started_at, stdout_path, stderr_path)
		VALUES ('old', 'a', 1, ?, 'o', 'e')`, ts(time.Now())); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path)
	if atts, err := s.Attempts(ctx, "old", "a"); err != nil || len(atts) != 1 || atts[0].ContinuedSession != "" {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}

	newRun(t, s, "r1", "a", "b")
	for _, c := range []struct{ task, session string }{{"a", "sess-1"}, {"b", ""}} {
		if _, err := s.Transition(ctx, runmodel.Transition{
			RunID: "r1", TaskID: c.task, From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: time.Now(),
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e", Iteration: 2, ContinuedSession: c.session},
		}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := s.Attempts(ctx, "r1", "a")
	b, _ := s.Attempts(ctx, "r1", "b")
	if a[0].ContinuedSession != "sess-1" || b[0].ContinuedSession != "" {
		t.Fatalf("continued sessions: %q %q", a[0].ContinuedSession, b[0].ContinuedSession)
	}
	var null bool
	if err := s.db.QueryRowContext(ctx, `SELECT continued_session IS NULL FROM task_attempts WHERE run_id = 'r1' AND task_id = 'b'`).Scan(&null); err != nil || !null {
		t.Errorf("fresh attempt stored %v, %v; want NULL", null, err)
	}
	evs, _ := s.Events(ctx, "r1")
	if !strings.Contains(evs[len(evs)-2].Payload, `"continued_session":"sess-1"`) {
		t.Errorf("event = %s", evs[len(evs)-2].Payload)
	}
}

func TestAttemptWriteViolations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 12)
	newRun(t, s, "old", "a")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO task_attempts(run_id, task_id, n, started_at, stdout_path, stderr_path, outcome, finished_at)
		VALUES ('old', 'a', 1, ?, 'o', 'e', 'succeeded', ?)`, ts(time.Now()), ts(time.Now())); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 12 -> 13
	if atts, err := s.Attempts(ctx, "old", "a"); err != nil || len(atts) != 1 || len(atts[0].Violations) != 0 {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}

	newRun(t, s, "r1", "a", "b")
	vs := []guard.Violation{
		{Path: "Makefile", Change: guard.Modified, Rule: guard.RuleProtected, Restored: true},
		{Path: "notes.txt", Change: guard.Created, Rule: guard.RuleOutsideWrites},
		{Path: "t.go", Change: guard.Deleted, Rule: guard.RuleProtected, Error: "restore failed: boom"},
	}
	for _, c := range []struct {
		task string
		vs   []guard.Violation
	}{{"a", vs}, {"b", nil}} {
		if _, err := s.Transition(ctx, runmodel.Transition{
			RunID: "r1", TaskID: c.task, From: runmodel.Pending, To: runmodel.Running, Event: "task.running", At: time.Now(),
			StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Transition(ctx, runmodel.Transition{
			RunID: "r1", TaskID: c.task, From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: time.Now(),
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassViolation, Violations: c.vs},
		}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := s.Attempts(ctx, "r1", "a")
	if !reflect.DeepEqual(a[0].Violations, vs) || a[0].ErrorClass != executor.ClassViolation {
		t.Fatalf("stored: %+v", a[0])
	}
	var null bool
	if err := s.db.QueryRowContext(ctx, `SELECT write_violations IS NULL FROM task_attempts WHERE run_id = 'r1' AND task_id = 'b'`).Scan(&null); err != nil || !null {
		t.Errorf("clean attempt stored %v, %v; want NULL", null, err)
	}
	evs, _ := s.Events(ctx, "r1")
	var found bool
	for _, e := range evs {
		if e.TaskID == "a" && e.Type == "task.failed" {
			found = strings.Contains(e.Payload, `"violations":3`) && strings.Contains(e.Payload, `"error_class":"violation"`)
		}
		if e.TaskID == "b" && e.Type == "task.failed" && strings.Contains(e.Payload, "violations") {
			t.Errorf("clean attempt event = %s", e.Payload)
		}
	}
	if !found {
		t.Errorf("event for the violation missing: %+v", evs)
	}
}

func TestRunWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 13)
	newRun(t, s, "old", "a")
	s.Close()
	s = open(t, path) // migrates 13 -> 14
	if r, err := s.GetRun(ctx, "old"); err != nil || r.Worktree != nil {
		t.Fatalf("old run: %+v, %v", r, err)
	}

	wt := &runmodel.Worktree{Root: "/state/worktrees/r1", Branch: "gogol/r1", BaseCommit: "abc1234"}
	for _, id := range []string{"r1", "r2"} {
		r := runmodel.NewRun{ID: id, Name: "wf", WorkDir: "/state/worktrees/r1/sub", Snapshot: []byte(`{}`), SHA256: "abc", TaskIDs: []string{"a"}, At: time.Now()}
		if id == "r1" {
			r.Worktree = wt
		}
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	r1, err := s.GetRun(ctx, "r1")
	if err != nil || r1.Worktree == nil || *r1.Worktree != *wt || r1.WorkDir != "/state/worktrees/r1/sub" {
		t.Fatalf("r1 = %+v, %v", r1, err)
	}
	if r2, err := s.GetRun(ctx, "r2"); err != nil || r2.Worktree != nil {
		t.Fatalf("r2 = %+v, %v", r2, err)
	}
	var nulls int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_runs WHERE id = 'r2' AND worktree_root IS NULL AND worktree_branch IS NULL AND base_commit IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("run without worktree stored non-NULL fields: %d, %v", nulls, err)
	}
	list, err := s.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, r := range list {
		if r.ID == "r1" {
			seen = r.Worktree != nil && r.Worktree.Branch == "gogol/r1"
		}
	}
	if !seen {
		t.Errorf("ListRuns lost the worktree: %+v", list)
	}
}

func TestRunBudgetStorage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 14)
	newRun(t, s, "old", "a")
	s.Close()
	s = open(t, path) // migrates 14 -> 15
	r, err := s.GetRun(ctx, "old")
	if err != nil || r.MaxSpendUSD != nil || r.MaxAgentRuns != nil {
		t.Fatalf("old run: %+v, %v", r, err)
	}
	if recs, err := s.TaskRuns(ctx, "old"); err != nil || len(recs) != 1 || recs[0].Refusal != nil {
		t.Fatalf("old task: %+v, %v", recs, err)
	}

	// A refusal: Pending -> Failed with the refusal and its event.
	newRun(t, s, "r", "a", "b")
	ref := &runmodel.Refusal{Kind: runmodel.RefusedSpend, LimitUSD: 20, SpentUSD: 18.4, ReservedUSD: 0.5, NeededUSD: 2}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Pending, To: runmodel.Failed,
		Event: "task.failed", Detail: map[string]any{"error_class": "budget"}, At: time.Now(), Task: runmodel.TaskChanges{Refusal: ref}}); err != nil {
		t.Fatal(err)
	}
	recs, _ := s.TaskRuns(ctx, "r")
	if recs[0].State != runmodel.Failed || recs[0].Refusal == nil || *recs[0].Refusal != *ref || recs[0].Attempts != 0 || recs[1].Refusal != nil {
		t.Fatalf("tasks = %+v", recs)
	}
	evs, _ := s.Events(ctx, "r")
	var found bool
	for _, e := range evs {
		if e.Type == "task.failed" && e.TaskID == "a" && strings.Contains(e.Payload, `"error_class":"budget"`) &&
			strings.Contains(e.Payload, `"refusal":{"kind":"spend"`) && strings.Contains(e.Payload, `"needed_usd":2`) {
			found = true
		}
	}
	if !found {
		t.Errorf("task.failed event with the refusal missing: %+v", evs)
	}
	// A refusal from RetryWaiting too.
	for _, tr := range []runmodel.Transition{
		{TaskID: "b", From: runmodel.Pending, To: runmodel.Running, Event: "task.running", StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}},
		{TaskID: "b", From: runmodel.Running, To: runmodel.RetryWaiting, Event: "task.retrying",
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed}},
		{TaskID: "b", From: runmodel.RetryWaiting, To: runmodel.Failed, Event: "task.failed", Task: runmodel.TaskChanges{Refusal: &runmodel.Refusal{Kind: runmodel.RefusedAgentRuns, Limit: 3, Used: 3}}},
	} {
		tr.RunID, tr.At = "r", time.Now()
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	recs, _ = s.TaskRuns(ctx, "r")
	if recs[1].State != runmodel.Failed || recs[1].Refusal == nil || recs[1].Refusal.Limit != 3 {
		t.Fatalf("b = %+v", recs[1])
	}
	// Leaving Failed clears the refusal.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Failed, To: runmodel.Pending, Event: "task.pending", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	recs, _ = s.TaskRuns(ctx, "r")
	if recs[0].State != runmodel.Pending || recs[0].Refusal != nil {
		t.Fatalf("a after retry = %+v", recs[0])
	}

	// Limits: stored (each on its own), kept, and journaled.
	spend, runs := 40.0, 50
	if err := s.SetRunLimits(ctx, "r", &spend, nil, map[string]any{"max_spend_usd": map[string]any{"old": 20, "new": 40}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, "r"); r.MaxSpendUSD == nil || *r.MaxSpendUSD != 40 || r.MaxAgentRuns != nil {
		t.Fatalf("run = %+v", r)
	}
	if err := s.SetRunLimits(ctx, "r", nil, &runs, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, "r"); r.MaxSpendUSD == nil || *r.MaxSpendUSD != 40 || r.MaxAgentRuns == nil || *r.MaxAgentRuns != 50 {
		t.Fatalf("run = %+v", r)
	}
	if list, _ := s.ListRuns(ctx); len(list) != 2 {
		t.Fatalf("list = %+v", list)
	}
	evs, _ = s.Events(ctx, "r")
	n := 0
	for _, e := range evs {
		if e.Type == "run.limits" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("run.limits events = %d", n)
	}
	if err := s.SetRunLimits(ctx, "nope", &spend, nil, nil, time.Now()); !errors.Is(err, runmodel.ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
}

func TestTaskOutputsAndInputs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 15)
	newRun(t, s, "old", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 15 -> 16
	atts, _ := s.Attempts(ctx, "old", "a")
	if out, err := s.Outputs(ctx, atts[0].ID); err != nil || len(out) != 0 {
		t.Fatalf("old attempt outputs: %+v, %v", out, err)
	}
	if _, ok, err := s.LatestOutputs(ctx, "old", "a"); err != nil || ok {
		t.Fatalf("old run has outputs: %v %v", ok, err)
	}

	newRun(t, s, "r", "p", "c")
	start := func(task string, inputs ...runmodel.InputLink) int64 {
		id, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: task, From: runmodel.Pending, To: runmodel.Running,
			Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e", Inputs: inputs}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	pid := start("p")
	recs := []runmodel.OutputRecord{
		{Name: "plan", Kind: runmodel.OutputFile, Path: "runs/r/outputs/p/1/files/plan", Size: 12, SHA256: "ab"},
		{Name: "result", Kind: runmodel.OutputResult, Path: "runs/r/outputs/p/1/result.json", Size: 7, SHA256: "cd", JSON: `{"a":1}`},
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "p", From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded},
		Attempts: runmodel.AttemptChanges{Outputs: &runmodel.AttemptOutputs{N: 1, Records: recs}}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Outputs(ctx, pid)
	if err != nil || !reflect.DeepEqual(got, recs) {
		t.Fatalf("outputs = %+v, %v", got, err)
	}
	lo, ok, err := s.LatestOutputs(ctx, "r", "p")
	if err != nil || !ok || lo.AttemptID != pid || lo.Attempt != 1 || len(lo.Records) != 2 {
		t.Fatalf("latest = %+v %v %v", lo, ok, err)
	}
	evs, _ := s.Events(ctx, "r")
	if p := evs[len(evs)-1].Payload; !strings.Contains(p, `"outputs":[{"kind":"file","name":"plan","sha256":"ab","size":12}`) {
		t.Errorf("event lacks the outputs: %s", p)
	}

	cid := start("c", runmodel.InputLink{Name: "plan", ProducerAttemptID: pid})
	ins, err := s.Inputs(ctx, cid)
	if err != nil || !reflect.DeepEqual(ins, []runmodel.InputRecord{{Name: "plan", ProducerTask: "p", ProducerAttempt: 1, ProducerAttemptID: pid}}) {
		t.Fatalf("inputs = %+v, %v", ins, err)
	}
	if ins, _ := s.Inputs(ctx, pid); len(ins) != 0 {
		t.Errorf("producer has inputs: %+v", ins)
	}

	// A failing write of outputs rolls the whole transition back.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "c", From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded},
		Attempts: runmodel.AttemptChanges{Outputs: &runmodel.AttemptOutputs{N: 1, Records: []runmodel.OutputRecord{recs[0], recs[0]}}}}); err == nil {
		t.Fatal("duplicate output accepted")
	}
	tasks, _ := s.TaskRuns(ctx, "r")
	if tasks[1].State != runmodel.Running {
		t.Errorf("state = %s after a failed transition", tasks[1].State)
	}
	if atts, _ := s.Attempts(ctx, "r", "c"); atts[0].Outcome != "" {
		t.Errorf("attempt finished despite rollback: %+v", atts[0])
	}
	if out, _ := s.Outputs(ctx, cid); len(out) != 0 {
		t.Errorf("outputs persisted despite rollback: %+v", out)
	}
	// An input naming a producer attempt that does not exist is refused,
	// and so is the start it belongs to.
	newRun(t, s, "r2", "x")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r2", TaskID: "x", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(),
		StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e", Inputs: []runmodel.InputLink{{Name: "a", ProducerAttemptID: 9999}}}}); err == nil {
		t.Fatal("input of an unknown attempt accepted")
	}
	if tasks, _ := s.TaskRuns(ctx, "r2"); tasks[0].State != runmodel.Pending || tasks[0].Attempts != 0 {
		t.Errorf("start not rolled back: %+v", tasks[0])
	}
}

// The record of a failed result check is stored with the
// attempt's failure in one transaction, read back, counted in the event,
// and absent for attempts from before migration 17.
func TestResultCheckStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 16)
	newRun(t, s, "old", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	// As an older build stored a result failure: class unmet, no record.
	if _, err := s.db.Exec(`UPDATE task_attempts SET outcome = 'succeeded', error_class = 'unmet',
		error = 'result: missing: the verdict line has no result key' WHERE run_id = 'old'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 16 -> 17
	if atts, err := s.Attempts(ctx, "old", "a"); err != nil || atts[0].ResultCheck != nil || atts[0].ErrorClass != executor.ClassUnmet {
		t.Fatalf("old attempt = %+v, %v", atts, err)
	}

	newRun(t, s, "r", "a", "b")
	start := func(task string) {
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: task, From: runmodel.Pending, To: runmodel.Running,
			Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
			t.Fatal(err)
		}
	}
	rc := &runmodel.ResultCheck{Kind: runmodel.ResultMismatch, Detail: "the result does not match its schema (3 violations)",
		Violations: []runmodel.ResultViolation{{Path: "$.approved", Rule: "expected boolean, got string"},
			{Path: "$.issues[0].file", Rule: "required property is missing"}, {Path: `$["a b"]`, Rule: "additional property is not allowed"}}}
	start("a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			ErrorClass: executor.ClassSchemaUnmet, Error: "result: " + rc.Reason(), ResultCheck: rc}}); err != nil {
		t.Fatal(err)
	}
	atts, err := s.Attempts(ctx, "r", "a")
	if err != nil || !reflect.DeepEqual(atts[0].ResultCheck, rc) || atts[0].ErrorClass != executor.ClassSchemaUnmet {
		t.Fatalf("attempt = %+v, %v", atts[0], err)
	}
	evs, _ := s.Events(ctx, "r")
	if p := evs[len(evs)-1].Payload; !strings.Contains(p, `"error_class":"schema_unmet"`) || !strings.Contains(p, `"result_violations":3`) {
		t.Errorf("event payload = %s", p)
	}

	// A transition that fails stores no part of the record.
	start("b")
	bad := runmodel.OutputRecord{Name: "x", Kind: runmodel.OutputFile, Path: "p", Size: 1, SHA256: "s"}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			ErrorClass: executor.ClassSchemaUnmet, ResultCheck: rc},
		Attempts: runmodel.AttemptChanges{Outputs: &runmodel.AttemptOutputs{N: 1, Records: []runmodel.OutputRecord{bad, bad}}}}); err == nil {
		t.Fatal("duplicate output accepted")
	}
	if atts, _ := s.Attempts(ctx, "r", "b"); atts[0].Outcome != "" || atts[0].ResultCheck != nil {
		t.Errorf("attempt changed despite rollback: %+v", atts[0])
	}
	if evs2, _ := s.Events(ctx, "r"); len(evs2) != len(evs)+1 { // only b's start
		t.Errorf("events = %d, want %d", len(evs2), len(evs)+1)
	}
}

func TestReviewStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 17)
	newRun(t, s, "old", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 17 -> 18
	if atts, err := s.Attempts(ctx, "old", "a"); err != nil || len(atts) != 1 || atts[0].Review != nil {
		t.Fatalf("old attempt = %+v, %v", atts, err)
	}

	newRun(t, s, "r", "a", "b")
	start := func(task string) {
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: task, From: runmodel.Pending, To: runmodel.Running,
			Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	code, cost := 0, 0.4
	rv := &runmodel.ReviewRecord{Runner: "codex", Model: "gpt-5", Outcome: executor.OutcomeSucceeded, ExitCode: &code,
		Verdict: runmodel.VerdictFail, Reason: "no test", SessionID: "s", CostUSD: &cost, StartedAt: at, FinishedAt: at.Add(time.Minute),
		TreeSHA256: strings.Repeat("ab", 32), DiffPath: "runs/r/review/a.1/diff.patch", DiffBytes: 120, ChangedPaths: 2,
		PromptPath: "runs/r/review/a.1/prompt.md", StdoutPath: "logs/a.1.review.stdout.log", StderrPath: "logs/a.1.review.stderr.log",
		ReplyPath:  "runs/r/review/a.1/reply.md",
		Violations: []guard.Violation{{Path: "x", Change: guard.Created, Rule: guard.RuleReadOnly, Restored: true}}}
	start("a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed,
			ErrorClass: executor.ClassViolation, Error: "the reviewer changed 1 path(s)", Review: rv}}); err != nil {
		t.Fatal(err)
	}
	atts, err := s.Attempts(ctx, "r", "a")
	if err != nil || atts[0].Review == nil {
		t.Fatalf("attempt = %+v, %v", atts, err)
	}
	got := *atts[0].Review
	if !got.StartedAt.Equal(rv.StartedAt) || !got.FinishedAt.Equal(rv.FinishedAt) {
		t.Errorf("times = %v %v", got.StartedAt, got.FinishedAt)
	}
	got.StartedAt, got.FinishedAt = rv.StartedAt, rv.FinishedAt
	if !reflect.DeepEqual(&got, rv) {
		t.Errorf("review = %+v\nwant %+v", got, *rv)
	}
	evs, _ := s.Events(ctx, "r")
	if p := evs[len(evs)-1].Payload; !strings.Contains(p, `"review_verdict":"fail"`) || !strings.Contains(p, `"review_violations":1`) ||
		!strings.Contains(p, `"tree_sha256":"`+rv.TreeSHA256+`"`) {
		t.Errorf("event payload = %s", p)
	}

	// One review per attempt.
	start("b")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded}}); err != nil {
		t.Fatal(err)
	}
	if atts, _ := s.Attempts(ctx, "r", "b"); atts[0].Review != nil {
		t.Errorf("unreviewed attempt has a review: %+v", atts[0].Review)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO attempt_reviews(attempt_id, runner, outcome, error, started_at, tree_sha256, diff_bytes, changed_paths)
		VALUES (?, 'x', 'succeeded', '', ?, 'h', 0, 0)`, atts[0].ID, ts(at)); err == nil {
		t.Error("a second review of one attempt was accepted")
	}
}

// A stalled attempt's completion event carries the supervisor's
// measurement; the attempt keeps outcome timeout and its class.
func TestStalledAttemptEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	now := time.Now()
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: now, StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: now, FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeTimeout,
			ErrorClass: executor.ClassStalled, Error: "no output for 5m0s; stopped as stalled (stall_timeout 5m0s)",
			StallTimeout: 5 * time.Minute, Silence: 300*time.Second + 1234567*time.Microsecond}}); err != nil {
		t.Fatal(err)
	}
	evs, err := s.Events(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	last := string(evs[len(evs)-1].Payload)
	for _, want := range []string{`"error_class":"stalled"`, `"stall_timeout":300`, `"silence":301.235`, `"outcome":"timeout"`} {
		if !strings.Contains(last, want) {
			t.Errorf("payload %s lacks %s", last, want)
		}
	}
	atts, _ := s.Attempts(ctx, "r1", "a")
	if atts[0].Outcome != executor.OutcomeTimeout || atts[0].ErrorClass != executor.ClassStalled {
		t.Errorf("attempt = %+v", atts[0])
	}
}
