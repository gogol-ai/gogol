//go:build unix

package cli

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestCostTotal(t *testing.T) {
	t.Parallel()
	half := 0.5
	var c costTotal
	got := c.add([]runmodel.AttemptRecord{
		{Outcome: executor.OutcomeFailed, PGID: 10},
		{Outcome: executor.OutcomeSucceeded, PGID: 11, CostUSD: &half},
		{Outcome: executor.OutcomeInfraError}, // never started: nothing spent, not shown
		{},                                    // in progress: not shown
	})
	if got != "-, $0.50" || c.String() != "≥ $0.50 (some attempts or reviews did not report a cost, shown as -)" {
		t.Fatalf("got %q total %q", got, c.String())
	}
	var known costTotal
	known.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 13, CostUSD: &half},
		{Outcome: executor.OutcomeInfraError}})
	if known.String() != "$0.50" {
		t.Fatalf("total %q", known.String())
	}
	var none costTotal
	none.add([]runmodel.AttemptRecord{{Outcome: executor.OutcomeSucceeded, PGID: 12}})
	if none.String() != "unknown (not reported by the runner)" {
		t.Fatalf("total %q", none.String())
	}
}

func TestFmtUSDSmallAmounts(t *testing.T) {
	t.Parallel()
	for v, want := range map[float64]string{
		0: "$0.00", 0.5: "$0.50", 0.01: "$0.01", 12.345: "$12.35",
		0.00099965: "$0.001", 0.0012: "$0.0012", 0.00005: "< $0.0001",
	} {
		if got := fmtUSD(v); got != want {
			t.Errorf("fmtUSD(%v) = %q, want %q", v, got, want)
		}
	}
}
