//go:build unix

package cli

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func f64p(v float64) *float64 { return &v }

// "Show a spend stop", "Say how to continue after a spend stop":
// what logs says of a stop, and the command status prints for each limit.
func TestSpendStopTexts(t *testing.T) {
	t.Parallel()
	cap := runmodel.SpendStopDetail{Limit: executor.SpendLimitTask, LimitUSD: 2, EstimateUSD: 2.03}
	got := stopText(cap, 2)
	for _, want := range []string{"at its max_budget_usd 2.00", "live estimate was 2.03", "gogol's estimate", "counts as its cap, 2.00, in the run budget"} {
		if !strings.Contains(got, want) {
			t.Errorf("cap stop lacks %q: %s", want, got)
		}
	}
	run := runmodel.SpendStopDetail{Limit: executor.SpendLimitRun, LimitUSD: 20, EstimateUSD: 3, SpentUSD: f64p(12), ExcessUSD: f64p(1), RunningUSD: f64p(7.5)}
	got = stopText(run, 4)
	for _, want := range []string{"the run's spend limit 20.00", "12.00 spent + 1.00 measured excess + 7.50 live in running attempts", "own live estimate was 3.00"} {
		if !strings.Contains(got, want) {
			t.Errorf("run stop lacks %q: %s", want, got)
		}
	}

	var b engine.Budget // nothing spent: the hint's sum is excess + cap
	hint := stopHint("r1", "implement", cap, b, 0, 2)
	if !strings.HasPrefix(hint, "gogol resume r1 --retry implement") || !strings.Contains(hint, "keeps the cap of 2.00") || !strings.Contains(hint, "another cap takes a new run") {
		t.Errorf("cap hint: %s", hint)
	}
	hint = stopHint("r1", "implement", run, b, 1.5, 4)
	if hint != "gogol resume r1 --max-spend-usd <at least 5.50> --retry implement" {
		t.Errorf("run hint: %s", hint)
	}
}

// "Show a start refused after a measured overshoot": the resume
// command asks for a limit that covers the excess; without one, as before.
func TestRefusalHintWithExcess(t *testing.T) {
	t.Parallel()
	tr := runmodel.TaskRecord{TaskID: "b", Refusal: &runmodel.Refusal{Kind: runmodel.RefusedSpend, LimitUSD: 10, SpentUSD: 5, NeededUSD: 2, ExcessUSD: 7}}
	if h := resumeHint("r1", tr); h != "gogol resume r1 --max-spend-usd <at least 14.00> --retry b" {
		t.Errorf("hint: %s", h)
	}
	if s := tr.Refusal.String(); !strings.Contains(s, "7.00 measured above the caps") || !strings.Contains(s, "gogol's estimate") {
		t.Errorf("refusal: %s", s)
	}
	tr.Refusal.ExcessUSD = 0
	if h := resumeHint("r1", tr); h != "gogol resume r1 --max-spend-usd <at least 7.00> --retry b" {
		t.Errorf("hint without excess: %s", h)
	}
	if s := tr.Refusal.String(); strings.Contains(s, "measured") {
		t.Errorf("refusal without excess: %s", s)
	}
}

// "Show a meter that could not see the spending".
func TestMeterNotes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		m    *runmodel.LiveMeterDetail
		want []string
	}{
		{"nothing", nil, nil},
		{"excess only", &runmodel.LiveMeterDetail{ExcessUSD: 1}, nil},
		{"unpriced model", &runmodel.LiveMeterDetail{UnpricedModels: []string{"m-other"}},
			[]string{"tokens of m-other were not priced (no entry in execution.token_prices) and not metered"}},
		{"cache prices", &runmodel.LiveMeterDetail{UnpricedKinds: map[string][]string{"m-large": {"cache_read", "cache_write"}}},
			[]string{"cache read and cache write tokens of m-large were not priced (no price in execution.token_prices) and not metered"}},
		{"discarded", &runmodel.LiveMeterDetail{DiscardedUsageLines: 100},
			[]string{"100 lines with usage that could not be read", "saw only part of its spending"}},
		{"unreadable", &runmodel.LiveMeterDetail{UnreadableStreamLines: 3},
			[]string{"3 lines of the stream could not be read", "saw only part of its spending"}},
		{"conflict", &runmodel.LiveMeterDetail{ModelConflict: true},
			[]string{"named its model in conflict", "saw only part of its spending"}},
		{"no usage", &runmodel.LiveMeterDetail{NoUsage: true},
			[]string{"ran without a working live spend stop"}},
	} {
		got := strings.Join(meterNotes(tc.m), "\n")
		if len(tc.want) == 0 && got != "" {
			t.Errorf("%s: %q", tc.name, got)
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: lacks %q in %q", tc.name, w, got)
			}
		}
	}
}
