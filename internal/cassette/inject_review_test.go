package cassette

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// rateLimitedFirst makes attempt 1 of task a a rate-limited failure whose
// wait the cassette records as waited (true), not waited (false) or not at
// all (nil).
func rateLimitedFirst(waited *bool) func(*Manifest) {
	return func(m *Manifest) {
		for i := range m.Expected.Attempts {
			if x := &m.Expected.Attempts[i]; x.Task == "a" && x.Attempt == 1 {
				x.Outcome, x.Class, x.Verdict, x.RateLimitWaited = "failed", "rate_limited", "", waited
			}
		}
	}
}

func boolPtr(b bool) *bool { return &b }

// Review P1-1: a recorded rate limit uses an attempt unless gogol waited
// for its reset; a cassette that does not say is refused.
func TestInjectCountsRecordedRateLimit(t *testing.T) {
	two := func(wf *workflow.Workflow) { wf.Tasks[0].MaxAttempts = 2 }
	o := InjectOptions{Task: "a", Attempt: 2, Kind: FaultOverloaded, Mode: ModeInsert}

	// Not waited: attempt 1 counted, the fault is the last of max_attempts 2.
	c := injectSourceWith(t, two, rateLimitedFirst(boolPtr(false)), sampleTask{id: "a", runner: "claude", n: 2})
	_, err := inject(t, c, o)
	refusedWith(t, err, "ends the task")

	// Waited: attempt 1 not counted, the recorded attempt 2 still fits.
	c = injectSourceWith(t, two, rateLimitedFirst(boolPtr(true)), sampleTask{id: "a", runner: "claude", n: 2})
	if _, err := inject(t, c, o); err != nil {
		t.Fatalf("waited rate limit: %v", err)
	}

	// Unknown (an export from before the fact was recorded): refused.
	c = injectSourceWith(t, two, rateLimitedFirst(nil), sampleTask{id: "a", runner: "claude", n: 2})
	_, err = inject(t, c, o)
	refusedWith(t, err, "does not say whether gogol waited")
}

// Review P1-1: with max_rate_limit_wait 0s the reset is ignored, so the
// injected rate limit is a counted retry that does not wait.
func TestInjectRateLimitWaitDisabled(t *testing.T) {
	c := injectSource(t, func(wf *workflow.Workflow) { wf.Tasks[0].MaxRateLimitWait = 0 }, sampleTask{id: "a", runner: "claude", n: 1})
	out, err := inject(t, c, InjectOptions{Task: "a", Attempt: 1, Kind: FaultRateLimit, Mode: ModeInsert, ResetsIn: 40 * 60e9})
	if err != nil {
		t.Fatal(err)
	}
	x, _ := expectedAttempt(out.Manifest.Expected, "a", 1)
	if x.WaitSeconds != 0 || x.RateLimitWaited == nil || *x.RateLimitWaited {
		t.Errorf("injected attempt: wait %v, waited %v", x.WaitSeconds, x.RateLimitWaited)
	}
}

// Review P1-1: a reviewed attempt reserves 2 agent runs when it starts.
func TestInjectAgentRunsWithReview(t *testing.T) {
	reviewed := func(limit int) func(*workflow.Workflow) {
		return func(wf *workflow.Workflow) {
			wf.MaxAgentRuns = limit
			wf.Tasks[0].Review = &workflow.Review{Config: map[string]string{"runner": "claude"}}
		}
	}
	withReview := func(m *Manifest) {
		m.Expected.Reviews = append(m.Expected.Reviews, ExpectedReview{Task: "a", Attempt: 1, Outcome: "succeeded", Verdict: "pass"})
	}
	o := InjectOptions{Task: "a", Attempt: 1, Kind: FaultOverloaded, Mode: ModeInsert}
	// Kept: the fault 1, attempt 1 and its review 2; the fault reserves 2.
	c := injectSourceWith(t, reviewed(3), withReview, sampleTask{id: "a", runner: "claude", n: 1})
	_, err := inject(t, c, o)
	refusedWith(t, err, "max_agent_runs is 3")
	c = injectSourceWith(t, reviewed(4), withReview, sampleTask{id: "a", runner: "claude", n: 1})
	if _, err := inject(t, c, o); err != nil {
		t.Fatalf("max_agent_runs 4: %v", err)
	}
}

// Review P1-3, P2-4: a fault that ends its task predicts the task's state
// and its dependents' by their trigger rules.
func TestInjectPredictsTaskStates(t *testing.T) {
	c := injectSource(t, func(wf *workflow.Workflow) {
		wf.Tasks[1].TriggerRule = workflow.TriggerAllDone
	}, sampleTask{id: "a", runner: "claude", n: 1}, sampleTask{id: "cleanup", runner: "claude", deps: []string{"a"}, n: 1},
		sampleTask{id: "next", runner: "claude", deps: []string{"a"}, n: 1}, sampleTask{id: "free", runner: "claude", n: 1})
	states := func(out *Cassette) string {
		var b []string
		for _, x := range out.Manifest.Expected.Tasks {
			b = append(b, x.Task+"="+x.State)
		}
		return strings.Join(b, " ")
	}
	out, err := inject(t, c, InjectOptions{Task: "a", Attempt: 1, Kind: FaultCut, Mode: ModeReplace})
	if err != nil {
		t.Fatal(err)
	}
	if got := states(out); got != "a=failed cleanup=starts next=blocked" {
		t.Errorf("after a cut: %s", got)
	}
	out, err = inject(t, c, InjectOptions{Task: "a", Attempt: 1, Kind: FaultNoVerdict, Mode: ModeReplace})
	if err != nil {
		t.Fatal(err)
	}
	if got := states(out); got != "a=needs_human cleanup=pending next=pending" {
		t.Errorf("after a missing verdict: %s", got)
	}
}

