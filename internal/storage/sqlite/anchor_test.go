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

// Migration 20: attempts and runs from before read as having no
// anchor and not making run commits.
func TestAnchorMigrationFrom19(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 19)
	newRun(t, s, "old", "a")
	if _, err := s.db.Exec(`UPDATE workflow_runs SET worktree_root = '/wt', worktree_branch = 'gogol/old', base_commit = 'abc' WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE task_attempts SET outcome = 'succeeded' WHERE run_id = 'old'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 19 -> 20
	r, err := s.GetRun(ctx, "old")
	if err != nil || r.RunCommits || r.Worktree == nil {
		t.Fatalf("old run: %+v, %v", r, err)
	}
	atts, err := s.Attempts(ctx, "old", "a")
	if err != nil || atts[0].TreeSHA256 != "" || atts[0].CommitSHA != "" || atts[0].CommitNew || atts[0].ApprovedTreeSHA256 != "" {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}
}

// A binary that knows only migrations up to 19 refuses a database at 20.
func TestOlderBinaryRefusesMigration20(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:19]
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE version > 20`); err != nil {
		t.Fatal(err)
	}
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 20 is newer than this binary supports (19)") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunCommitsStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	for id, commits := range map[string]bool{"wt": true, "plain": false} {
		if err := s.CreateRun(ctx, runmodel.NewRun{ID: id, Name: "wf", WorkDir: "/tmp", Snapshot: []byte(`{}`), SHA256: "abc",
			TaskIDs: []string{"a"}, At: time.Now(), RunCommits: commits}); err != nil {
			t.Fatal(err)
		}
		if r, err := s.GetRun(ctx, id); err != nil || r.RunCommits != commits {
			t.Errorf("run %s: RunCommits %v, %v", id, r.RunCommits, err)
		}
	}
}

func lastPayload(t *testing.T, s *Store, run string) map[string]any {
	t.Helper()
	evs, err := s.Events(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(evs[len(evs)-1].Payload), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAnchorStoredWithTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b", "c")
	start := func(task string) {
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: task, From: runmodel.Pending, To: runmodel.Running,
			Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
			t.Fatal(err)
		}
	}
	tree, sha := strings.Repeat("ab", 32), strings.Repeat("c", 40)
	start("a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			TreeSHA256: tree, CommitSHA: sha, CommitNew: true, PreviousCommitMissing: "dead"}}); err != nil {
		t.Fatal(err)
	}
	atts, _ := s.Attempts(ctx, "r", "a")
	if a := atts[0]; a.TreeSHA256 != tree || a.CommitSHA != sha || !a.CommitNew {
		t.Errorf("attempt = %+v", a)
	}
	p := lastPayload(t, s, "r")
	if p["tree_sha256"] != tree || p["commit"] != sha || p["commit_new"] != true || p["previous_commit_missing"] != "dead" {
		t.Errorf("payload = %v", p)
	}

	// An existing head recorded: commit_new false; and an approval's anchor
	// on the finished attempt.
	start("b")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.Running, To: runmodel.NeedsHuman,
		Event: "task.needs_human", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			TreeSHA256: tree}}); err != nil {
		t.Fatal(err)
	}
	if p := lastPayload(t, s, "r"); p["tree_sha256"] != tree || p["commit"] != nil {
		t.Errorf("needs_human payload = %v", p)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.NeedsHuman, To: runmodel.Succeeded,
		Event: "task.approved", At: time.Now(), Attempts: runmodel.AttemptChanges{Anchor: &runmodel.AttemptAnchor{N: 1, CommitSHA: sha, CommitNew: false, ApprovedTree: "ff"}}}); err != nil {
		t.Fatal(err)
	}
	atts, _ = s.Attempts(ctx, "r", "b")
	if a := atts[0]; a.TreeSHA256 != tree || a.CommitSHA != sha || a.CommitNew || a.ApprovedTreeSHA256 != "ff" {
		t.Errorf("approved attempt = %+v", a)
	}

	// An unrecorded commit found by recovery.
	start("c")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "c", From: runmodel.Running, To: runmodel.Interrupted,
		Event: "task.interrupted", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeUnknown,
			CommitSHA: sha, CommitNew: true, UnrecordedCommit: true}}); err != nil {
		t.Fatal(err)
	}
	if p := lastPayload(t, s, "r"); p["unrecorded_commit"] != sha || p["commit"] != nil {
		t.Errorf("interrupted payload = %v", p)
	}
}

// A transition that fails stores no part of the anchor.
func TestAnchorRolledBackWithTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Pending, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
	bad := runmodel.OutputRecord{Name: "x", Kind: runmodel.OutputFile, Path: "p", Size: 1, SHA256: "s"}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			TreeSHA256: "t", CommitSHA: "c", CommitNew: true},
		Attempts: runmodel.AttemptChanges{Outputs: &runmodel.AttemptOutputs{N: 1, Records: []runmodel.OutputRecord{bad, bad}}}}); err == nil {
		t.Fatal("duplicate output accepted")
	}
	atts, _ := s.Attempts(ctx, "r", "a")
	if a := atts[0]; a.Outcome != "" || a.TreeSHA256 != "" || a.CommitSHA != "" {
		t.Errorf("anchor stored despite rollback: %+v", a)
	}
	// An anchor for an attempt that is not finished fails the transition.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Failed,
		Event: "task.failed", At: time.Now(), Attempts: runmodel.AttemptChanges{Anchor: &runmodel.AttemptAnchor{N: 1, CommitSHA: "c"}}}); err == nil {
		t.Error("anchor on an open attempt accepted")
	}
	if recs, _ := s.TaskRuns(ctx, "r"); recs[0].State != runmodel.Running {
		t.Errorf("state = %s", recs[0].State)
	}
}
