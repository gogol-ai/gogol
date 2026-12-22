package cassette

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// fakeStore serves one run of one task for Compare.
type fakeStore struct {
	run   runmodel.RunRecord
	atts  []runmodel.AttemptRecord
	tasks []runmodel.TaskRecord
	other map[string][]runmodel.AttemptRecord // attempts of tasks other than a
}

func (f fakeStore) GetRun(context.Context, string) (runmodel.RunRecord, error) { return f.run, nil }
func (f fakeStore) Attempts(_ context.Context, _, task string) ([]runmodel.AttemptRecord, error) {
	if task != "a" {
		return f.other[task], nil
	}
	return f.atts, nil
}
func (f fakeStore) Checks(context.Context, int64) ([]runmodel.CheckRecord, error)  { return nil, nil }
func (f fakeStore) Events(context.Context, string) ([]runmodel.EventRecord, error) { return nil, nil }
func (f fakeStore) TaskRuns(context.Context, string) ([]runmodel.TaskRecord, error) {
	return f.tasks, nil
}

func compareOf(t *testing.T, x ExpectedAttempt, r ExpectedReview, a runmodel.AttemptRecord) *Comparison {
	t.Helper()
	c := &Cassette{ID: strings.Repeat("c", 64), Manifest: Manifest{
		Expected: Expected{Attempts: []ExpectedAttempt{x}, Reviews: []ExpectedReview{r}, Status: "failed"}}}
	s := fakeStore{run: runmodel.RunRecord{ID: "r", Status: runmodel.RunFailed}, atts: []runmodel.AttemptRecord{a}}
	cmp, err := Compare(context.Background(), s, c, "r", t.TempDir(), gitrepo.New(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return cmp
}

func hasDiff(cmp *Comparison, part string) bool {
	for _, d := range cmp.Differences {
		if strings.Contains(d, part) {
			return true
		}
	}
	return false
}

// Whole hashes are compared; two that share their first twelve digits are
// not the same (the display is short, the comparison is not).
func TestCompareUsesWholeHashes(t *testing.T) {
	head := strings.Repeat("a", 12)
	rec, rep := head+strings.Repeat("0", 52), head+strings.Repeat("1", 52)
	x := ExpectedAttempt{Task: "a", Attempt: 1, Outcome: "succeeded", RollbackFrom: 1, RollbackBefore: rec, RollbackAfter: rec}
	a := runmodel.AttemptRecord{N: 1, TaskID: "a", Outcome: executor.OutcomeSucceeded, RollbackFrom: 1,
		Rollback: &runmodel.RollbackRecord{TreeBefore: rep, TreeAfter: rec}}
	cmp := compareOf(t, x, ExpectedReview{Task: "a", Attempt: 1, Outcome: "succeeded"}, a)
	if !hasDiff(cmp, "rollback tree before") {
		t.Fatalf("a difference beyond the twelfth digit was not found: %q", cmp.Differences)
	}
	if hasDiff(cmp, "rollback tree after") {
		t.Fatalf("equal hashes differ: %q", cmp.Differences)
	}
}

// Two reviews that failed the same way but with another error class differ.
func TestCompareReviewClass(t *testing.T) {
	x := ExpectedAttempt{Task: "a", Attempt: 1, Outcome: "succeeded"}
	r := ExpectedReview{Task: "a", Attempt: 1, Outcome: "failed", Class: "rate_limited"}
	a := runmodel.AttemptRecord{N: 1, TaskID: "a", Outcome: executor.OutcomeSucceeded,
		Review: &runmodel.ReviewRecord{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassFatal}}
	if cmp := compareOf(t, x, r, a); !hasDiff(cmp, "class rate_limited recorded, fatal replayed") {
		t.Fatalf("review class not compared: %q", cmp.Differences)
	}
	a.Review.ErrorClass = "rate_limited"
	if cmp := compareOf(t, x, r, a); hasDiff(cmp, "class") {
		t.Fatalf("equal classes differ: %q", cmp.Differences)
	}
}

// An injected attempt is compared on outcome, class, verdict
// and wait only; after a fault that ends its task, marked attempts, reviews
// and the final status are not compared, and the output says so.
func TestCompareInjected(t *testing.T) {
	fin := mustTime(t, "2026-12-14T10:00:00Z")
	wait := fin.Add(40*time.Minute + 30*time.Second)
	x := ExpectedAttempt{Task: "a", Attempt: 1, Agent: true, Injected: FaultRateLimit, Outcome: "failed", Class: "rate_limited",
		WaitSeconds: (40*time.Minute + 30*time.Second).Seconds(), Tree: strings.Repeat("e", 64)}
	a := runmodel.AttemptRecord{N: 1, TaskID: "a", Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassRateLimited,
		FinishedAt: &fin, WaitUntil: &wait, TreeSHA256: strings.Repeat("f", 64)}
	cmp := compareOf(t, x, ExpectedReview{Task: "a", Attempt: 9, AfterInjection: true}, a)
	if len(cmp.Differences) != 0 {
		t.Fatalf("an injected attempt's tree was compared: %q", cmp.Differences)
	}
	short := fin.Add(time.Minute)
	a.WaitUntil = &short
	if cmp := compareOf(t, x, ExpectedReview{Task: "a", Attempt: 9, AfterInjection: true}, a); !hasDiff(cmp, "rate-limit wait of 40m30s expected, 1m0s replayed") {
		t.Fatalf("wait: %q", cmp.Differences)
	}

	// A fault that ends the task: the final status is not compared, nor a
	// review marked, and the cut-off is printed with the injection.
	c := &Cassette{ID: strings.Repeat("c", 64), Manifest: Manifest{
		Injections: []Injection{{Task: "a", Attempt: 1, Kind: FaultCut, Mode: ModeReplace, Exit: intPtr(1), EndsTask: true, From: strings.Repeat("d", 64)}},
		Edited:     true,
		Expected: Expected{Attempts: []ExpectedAttempt{
			{Task: "a", Attempt: 1, Agent: true, Injected: FaultCut, Outcome: "failed", Class: "unknown"},
			{Task: "a", Attempt: 2, Outcome: "succeeded", AfterInjection: true}},
			Reviews: []ExpectedReview{{Task: "a", Attempt: 1, Outcome: "succeeded", AfterInjection: true}}, Status: "succeeded"}}}
	s := fakeStore{run: runmodel.RunRecord{ID: "r", Status: runmodel.RunFailed}, atts: []runmodel.AttemptRecord{
		{N: 1, TaskID: "a", Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassUnknown}}}
	cmp, err := Compare(context.Background(), s, c, "r", t.TempDir(), gitrepo.New(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cmp.Matches {
		t.Fatalf("differences: %q", cmp.Differences)
	}
	out := strings.Join(cmp.Lines(), "\n")
	for _, want := range []string{
		"Replay: the cassette was edited by hand (gogol cassette rehash); its recorded facts were not updated by gogol",
		"Replay: injected fault: cut at a attempt 1 (replace, exit 1, into cassette dddddddddddd)",
		"Replay: the injected fault at a attempt 1 ends the task; its later attempts, the facts of the tasks after it and the final status are not compared, only the task states it predicts",
		"match the recording",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Drift served after an injected fault is printed apart from accepted drift.
func TestLinesExpectedDrift(t *testing.T) {
	cmp := &Comparison{Cassette: "c", Matches: true, ExpectedDrifts: []string{"task a attempt 2: prompt sha256 x recorded, y replayed (first difference at line 3)"}}
	out := strings.Join(cmp.Lines(), "\n")
	if !strings.Contains(out, "Replay: expected prompt drift after the injected fault: task a attempt 2") || strings.Contains(out, "prompt drift accepted") {
		t.Fatalf("lines:\n%s", out)
	}
}
