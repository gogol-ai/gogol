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

func u64(v int64) *int64 { return &v }

func usagePayload(t *testing.T, s *Store, run string) map[string]any {
	t.Helper()
	evs, err := s.Events(context.Background(), run)
	if err != nil || len(evs) == 0 {
		t.Fatalf("events: %v %v", evs, err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(evs[len(evs)-1].Payload), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Codex review stored, Unknown usage stored as unknown.
func TestUsageStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a", "b")
	cost := 0.5
	review := &runmodel.ReviewRecord{Runner: "codex", Model: "gpt-x", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictPass,
		StartedAt: time.Now(), FinishedAt: time.Now(), TreeSHA256: "t",
		Usage:              &executor.Usage{Input: u64(14427), CacheRead: u64(64128), CacheWrite: u64(0), Output: u64(253), Reasoning: u64(0)},
		CostEstimateMicros: u64(28580)}
	for _, tr := range []runmodel.Transition{
		start("r1", "a"),
		{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded", At: time.Now(),
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, CostUSD: &cost,
				Usage: &executor.Usage{Input: u64(18), Output: u64(6651)}, Review: review}},
	} {
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	p := usagePayload(t, s, "r1")
	if p["review_cost_estimate_usd"] != 0.02858 || p["review_cost_usd"] != nil || p["cost_usd"] != 0.5 || p["cost_estimate_usd"] != nil {
		t.Fatalf("payload = %v", p)
	}
	ru, _ := p["review_usage"].(map[string]any)
	if len(ru) != 5 || ru["input"] != float64(14427) || ru["cache_write"] != float64(0) {
		t.Fatalf("review_usage = %v", p["review_usage"])
	}
	// Unknown kinds are left out of the event, not written as zero.
	if u, _ := p["usage"].(map[string]any); len(u) != 2 || u["input"] != float64(18) || u["output"] != float64(6651) {
		t.Fatalf("usage = %v", p["usage"])
	}
	atts, err := s.Attempts(ctx, "r1", "a")
	if err != nil {
		t.Fatal(err)
	}
	a := atts[0]
	if a.Usage == nil || *a.Usage.Input != 18 || a.Usage.CacheRead != nil || a.CostEstimateMicros != nil {
		t.Fatalf("attempt usage %+v estimate %v", a.Usage, a.CostEstimateMicros)
	}
	r := a.Review
	if r == nil || r.CostUSD != nil || r.CostEstimateMicros == nil || *r.CostEstimateMicros != 28580 ||
		r.Usage == nil || *r.Usage.Input != 14427 || *r.Usage.CacheRead != 64128 || *r.Usage.CacheWrite != 0 || *r.Usage.Output != 253 || *r.Usage.Reasoning != 0 {
		t.Fatalf("review = %+v", r)
	}

	// No usage: stored as unknown (NULL), no usage in the event.
	for _, tr := range []runmodel.Transition{
		start("r1", "b"),
		{RunID: "r1", TaskID: "b", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: time.Now(),
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeTimeout, ErrorClass: executor.ClassStalled}},
	} {
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	if p := usagePayload(t, s, "r1"); p["usage"] != nil || p["cost_estimate_usd"] != nil {
		t.Fatalf("payload = %v", p)
	}
	var usage, est any
	if err := s.db.QueryRow(`SELECT usage, cost_estimate_micros FROM task_attempts WHERE task_id = 'b'`).Scan(&usage, &est); err != nil || usage != nil || est != nil {
		t.Fatalf("columns = %v %v %v", usage, est, err)
	}
	verifyChain(t, s, "r1")
}

// State directory from before, Run resumed across the
// upgrade; Run from before. Attempts and reviews recorded at
// schema 23 read as unknown usage with no estimate after the upgrade, the
// chain of their events still verifies, and a new attempt after the upgrade
// extends it.
func TestUsageMigrationFrom23(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "old", "a", "b")
	cost := 0.25
	for _, tr := range []runmodel.Transition{
		start("old", "a"),
		{RunID: "old", TaskID: "a", From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded", At: time.Now(),
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, CostUSD: &cost,
				Review: &runmodel.ReviewRecord{Runner: "codex", Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictPass,
					StartedAt: time.Now(), TreeSHA256: "t"}}},
	} {
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	before := verifyChain(t, s, "old")
	// As if an older build had written them: the columns did not exist.
	rollback(t, s, 23)
	s.Close()

	s = open(t, path) // migrates 23 -> latest
	var v int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("version = %d, %v", v, err)
	}
	atts, err := s.Attempts(ctx, "old", "a")
	if err != nil || len(atts) != 1 {
		t.Fatalf("attempts: %v %v", atts, err)
	}
	a := atts[0]
	if a.Usage != nil || a.CostEstimateMicros != nil || a.CostUSD == nil || *a.CostUSD != 0.25 ||
		a.Review == nil || a.Review.Usage != nil || a.Review.CostEstimateMicros != nil {
		t.Fatalf("old attempt = %+v review %+v", a, a.Review)
	}
	if after := verifyChain(t, s, "old"); !reflect.DeepEqual(after, before) {
		t.Fatalf("report before %+v after %+v", before, after)
	}
	// Resumed across the upgrade: a new attempt (its frozen runner has no
	// usage mapping, so no usage) extends the chain.
	for _, tr := range []runmodel.Transition{
		start("old", "b"),
		{RunID: "old", TaskID: "b", From: runmodel.Running, To: runmodel.Succeeded, Event: "task.succeeded", At: time.Now(),
			FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded}},
	} {
		if _, err := s.Transition(ctx, tr); err != nil {
			t.Fatal(err)
		}
	}
	if r := verifyChain(t, s, "old"); !r.OK() || r.Chained != before.Chained+2 {
		t.Fatalf("report = %+v (before %+v)", r, before)
	}
	if p := usagePayload(t, s, "old"); p["usage"] != nil || p["cost_estimate_usd"] != nil {
		t.Fatalf("payload = %v", p)
	}
}
