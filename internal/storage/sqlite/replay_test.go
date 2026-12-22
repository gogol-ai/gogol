package sqlite

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func createdPayload(t *testing.T, s *Store, run string) map[string]any {
	t.Helper()
	var payload string
	if err := s.db.QueryRow(`SELECT payload FROM execution_events WHERE run_id = ? AND type = 'run.created'`, run).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// a replayed run stores its marker in the column and in
// run.created; a real run has NULL and no key.
func TestReplayMarkerRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	m := &runmodel.ReplayMarker{Cassette: "c0ffee" + "00000000000000000000000000000000000000000000000000000000ab", SourceRun: "20261214-000000-aaaaaa", AllowPromptDrift: true}
	if err := s.CreateRun(ctx, runmodel.NewRun{ID: "rep", Name: "wf", WorkDir: "/tmp", Snapshot: []byte(`{}`), SHA256: "abc",
		TaskIDs: []string{"a"}, At: time.Now(), Replay: m}); err != nil {
		t.Fatal(err)
	}
	newRun(t, s, "real", "a")
	r, err := s.GetRun(ctx, "rep")
	if err != nil || r.Replay == nil || *r.Replay != *m {
		t.Fatalf("replayed run marker = %+v %v", r.Replay, err)
	}
	if r, err := s.GetRun(ctx, "real"); err != nil || r.Replay != nil {
		t.Fatalf("real run marker = %+v %v", r.Replay, err)
	}
	var col *string
	if err := s.db.QueryRow(`SELECT replay FROM workflow_runs WHERE id = 'real'`).Scan(&col); err != nil || col != nil {
		t.Fatalf("real run column = %v %v", col, err)
	}
	want := map[string]any{"cassette": m.Cassette, "source_run": m.SourceRun, "allow_prompt_drift": true}
	if got := createdPayload(t, s, "rep")["replay"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("run.created replay = %v", got)
	}
	if _, ok := createdPayload(t, s, "real")["replay"]; ok {
		t.Fatal("a real run's run.created has a replay key")
	}
	verifyChain(t, s, "rep")
}

// Runs recorded before migration 25 read as real runs, their
// journal chain verifies unchanged after the upgrade, and a new event
// extends it.
func TestReplayMigrationFrom24(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "old", "a", "b")
	if _, err := s.Transition(ctx, start("old", "a")); err != nil {
		t.Fatal(err)
	}
	before := verifyChain(t, s, "old")
	rollback(t, s, 24)
	s.Close()

	s = open(t, path) // migrates 24 -> the latest
	var v int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("version = %d, %v", v, err)
	}
	r, err := s.GetRun(ctx, "old")
	if err != nil || r.Replay != nil {
		t.Fatalf("old run = %+v %v", r.Replay, err)
	}
	if after := verifyChain(t, s, "old"); !reflect.DeepEqual(after, before) {
		t.Fatalf("report before %+v after %+v", before, after)
	}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded,
		Event: "task.succeeded", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded}}); err != nil {
		t.Fatal(err)
	}
	if r := verifyChain(t, s, "old"); !r.OK() || r.Chained != before.Chained+1 {
		t.Fatalf("report = %+v (before %+v)", r, before)
	}
}
