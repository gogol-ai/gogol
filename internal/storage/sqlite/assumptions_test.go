package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Assumption approval: what the store keeps of it.

func startAttempt(t *testing.T, s *Store, run, task string, from runmodel.TaskState) {
	t.Helper()
	if _, err := s.Transition(context.Background(), runmodel.Transition{RunID: run, TaskID: task, From: from, To: runmodel.Running,
		Event: "task.running", At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}); err != nil {
		t.Fatal(err)
	}
}

func report(decisions ...string) *runmodel.AssumptionReport {
	r := &runmodel.AssumptionReport{Entries: []runmodel.AssumptionEntry{}}
	for _, d := range decisions {
		r.Entries = append(r.Entries, runmodel.AssumptionEntry{Decision: d, Reason: "the spec is silent", Impact: "internal/x.go"})
	}
	return r
}

// wait ends attempt n of the task waiting for decisions on what the worker
// and the reviewer reported.
func wait(t *testing.T, s *Store, run, task string, n int, worker, reviewer *runmodel.AssumptionReport) {
	t.Helper()
	if _, err := s.Transition(context.Background(), runmodel.Transition{RunID: run, TaskID: task, From: runmodel.Running, To: runmodel.NeedsHuman,
		Event: "task.needs_human", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: n, Outcome: executor.OutcomeSucceeded,
			Verdict: runmodel.VerdictPass, WaitCause: runmodel.WaitAssumptions, Assumptions: worker, ReviewAssumptions: reviewer,
			AssumptionsState: runmodel.AssumptionOpen}}); err != nil {
		t.Fatal(err)
	}
}

func lastEvent(t *testing.T, s *Store, run string) (typ, payload string) {
	t.Helper()
	evs, err := s.Events(context.Background(), run)
	if err != nil || len(evs) == 0 {
		t.Fatalf("events: %v", err)
	}
	return evs[len(evs)-1].Type, evs[len(evs)-1].Payload
}

func TestAssumptionsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	startAttempt(t, s, "r", "a", runmodel.Pending)
	wait(t, s, "r", "a", 1, report("dates are ISO 8601", "an empty list is an error"), report("the limit is inclusive"))

	got, err := s.Assumptions(ctx, "r", "a")
	if err != nil {
		t.Fatal(err)
	}
	sum := func(d string) string { return runmodel.AssumptionHash(d, "the spec is silent", "internal/x.go") }
	want := []runmodel.Assumption{
		{ID: "a1.1", Source: runmodel.AssumptionWorker, Position: 1, Decision: "dates are ISO 8601"},
		{ID: "a1.2", Source: runmodel.AssumptionWorker, Position: 2, Decision: "an empty list is an error"},
		{ID: "r1.1", Source: runmodel.AssumptionReviewer, Position: 1, Decision: "the limit is inclusive"},
	}
	for i := range want {
		want[i].RunID, want[i].TaskID, want[i].Attempt = "r", "a", 1
		want[i].Reason, want[i].Impact, want[i].State = "the spec is silent", "internal/x.go", runmodel.AssumptionOpen
		want[i].SHA256 = sum(want[i].Decision)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("assumptions =\n%+v\nwant\n%+v", got, want)
	}
	atts, err := s.Attempts(ctx, "r", "a")
	if err != nil {
		t.Fatal(err)
	}
	a := atts[0]
	if a.WaitCause != runmodel.WaitAssumptions || a.AssumptionsReported == nil || *a.AssumptionsReported != 2 ||
		a.ReviewAssumptionsReported == nil || *a.ReviewAssumptionsReported != 1 || a.AssumptionsCheck != nil {
		t.Fatalf("attempt = %+v", a)
	}
	typ, p := lastEvent(t, s, "r")
	for _, part := range []string{`"cause":"assumptions"`,
		`"assumptions":[{"id":"a1.1","sha256":"` + sum("dates are ISO 8601") + `"},{"id":"a1.2","sha256":"` + sum("an empty list is an error") + `"}]`,
		`"review_assumptions":[{"id":"r1.1","sha256":"` + sum("the limit is inclusive") + `"}]`} {
		if typ != "task.needs_human" || !strings.Contains(p, part) {
			t.Errorf("event %s lacks %s: %s", typ, part, p)
		}
	}
}

