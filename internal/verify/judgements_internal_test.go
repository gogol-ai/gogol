//go:build unix

package verify

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// judgedPlan is a run with one task whose attempt 1 was judged with j and
// ended by an event of type typ with payload fin.
func judgedPlan(t *testing.T, j rules.Judgement, typ string, fin map[string]any) *Plan {
	t.Helper()
	record, sum, err := j.Seal()
	if err != nil {
		t.Fatal(err)
	}
	fin["attempt"], fin["record_sha256"] = 1, sum
	evs := []Event{
		{Type: runmodel.EventProtocol, P: map[string]any{"judgement": float64(1)}},
		{Task: "a", Type: "task.running", P: map[string]any{"attempt": float64(1)}},
		{Task: "a", Type: runmodel.EventJudged, P: map[string]any{"attempt": float64(1), "record_sha256": sum, "tree_sha256": j.Anchor.Tree}},
		{Task: "a", Type: typ, P: fin},
	}
	for i := range evs {
		evs[i].Index = i
		for k, v := range evs[i].P {
			if n, ok := v.(int); ok {
				evs[i].P[k] = float64(n)
			}
		}
	}
	return &Plan{Events: evs, Attempts: map[string][]runmodel.AttemptRecord{"a": {{N: 1, Judgement: record, Outcome: "x"}}}}
}

func judgedOf(outcome executor.Outcome, class executor.ErrorClass) rules.Judgement {
	return rules.Judgement{Version: rules.JudgementVersion, Task: "a", Attempt: 1,
		Result: executor.Result{Outcome: outcome, ErrorClass: class}, Anchor: rules.JudgedAnchor{Tree: "t1"}}
}

func mismatches(items []Item) string {
	var b strings.Builder
	for _, it := range items {
		if it.Kind == KindMismatch {
			b.WriteString(it.What + ": " + it.Recorded + " -> " + it.Now + "\n")
		}
	}
	return b.String()
}

// The finish copies the judged result: any difference is a mismatch,
// an error_class on the ending event included.
func TestEvidenceVsEndingStrict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		j    rules.Judgement
		typ  string
		fin  map[string]any
		want string // substring of the mismatches, "" for none
	}{
		{"equal", judgedOf(executor.OutcomeSucceeded, ""), "task.succeeded",
			map[string]any{"outcome": "succeeded", "tree_sha256": "t1"}, ""},
		{"outcome hidden by error_class", judgedOf(executor.OutcomeSucceeded, ""), "task.failed",
			map[string]any{"outcome": "failed", "error_class": "transient", "tree_sha256": "t1"}, "outcome: succeeded -> failed"},
		{"error_class changed", judgedOf(executor.OutcomeFailed, executor.ClassTransient), "task.failed",
			map[string]any{"outcome": "failed", "error_class": "stalled", "tree_sha256": "t1"}, "error_class: transient -> stalled"},
		{"outcome missing", judgedOf(executor.OutcomeSucceeded, ""), "task.succeeded",
			map[string]any{"tree_sha256": "t1"}, "an ending event -> none"},
		{"tree missing", judgedOf(executor.OutcomeSucceeded, ""), "task.succeeded",
			map[string]any{"outcome": "succeeded"}, "tree: t1 -> absent"},
		{"verdict added", judgedOf(executor.OutcomeSucceeded, ""), "task.succeeded",
			map[string]any{"outcome": "succeeded", "tree_sha256": "t1", "verdict": "pass"}, "verdict: absent -> pass"},
		{"commit added", judgedOf(executor.OutcomeSucceeded, ""), "task.succeeded",
			map[string]any{"outcome": "succeeded", "tree_sha256": "t1", "commit": "c"}, "commit: absent -> c"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mismatches(judgementsVsEvents(judgedPlan(t, c.j, c.typ, c.fin), "a"))
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("mismatches:\n%s\nwant %q", got, c.want)
			}
		})
	}
}

// A task.judged naming an attempt the run does not have is a mismatch.
func TestJudgedEventWithoutAttempt(t *testing.T) {
	t.Parallel()
	p := judgedPlan(t, judgedOf(executor.OutcomeSucceeded, ""), "task.succeeded", map[string]any{"outcome": "succeeded", "tree_sha256": "t1"})
	p.Events = append(p.Events, Event{Index: len(p.Events), Task: "a", Type: runmodel.EventJudged, P: map[string]any{"attempt": float64(2), "record_sha256": "x"}})
	got := mismatches(judgementsVsEvents(p, "a"))
	if !strings.Contains(got, "attempt 2 judgement: an attempt -> none") {
		t.Errorf("mismatches:\n%s", got)
	}
}
