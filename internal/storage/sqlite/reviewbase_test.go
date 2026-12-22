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

// finishReviewed starts and ends attempt 1 of task in run with review rv.
func finishReviewed(t *testing.T, s *Store, run, task string, rv *runmodel.ReviewRecord) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: run, TaskID: task, From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: run, TaskID: task, From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			Review: rv}}); err != nil {
		t.Fatal(err)
	}
}

// Migration 21: a review recorded before reads as having its
// diff against the start of its own attempt, with no base tree hash.
func TestReviewBaseMigrationFrom20(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 20)
	newRun(t, s, "old", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO attempt_reviews(attempt_id, runner, outcome, error, started_at, tree_sha256, diff_bytes, changed_paths)
		SELECT id, 'codex', 'succeeded', '', '2026-12-01T00:00:00Z', 'h', 10, 2 FROM task_attempts WHERE run_id = 'old'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 20 -> 21
	atts, err := s.Attempts(ctx, "old", "a")
	if err != nil || len(atts) != 1 || atts[0].Review == nil {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}
	r := atts[0].Review
	if r.BaseAttempt != 0 || r.BaseTreeSHA256 != "" || r.AttemptChangedPaths != 0 || r.BetweenChangedPaths != nil || r.ChangedPaths != 2 {
		t.Errorf("old review = %+v", r)
	}
}

// The base is stored with the review and named in the completion event; a
// review without a base keeps the columns NULL and the event without keys.
func TestReviewBaseStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b", "c")
	base := strings.Repeat("cd", 32)
	between := 1
	finishReviewed(t, s, "r", "a", &runmodel.ReviewRecord{Runner: "codex", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictPass,
		StartedAt: time.Now(), TreeSHA256: "t", ChangedPaths: 3, BaseAttempt: 1, BaseTreeSHA256: base,
		AttemptChangedPaths: 0, BetweenChangedPaths: &between})
	finishReviewed(t, s, "r", "b", &runmodel.ReviewRecord{Runner: "codex", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictPass,
		StartedAt: time.Now(), TreeSHA256: "t", ChangedPaths: 1, BaseAttempt: 1, BaseTreeSHA256: base, AttemptChangedPaths: 1})
	finishReviewed(t, s, "r", "c", &runmodel.ReviewRecord{Runner: "codex", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictPass,
		StartedAt: time.Now(), TreeSHA256: "t", ChangedPaths: 1})
	get := func(task string) *runmodel.ReviewRecord {
		atts, err := s.Attempts(ctx, "r", task)
		if err != nil || atts[0].Review == nil {
			t.Fatalf("%s: %+v, %v", task, atts, err)
		}
		return atts[0].Review
	}
	if r := get("a"); r.BaseAttempt != 1 || r.BaseTreeSHA256 != base || r.ChangedPaths != 3 || r.AttemptChangedPaths != 0 ||
		r.BetweenChangedPaths == nil || *r.BetweenChangedPaths != 1 {
		t.Errorf("a: %+v", r)
	}
	if r := get("b"); r.BetweenChangedPaths != nil || r.AttemptChangedPaths != 1 {
		t.Errorf("b: between must read unknown: %+v", r)
	}
	if r := get("c"); r.BaseAttempt != 0 || r.BaseTreeSHA256 != "" {
		t.Errorf("c: %+v", r)
	}
	var nulls int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM attempt_reviews WHERE base_attempt IS NULL AND base_tree_sha256 IS NULL
		AND attempt_changed_paths IS NULL AND between_changed_paths IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("rows without a base = %d, %v", nulls, err)
	}
	evs, _ := s.Events(ctx, "r")
	var withBase, without int
	for _, ev := range evs {
		p := string(ev.Payload)
		if !strings.Contains(p, `"review_verdict"`) {
			continue
		}
		if strings.Contains(p, `"review_base_attempt":1`) && strings.Contains(p, `"review_base_tree_sha256":"`+base+`"`) {
			withBase++
		} else if !strings.Contains(p, "review_base") {
			without++
		}
	}
	if withBase != 2 || without != 1 {
		t.Errorf("events with base %d, without %d", withBase, without)
	}
}

// A binary that knows only migrations up to 20 refuses a database at 21.
func TestOlderBinaryRefusesMigration21(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:20]
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE version > 21`); err != nil {
		t.Fatal(err)
	}
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 21 is newer than this binary supports (20)") {
		t.Fatalf("err = %v", err)
	}
}
