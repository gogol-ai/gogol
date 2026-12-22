package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// RecordJudgement stores the bytes as given on the open attempt, appends a
// chained task.judged event and leaves the task's row alone.
func TestRecordJudgement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "build")
	if _, err := s.Transition(ctx, start("r", "build")); err != nil {
		t.Fatal(err)
	}
	before, _ := s.TaskRuns(ctx, "r")
	record := `{"version":1,"task":"build","attempt":1}`
	sum := rules.RecordSHA256(record)
	if err := s.RecordJudgement(ctx, "r", "build", 1, record, map[string]any{"attempt": 1, "record_sha256": sum}, time.Now()); err != nil {
		t.Fatal(err)
	}
	after, _ := s.TaskRuns(ctx, "r")
	if after[0].State != runmodel.Running || after[0].Attempts != before[0].Attempts {
		t.Fatalf("task row changed: %+v -> %+v", before, after)
	}
	atts, _ := s.Attempts(ctx, "r", "build")
	if atts[0].Judgement != record || atts[0].Outcome != "" {
		t.Fatalf("attempt = %+v", atts[0])
	}
	if rules.RecordSHA256(atts[0].Judgement) != sum {
		t.Error("stored bytes do not hash to record_sha256")
	}
	ev, ok, err := s.LastEvent(ctx, "r", runmodel.EventJudged)
	if err != nil || !ok || ev.TaskID != "build" || !strings.Contains(ev.Payload, sum) {
		t.Fatalf("event = %+v %v %v", ev, ok, err)
	}
	verifyChain(t, s, "r")
	// Once only, and only for an open attempt.
	if err := s.RecordJudgement(ctx, "r", "build", 1, record, nil, time.Now()); err == nil {
		t.Error("a second judgement was stored")
	}
	if err := s.RecordJudgement(ctx, "r", "build", 2, record, nil, time.Now()); err == nil {
		t.Error("a judgement of an attempt that does not exist was stored")
	}
}

func TestRecordJudgementRefusesFinishedAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "build")
	interrupted(t, s, "r", "build")
	if err := s.RecordJudgement(ctx, "r", "build", 1, "{}", nil, time.Now()); err == nil {
		t.Fatal("a finished attempt was judged")
	}
	evs, _ := s.Events(ctx, "r")
	for _, e := range evs {
		if e.Type == runmodel.EventJudged {
			t.Fatal("task.judged appended although refused")
		}
	}
}

// A binary that knows only migrations up to 29 refuses a database at 30,
// and attempts from before read as having no judgement.
func TestOlderBinaryRefusesMigration30(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 29)
	newRun(t, s, "old", "a")
	interrupted(t, s, "old", "a")
	s.Close()
	s = open(t, path)
	if atts, err := s.Attempts(context.Background(), "old", "a"); err != nil || atts[0].Judgement != "" {
		t.Fatalf("old attempt: %+v, %v", atts, err)
	}
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:29]
	err := s.migrate(context.Background())
	want := fmt.Sprintf("database schema version %d is newer than this binary supports (29)", len(saved))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v", err)
	}
}
