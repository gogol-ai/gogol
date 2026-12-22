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

// A rate-limit wait is stored with the attempt and the task in one
// transaction, in UTC, and its event carries it; an operator's
// retry restarts the cumulative wait.
func TestRateLimitWaitStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	// Migration 19 applies to a database at 18.
	rollback(t, s, 18)
	s.Close()
	s = open(t, path)
	newRun(t, s, "r1", "a")
	zone := time.FixedZone("X", 5*3600)
	at := time.Date(2026, 12, 11, 19, 0, 0, 0, zone) // 14:00 UTC
	reset := time.Date(2026, 12, 11, 21, 0, 0, 0, zone)
	until := reset.Add(30 * time.Second)
	start := func(n int, from runmodel.TaskState) {
		t.Helper()
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: from, To: runmodel.Running,
			Event: "task.running", At: at, StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
			t.Fatal(err)
		}
	}
	start(1, runmodel.Pending)
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.RetryWaiting,
		Event: "task.retry_waiting", At: at, Task: runmodel.TaskChanges{NextRetryAt: &until, RateLimitWaited: 2*time.Hour + 30*time.Second},
		Detail:        map[string]any{"rate_limit_waited": 7230.0, "max_rate_limit_wait": 21600.0},
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassRateLimited, ResetAt: &reset, WaitUntil: &until}}); err != nil {
		t.Fatal(err)
	}
	recs, _ := s.TaskRuns(ctx, "r1")
	if recs[0].State != runmodel.RetryWaiting || !recs[0].NextRetryAt.Equal(until) || recs[0].RateLimitWaited != 2*time.Hour+30*time.Second {
		t.Fatalf("task = %+v", recs[0])
	}
	atts, _ := s.Attempts(ctx, "r1", "a")
	if atts[0].ResetAt == nil || !atts[0].ResetAt.Equal(reset) || atts[0].WaitUntil == nil || !atts[0].WaitUntil.Equal(until) || !atts[0].Waited() {
		t.Fatalf("attempt = %+v", atts[0])
	}
	var raw string
	if err := s.db.QueryRow(`SELECT rate_limit_reset_at FROM task_attempts WHERE n = 1`).Scan(&raw); err != nil || raw != "2026-12-11T16:00:00.000000000Z" {
		t.Errorf("stored reset = %q (%v), want UTC", raw, err)
	}
	evs, _ := s.Events(ctx, "r1")
	last := evs[len(evs)-1].Payload
	for _, want := range []string{`"rate_limit_reset_at":"2026-12-11T16:00:00.000000000Z"`, `"wait_until":"2026-12-11T16:00:30.000000000Z"`, `"rate_limit_waited":7230`, `"error_class":"rate_limited"`} {
		if !strings.Contains(last, want) {
			t.Errorf("event %s lacks %s", last, want)
		}
	}

	// A failing transition rolls everything back: no attempt fields, no wait.
	start(2, runmodel.RetryWaiting)
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.RetryWaiting,
		Event: "task.retry_waiting", At: at, Task: runmodel.TaskChanges{NextRetryAt: &until, RateLimitWaited: time.Hour},
		Detail:        map[string]any{"bad": func() {}}, // cannot be encoded: the event fails last
		FinishAttempt: &runmodel.AttemptFinish{N: 2, Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassRateLimited, ResetAt: &reset, WaitUntil: &until}}); err == nil {
		t.Fatal("transition with a bad event succeeded")
	}
	recs, _ = s.TaskRuns(ctx, "r1")
	atts, _ = s.Attempts(ctx, "r1", "a")
	if recs[0].State != runmodel.Running || recs[0].RateLimitWaited != 2*time.Hour+30*time.Second || atts[1].Outcome != "" || atts[1].ResetAt != nil || atts[1].WaitUntil != nil {
		t.Fatalf("not rolled back: task %+v attempt %+v", recs[0], atts[1])
	}

	// Failed beyond the cap: reset kept, no wait.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: at,
		FinishAttempt: &runmodel.AttemptFinish{N: 2, Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassRateLimited, ResetAt: &reset}}); err != nil {
		t.Fatal(err)
	}
	atts, _ = s.Attempts(ctx, "r1", "a")
	if atts[1].ResetAt == nil || atts[1].Waited() {
		t.Fatalf("attempt 2 = %+v", atts[1])
	}
	// The operator's retry restarts the cumulative wait.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Failed, To: runmodel.Pending,
		Event: "task.pending", At: at, Task: runmodel.TaskChanges{ResetRateLimitWait: true}}); err != nil {
		t.Fatal(err)
	}
	recs, _ = s.TaskRuns(ctx, "r1")
	if recs[0].RateLimitWaited != 0 {
		t.Fatalf("waited after retry = %s", recs[0].RateLimitWaited)
	}
}

// A binary that knows only migrations up to 18 refuses a database at 19.
func TestOlderBinaryRefusesMigration19(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:18]
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE version > 19`); err != nil {
		t.Fatal(err)
	}
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 19 is newer than this binary supports (18)") {
		t.Fatalf("err = %v", err)
	}
}