// Review P2-5: an insertion before an earlier fault moves its number.
func TestInjectRenumbersEarlierInjections(t *testing.T) {
	c := injectSource(t, func(wf *workflow.Workflow) { wf.Tasks[0].MaxAttempts = 5 }, sampleTask{id: "a", runner: "claude", n: 2})
	first, err := inject(t, c, InjectOptions{Task: "a", Attempt: 2, Kind: FaultStall, Mode: ModeInsert})
	if err != nil {
		t.Fatal(err)
	}
	second, err := inject(t, first, InjectOptions{Task: "a", Attempt: 1, Kind: FaultOverloaded, Mode: ModeInsert})
	if err != nil {
		t.Fatal(err)
	}
	in := second.Manifest.Injections
	if len(in) != 2 || in[0].Kind != FaultStall || in[0].Attempt != 3 || in[1].Attempt != 1 {
		t.Fatalf("injections: %+v", in)
	}
	if ref := second.Manifest.Recordings; ref[2].Attempt != 3 || ref[2].Injected != FaultStall {
		t.Errorf("recording 3: %+v", ref[2])
	}
}

// compareTasks compares a replayed run of tasks a and x with expectations
// that an injected fault ended task a.
func compareTasks(t *testing.T, x ExpectedAttempt, tasks []ExpectedTask, st fakeStore) *Comparison {
	t.Helper()
	c := &Cassette{ID: strings.Repeat("c", 64), Manifest: Manifest{
		Injections: []Injection{{Task: "a", Attempt: 1, Kind: x.Injected, Mode: ModeReplace, EndsTask: true}},
		Expected:   Expected{Attempts: []ExpectedAttempt{x}, Status: "failed", Tasks: tasks}}}
	wf, _ := json.Marshal(workflow.Workflow{Name: "wf", Tasks: []workflow.Task{{ID: "a"}, {ID: "x"}}})
	st.run = runmodel.RunRecord{ID: "r", Status: runmodel.RunFailed, Snapshot: wf}
	cmp, err := Compare(context.Background(), st, c, "r", t.TempDir(), gitrepo.New(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return cmp
}

// Review P1-2, P1-3, P2-4: the injected attempt's rollback, the predicted
// task states, and strictness for tasks the fault did not touch.
func TestCompareAfterTerminalInjection(t *testing.T) {
	x := ExpectedAttempt{Task: "a", Attempt: 1, Agent: true, Injected: FaultCut, Outcome: "failed", Class: "unknown", RollbackFrom: 0}
	a := runmodel.AttemptRecord{TaskID: "a", N: 1, Outcome: "failed", ErrorClass: "unknown"}
	ok := []runmodel.TaskRecord{{TaskID: "a", State: runmodel.Failed}}
	if cmp := compareTasks(t, x, []ExpectedTask{{"a", "failed"}}, fakeStore{atts: []runmodel.AttemptRecord{a}, tasks: ok}); !cmp.Matches {
		t.Fatalf("a matching replay: %v", cmp.Differences)
	}

	// The task ends needs_human instead of failed.
	cmp := compareTasks(t, x, []ExpectedTask{{"a", "failed"}}, fakeStore{atts: []runmodel.AttemptRecord{a},
		tasks: []runmodel.TaskRecord{{TaskID: "a", State: runmodel.NeedsHuman}}})
	if !hasDiff(cmp, "a: state failed expected after the injected fault, needs_human replayed") {
		t.Errorf("state: %v", cmp.Differences)
	}

	// The rollback the injected attempt took over did not happen.
	rx := x
	rx.RollbackFrom, rx.RollbackTreesUnknown = 1, true
	cmp = compareTasks(t, rx, []ExpectedTask{{"a", "failed"}}, fakeStore{atts: []runmodel.AttemptRecord{a}, tasks: ok})
	if !hasDiff(cmp, "a attempt 1: rollback from attempt 1 recorded, none replayed") {
		t.Errorf("rollback: %v", cmp.Differences)
	}

	// An unrecorded attempt of a task the fault did not touch is reported.
	cmp = compareTasks(t, x, []ExpectedTask{{"a", "failed"}}, fakeStore{atts: []runmodel.AttemptRecord{a}, tasks: ok,
		other: map[string][]runmodel.AttemptRecord{"x": {{TaskID: "x", N: 1, Outcome: "succeeded"}}}})
	if !hasDiff(cmp, "x attempt 1: not in the recording, run in the replay") {
		t.Errorf("independent task: %v", cmp.Differences)
	}

	// A dependent that should start after the fault (all_done) did not.
	cmp = compareTasks(t, x, []ExpectedTask{{"a", "failed"}, {"x", TaskStarts}}, fakeStore{atts: []runmodel.AttemptRecord{a},
		tasks: []runmodel.TaskRecord{{TaskID: "a", State: runmodel.Failed}, {TaskID: "x", State: runmodel.Blocked}}})
	if !hasDiff(cmp, "x: starts after the injected fault (trigger rule), blocked in the replay") {
		t.Errorf("all_done dependent: %v", cmp.Differences)
	}
}