// An empty report is recorded as one: a count of zero and an empty list in
// the event; no report leaves both unset. The default state is record.
func TestAssumptionsEmptyAndMissingReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "empty", "none", "failed")
	finish := func(task string, to runmodel.TaskState, event string, f *runmodel.AttemptFinish) {
		t.Helper()
		startAttempt(t, s, "r", task, runmodel.Pending)
		f.N, f.Outcome = 1, executor.OutcomeSucceeded
		if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: task, From: runmodel.Running, To: to, Event: event, At: time.Now(), FinishAttempt: f}); err != nil {
			t.Fatal(err)
		}
	}
	finish("empty", runmodel.Succeeded, "task.succeeded", &runmodel.AttemptFinish{Verdict: runmodel.VerdictPass, Assumptions: report()})
	if _, p := lastEvent(t, s, "r"); !strings.Contains(p, `"assumptions":[]`) || strings.Contains(p, "review_assumptions") || strings.Contains(p, `"cause"`) {
		t.Errorf("empty report: %s", p)
	}
	if atts, _ := s.Attempts(ctx, "r", "empty"); atts[0].AssumptionsReported == nil || *atts[0].AssumptionsReported != 0 ||
		atts[0].ReviewAssumptionsReported != nil || atts[0].WaitCause != "" {
		t.Errorf("empty report: %+v", atts[0])
	}

	finish("none", runmodel.Succeeded, "task.succeeded", &runmodel.AttemptFinish{Verdict: runmodel.VerdictPass})
	if _, p := lastEvent(t, s, "r"); strings.Contains(p, "assumptions") {
		t.Errorf("no report: %s", p)
	}
	if atts, _ := s.Attempts(ctx, "r", "none"); atts[0].AssumptionsReported != nil {
		t.Errorf("no report: %+v", atts[0])
	}

	// A failed check after a valid report: the rows are a record.
	finish("failed", runmodel.Failed, "task.failed", &runmodel.AttemptFinish{Verdict: runmodel.VerdictPass, ErrorClass: executor.ClassUnmet, Assumptions: report("x")})
	rows, err := s.Assumptions(ctx, "r", "failed")
	if err != nil || len(rows) != 1 || rows[0].State != runmodel.AssumptionRecord {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if _, p := lastEvent(t, s, "r"); !strings.Contains(p, `"assumptions":[{"id":"a1.1"`) {
		t.Errorf("failed check: %s", p)
	}
}

func TestAssumptionsCheckStored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	startAttempt(t, s, "r", "a", runmodel.Pending)
	check := &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 2, Field: "impact", Problem: "empty"}
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: time.Now(),
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictPass,
			ErrorClass: executor.ClassSchemaUnmet, Error: check.Reason(), AssumptionsCheck: check}}); err != nil {
		t.Fatal(err)
	}
	atts, err := s.Attempts(ctx, "r", "a")
	if err != nil || !reflect.DeepEqual(atts[0].AssumptionsCheck, check) || atts[0].ResultCheck != nil || atts[0].AssumptionsReported != nil {
		t.Fatalf("attempt = %+v, %v", atts[0], err)
	}
	if _, p := lastEvent(t, s, "r"); !strings.Contains(p, `"assumptions_check":"invalid_entry"`) || strings.Contains(p, "result_violations") {
		t.Errorf("event = %s", p)
	}
}

