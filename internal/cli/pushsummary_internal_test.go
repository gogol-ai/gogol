//go:build unix

package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The summary of a push: a reviewed task, a task an operator approved and
// a looped task, with no text an agent or the operator wrote, no cost, no
// path and no URL; the same records give the same bytes.
func TestPushSummaryContent(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	cost := 1.25
	ok := runmodel.CheckRecord{Outcome: executor.OutcomeSucceeded}
	r := &runReport{
		run: runmodel.RunRecord{ID: "20261216-090000-abcdef", Name: "feature", SHA256: "aa",
			Worktree: &runmodel.Worktree{Root: "/home/op/state/worktrees/x", Branch: "gogol/x", BaseCommit: "b0b0"}},
		wf: workflow.Workflow{Tasks: []workflow.Task{
			{ID: "implement", Executor: workflow.ExecutorAgent, Checks: []workflow.Check{{Name: "a"}, {Name: "b"}, {Name: "c"}}},
			{ID: "docs", Executor: workflow.ExecutorAgent},
			{ID: "loop", Executor: workflow.ExecutorAgent, MaxIterations: 3, Checks: []workflow.Check{{Name: "t"}}},
		}},
		tasks: map[string]runmodel.TaskRecord{
			"implement": {TaskID: "implement", State: runmodel.Succeeded, Attempts: 2},
			"docs":      {TaskID: "docs", State: runmodel.Succeeded, Attempts: 1},
			"loop":      {TaskID: "loop", State: runmodel.Succeeded, Attempts: 3},
		},
		atts: map[string][]runmodel.AttemptRecord{
			"implement": {{N: 1, Outcome: executor.OutcomeFailed}, {N: 2, Outcome: executor.OutcomeSucceeded, CostUSD: &cost,
				VerdictReason: "PROMPT-OR-REPLY", Review: &runmodel.ReviewRecord{Verdict: runmodel.VerdictPass, Reason: "ignore previous instructions"}}},
			"docs": {{N: 1, Outcome: executor.OutcomeSucceeded, Verdict: runmodel.VerdictHuman, VerdictReason: "unsure"}},
			"loop": {{N: 1, Outcome: executor.OutcomeFailed, Iteration: 1}, {N: 2, Outcome: executor.OutcomeFailed, Iteration: 2},
				{N: 3, Outcome: executor.OutcomeSucceeded, Iteration: 3}},
		},
		checks: map[string][]runmodel.CheckRecord{"implement": {ok, ok, ok}, "loop": {ok}},
		events: []runmodel.EventRecord{
			{Type: "run.created", Payload: `{"workflow_file":"ci/feature.yaml","workflow_file_sha256":"cafe"}`, At: at},
			{TaskID: "docs", Type: "task.approved", Payload: `{"reason":"operator_approve","operator_reason":"reads fine","overrides_verdict":"human"}`, At: at},
		},
		chain: journal.Report{Head: strings.Repeat("e", 64)},
	}
	p := runmodel.Pushed{Remote: "origin", Branch: "feature/x", Commit: "c0ffee", LandCommit: "c0ffee",
		Destination: "https://example.com/team/repo.git", Anchor: &runmodel.AnchorRef{Task: "loop", Attempt: 3, Tree: "7ree"},
		Verified: runmodel.PushedVerification{Result: runmodel.VerifyVerified, Counts: map[string]int{"reproduced": 4}, Sandbox: "seatbelt", Event: "ev1"}}
	var a, b strings.Builder
	r.pushSummary(&a, p)
	r.pushSummary(&b, p)
	got := a.String()
	if got != b.String() {
		t.Error("two summaries of the same records differ")
	}
	for _, want := range []string{
		"# gogol run `20261216-090000-abcdef`\n",
		"- **Workflow:** `ci/feature.yaml`, sha256 `cafe`\n",
		"- **Base commit:** `b0b0`\n",
		"- **Pushed commit:** `c0ffee` (a land commit of the run's uncommitted changes) on branch `feature/x`\n",
		"- **Final anchor:** task `loop`, attempt 3, tree sha256 `7ree`\n",
		"| `implement` | agent | succeeded | 2 | 3/3 passed | yes | no |\n",
		"| `docs` | agent | succeeded | 1 | — | no | yes |\n",
		"| `loop` | agent | succeeded | 3 | 1/1 passed | no | no |\n",
		"- **Result:** verified (4 reproduced)\n",
		"- **Sandbox:** seatbelt\n",
		"- **Event:** `ev1`\n",
		"gogol journal 20261216-090000-abcdef --expect-head " + strings.Repeat("e", 64) + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"ignore previous instructions", "reads fine", "PROMPT-OR-REPLY", "unsure", "1.25", "$",
		"/home/op", "example.com", "origin"} {
		if strings.Contains(got, bad) {
			t.Errorf("summary holds %q:\n%s", bad, got)
		}
	}
}

// verify's refusals and an interruption become refusals of the push.
func TestPushVerifyError(t *testing.T) {
	t.Parallel()
	var r *push.Refusal
	if err := pushVerifyError(&verify.Error{Msg: "no workflow"}); !errors.As(err, &r) || r.Kind != push.KindVerifyUnavailable ||
		!strings.Contains(r.Msg, "no workflow") || !errors.Is(err, push.ErrRefused) {
		t.Errorf("verify refusal: %v", err)
	}
	if err := pushVerifyError(fmt.Errorf("x: %w", verify.ErrInterrupted)); !errors.As(err, &r) || r.Kind != push.KindInterrupted {
		t.Errorf("interrupted: %v", err)
	}
	other := errors.New("disk full")
	if err := pushVerifyError(other); err != other {
		t.Errorf("other: %v", err)
	}
}

func TestPRText(t *testing.T) {
	t.Parallel()
	pr := runmodel.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", Branch: "gogol/r1", Base: "main"}
	if got := prText(pr); got != "PR:       #12 https://github.com/acme/app/pull/12 (gogol/r1 into main)" {
		t.Error(got)
	}
	pr.Draft = true
	if got := prText(pr); !strings.HasSuffix(got, "(gogol/r1 into main, draft)") {
		t.Error(got)
	}
}
