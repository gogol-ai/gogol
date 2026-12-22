//go:build unix

package cli

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func tk(v int64) *int64 { return &v }

// Usage of the claude attempt and the codex review of the specs.
var (
	claudeUsage = &executor.Usage{Input: tk(18), CacheRead: tk(170243), CacheWrite: tk(26133), Output: tk(6651), Reasoning: tk(2838)}
	codexUsage  = &executor.Usage{Input: tk(14427), CacheRead: tk(64128), CacheWrite: tk(0), Output: tk(253), Reasoning: tk(0)}
)

// Estimated review cost.
func TestCostTotalEstimatedReview(t *testing.T) {
	t.Parallel()
	half := 0.5
	var c costTotal
	got := c.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 1, CostUSD: &half,
		Review: &runmodel.ReviewRecord{Outcome: executor.OutcomeSucceeded, Usage: codexUsage, CostEstimateMicros: tk(28580)}}})
	if got != "$0.50+~$0.03" || c.String() != "~$0.53 (includes estimated costs, marked ~, from execution.token_prices)" {
		t.Fatalf("cell %q total %q", got, c.String())
	}
}

// Estimate and unknown together; Runner without cost
// (unchanged), Runner without cost, with an estimate.
func TestCostTotalEstimateAndUnknown(t *testing.T) {
	t.Parallel()
	var c costTotal
	got := c.add([]runmodel.AttemptRecord{
		{Outcome: executor.OutcomeSucceeded, PGID: 1, Usage: codexUsage, CostEstimateMicros: tk(28580)},
		{Outcome: executor.OutcomeSucceeded, PGID: 2},
	})
	if got != "~$0.03, -" || c.String() != "≥ $0.03 (some attempts or reviews did not report a cost, shown as -; includes estimated costs, marked ~, from execution.token_prices)" {
		t.Fatalf("cell %q total %q", got, c.String())
	}
	var only costTotal
	if got := only.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 1, CostEstimateMicros: tk(28580)}}); got != "~$0.03" {
		t.Fatalf("cell %q", got)
	}
	// Usage without an estimate is still an unknown cost.
	var unpriced costTotal
	if got := unpriced.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 1, Usage: codexUsage}}); got != "-" ||
		unpriced.String() != "unknown (not reported by the runner)" {
		t.Fatalf("cell %q total %q", got, unpriced.String())
	}
}

// Status total, Some runs without usage, No usage anywhere.
func TestTokenTotal(t *testing.T) {
	t.Parallel()
	var c costTotal
	c.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 1, Usage: claudeUsage}})
	if got := c.tokens.String(); got != "196.4k in (170.2k cached, 26.1k cache write) / 6.7k out" {
		t.Fatalf("tokens %q", got)
	}
	var some costTotal
	some.add([]runmodel.AttemptRecord{
		{Outcome: executor.OutcomeSucceeded, PGID: 1, Usage: claudeUsage,
			Review: &runmodel.ReviewRecord{Outcome: executor.OutcomeSucceeded, Usage: codexUsage}},
		{Outcome: executor.OutcomeFailed, PGID: 2},
	})
	if got := some.tokens.String(); got != "274.9k in (234.4k cached, 26.1k cache write) / 6.9k out; 1 agent run reported no usage" {
		t.Fatalf("tokens %q", got)
	}
	var two costTotal
	two.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 1, Usage: codexUsage},
		{Outcome: executor.OutcomeFailed, PGID: 2}, {Outcome: executor.OutcomeFailed, PGID: 3}})
	if got := two.tokens.String(); got != "78.6k in (64.1k cached) / 253 out; 2 agent runs reported no usage" {
		t.Fatalf("tokens %q", got)
	}
	var none costTotal
	none.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 1}})
	if got := none.tokens.String(); got != "" {
		t.Fatalf("tokens %q", got)
	}
}

// Usage in the logs.
func TestUsageLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		u    *executor.Usage
		want string
	}{
		{codexUsage, "78.6k in (64.1k cached) / 253 out"},
		{claudeUsage, "196.4k in (170.2k cached, 26.1k cache write) / 6.7k out, 2.8k reasoning"},
		{&executor.Usage{Input: tk(900), Output: tk(40)}, "900 in / 40 out"},
		{&executor.Usage{Output: tk(40)}, "0 in / 40 out (input not reported)"},
	}
	for _, c := range cases {
		if got := usageLine(c.u); got != c.want {
			t.Errorf("usageLine = %q, want %q", got, c.want)
		}
	}
	if got := estimateNote(28580, "gpt-x"); got != "~$0.03 (estimated from execution.token_prices, model gpt-x; not reported by the runner)" {
		t.Fatalf("estimate note %q", got)
	}
}

func TestFmtTokens(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1.0k", 14427: "14.4k", 196394: "196.4k",
		999949: "999.9k", 999950: "1.0M", 1234567: "1.2M", 1 << 53: "9007199254.7M"} {
		if got := fmtTokens(n); got != want {
			t.Errorf("fmtTokens(%d) = %q, want %q", n, got, want)
		}
	}
}