// The identifier is the primary key within the task: a second row of the
// same name is refused and nothing of its transition is stored.
func TestAssumptionsDuplicateIDRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	startAttempt(t, s, "r", "a", runmodel.Pending)
	if _, err := s.db.Exec(`INSERT INTO task_assumptions(run_id, task_id, attempt, id, source, position, decision, reason, impact, sha256, state)
		VALUES ('r', 'a', 1, 'a1.1', 'worker', 1, 'd', 'r', 'i', 'h', 'record')`); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.Events(ctx, "r")
	_, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.Running, To: runmodel.NeedsHuman, Event: "task.needs_human", At: time.Now(),
		FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, Assumptions: report("x")}})
	if err == nil || !strings.Contains(err.Error(), "assumption a1.1 of r/a") {
		t.Fatalf("err = %v", err)
	}
	if atts, _ := s.Attempts(ctx, "r", "a"); atts[0].Outcome != "" || atts[0].AssumptionsReported != nil {
		t.Errorf("attempt changed despite rollback: %+v", atts[0])
	}
	if after, _ := s.Events(ctx, "r"); len(after) != len(evs) {
		t.Errorf("events = %d, want %d", len(after), len(evs))
	}
}

func TestAssumptionsUpgradeFrom25(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 25)
	newRun(t, s, "old", "a")
	startAttempt(t, s, "old", "a", runmodel.Pending)
	// A wait as an older build stored it: no cause.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.Running, To: runmodel.NeedsHuman, Event: "task.needs_human",
		At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictHuman}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path) // migrates 25 -> 26
	atts, err := s.Attempts(ctx, "old", "a")
	if err != nil {
		t.Fatal(err)
	}
	if a := atts[0]; a.WaitCause != "" || a.AssumptionsReported != nil || a.ReviewAssumptionsReported != nil || a.AssumptionsCheck != nil {
		t.Fatalf("old attempt = %+v", a)
	}
	if rows, err := s.Assumptions(ctx, "old", "a"); err != nil || len(rows) != 0 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	// The old wait is approved as before.
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "old", TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Succeeded,
		Event: "task.approved", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestDecideAssumptionsOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a", "b")
	for _, task := range []string{"a", "b"} {
		startAttempt(t, s, "r", task, runmodel.Pending)
		wait(t, s, "r", task, 1, report("one", "two"), nil)
	}
	at := time.Now()
	one := 1
	accept := runmodel.AssumptionDecisions{
		Decisions: []runmodel.AssumptionDecision{{ID: "a1.1", Accept: true}, {ID: "a1.2", Accept: true}},
		Decided:   map[string]any{"attempt": 1, "accepted": []string{"a1.1", "a1.2"}},
		Then: runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Succeeded, Event: "task.assumptions_accepted", At: at,
			Attempts: runmodel.AttemptChanges{Anchor: &runmodel.AttemptAnchor{N: 1, CommitSHA: "c0ffee", CommitNew: true}}},
	}
	reject := runmodel.AssumptionDecisions{
		Decisions: []runmodel.AssumptionDecision{{ID: "a1.1", Accept: true}, {ID: "a1.2", Answer: "use UTC"}},
		Decided:   map[string]any{"attempt": 1, "accepted": []string{"a1.1"}, "rejected": []string{"a1.2"}},
		Then: runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.NeedsHuman, To: runmodel.Pending, Event: "task.pending", At: at,
			Detail: map[string]any{"reason": "assumption_rejected"}, Task: runmodel.TaskChanges{MaxAttempts: &one}},
	}
	before, _ := s.Events(ctx, "r")

	// A second file that cannot be applied leaves the first unapplied too.
	for name, bad := range map[string]runmodel.AssumptionDecisions{
		"unknown id":    {Decisions: []runmodel.AssumptionDecision{{ID: "a1.1", Accept: true}, {ID: "a9.9", Answer: "x"}}, Then: reject.Then},
		"one left open": {Decisions: reject.Decisions[1:], Then: reject.Then},
		"decided twice": {Decisions: append(append([]runmodel.AssumptionDecision{}, reject.Decisions...), reject.Decisions[0]), Then: reject.Then},
		// The transition is the one the decisions mean, whoever calls.
		"another transition":      {Decisions: reject.Decisions, Then: runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.Running, To: runmodel.Failed, Event: "task.failed", At: at}},
		"a rejection that passes": {Decisions: reject.Decisions, Then: runmodel.Transition{RunID: "r", TaskID: "b", From: runmodel.NeedsHuman, To: runmodel.Succeeded, Event: "task.assumptions_accepted", At: at}},
		"an acceptance that runs": {Decisions: accept.Decisions, Then: reject.Then},
		"no decision":             {Then: reject.Then},
	} {
		err := s.DecideAssumptions(ctx, []runmodel.AssumptionDecisions{accept, bad})
		if conflict := name == "unknown id" || name == "one left open" || name == "decided twice"; err == nil || errors.Is(err, runmodel.ErrStateConflict) != conflict {
			t.Fatalf("%s: err = %v", name, err)
		}
		for _, task := range []string{"a", "b"} {
			rows, _ := s.Assumptions(ctx, "r", task)
			for _, r := range rows {
				if r.State != runmodel.AssumptionOpen || r.DecidedAt != nil || r.Answer != "" {
					t.Fatalf("%s: %s/%s changed: %+v", name, task, r.ID, r)
				}
			}
		}
		if tasks, _ := s.TaskRuns(ctx, "r"); tasks[0].State != runmodel.NeedsHuman || tasks[1].State != runmodel.NeedsHuman {
			t.Fatalf("%s: tasks = %+v", name, tasks)
		}
		if after, _ := s.Events(ctx, "r"); len(after) != len(before) {
			t.Fatalf("%s: events = %d, want %d", name, len(after), len(before))
		}
	}

	if err := s.DecideAssumptions(ctx, []runmodel.AssumptionDecisions{accept, reject}); err != nil {
		t.Fatal(err)
	}
	tasks, _ := s.TaskRuns(ctx, "r")
	if tasks[0].State != runmodel.Succeeded || tasks[1].State != runmodel.Pending || tasks[1].MaxAttempts == nil || *tasks[1].MaxAttempts != 1 {
		t.Fatalf("tasks = %+v", tasks)
	}
	rows, _ := s.Assumptions(ctx, "r", "b")
	if rows[0].State != runmodel.AssumptionAccepted || rows[1].State != runmodel.AssumptionRejected || rows[1].Answer != "use UTC" ||
		rows[0].DecidedAt == nil || rows[1].DecidedAt == nil {
		t.Fatalf("rows of b = %+v", rows)
	}
	if atts, _ := s.Attempts(ctx, "r", "a"); atts[0].CommitSHA != "c0ffee" || !atts[0].CommitNew {
		t.Fatalf("attempt of a = %+v", atts[0])
	}
	after, _ := s.Events(ctx, "r")
	var types []string
	for _, e := range after[len(before):] {
		types = append(types, e.TaskID+":"+e.Type)
	}
	if want := []string{"a:task.assumptions_decided", "a:task.assumptions_accepted", "b:task.assumptions_decided", "b:task.pending"}; !reflect.DeepEqual(types, want) {
		t.Fatalf("events = %v, want %v", types, want)
	}
	// Decided once: the same batch again is refused.
	if err := s.DecideAssumptions(ctx, []runmodel.AssumptionDecisions{accept}); !errors.Is(err, runmodel.ErrStateConflict) {
		t.Fatalf("second time: %v", err)
	}
}

// A retry or a rejection of the task ends the wait without decisions.
func TestUndecideAssumptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r", "a")
	startAttempt(t, s, "r", "a", runmodel.Pending)
	wait(t, s, "r", "a", 1, report("one"), report("two"))
	if _, err := s.Transition(ctx, runmodel.Transition{RunID: "r", TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Pending, Event: "task.pending",
		At: time.Now(), Task: runmodel.TaskChanges{UndecideAssumptions: true}}); err != nil {
		t.Fatal(err)
	}
	startAttempt(t, s, "r", "a", runmodel.Pending)
	wait(t, s, "r", "a", 2, report("three"), nil)
	rows, err := s.Assumptions(ctx, "r", "a")
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	states := map[string]runmodel.AssumptionState{}
	for _, r := range rows {
		states[r.ID] = r.State
	}
	want := map[string]runmodel.AssumptionState{"a1.1": runmodel.AssumptionUndecided, "r1.1": runmodel.AssumptionUndecided, "a2.1": runmodel.AssumptionOpen}
	if !reflect.DeepEqual(states, want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
}
