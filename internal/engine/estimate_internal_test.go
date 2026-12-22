package engine

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func cnt(v int64) *int64 { return &v }

var gptX = map[string]workflow.TokenPrice{
	"gpt-x":            {Input: 1250000, Output: 10000000, CacheRead: cnt(125000)},
	"claude-haiku-5-5": {Input: 1000000, Output: 5000000, CacheRead: cnt(100000), CacheWrite: cnt(1250000)},
	"haiku":            {Input: 1000000, Output: 5000000, CacheRead: cnt(100000), CacheWrite: cnt(1250000)},
	"plain":            {Input: 1000000, Output: 2000000},
}

// A real codex review, normalized.
var codexReview = &executor.Usage{Input: cnt(14427), CacheRead: cnt(64128), CacheWrite: cnt(0), Output: cnt(253), Reasoning: cnt(0)}

func TestEstimate(t *testing.T) {
	t.Parallel()
	reported, zero := 0.0102, 0.0
	cases := []struct {
		name   string
		prices map[string]workflow.TokenPrice
		model  string
		passed bool
		cost   *float64
		usage  *executor.Usage
		want   int64
		ok     bool
	}{
		// 14427 × 1.25 + 64128 × 0.125 + 253 × 10 = 28579.75 micro-USD.
		{"codex review estimated", gptX, "gpt-x", true, nil, codexReview, 28580, true},
		{"no price for the model", gptX, "gpt-y", true, nil, codexReview, 0, false},
		{"cache price missing", gptX, "plain", true, nil, codexReview, 0, false},
		{"cache count zero needs no price", gptX, "plain", true, nil, &executor.Usage{Input: cnt(1000), CacheRead: cnt(0), Output: cnt(10)}, 1020, true},
		{"unknown cache counts as zero", gptX, "plain", true, nil, &executor.Usage{Input: cnt(1000), Output: cnt(10)}, 1020, true},
		{"output count unknown", gptX, "gpt-x", true, nil, &executor.Usage{Input: cnt(1000)}, 0, false},
		{"input count unknown", gptX, "gpt-x", true, nil, &executor.Usage{Output: cnt(1000)}, 0, false},
		{"no usage", gptX, "gpt-x", true, nil, nil, 0, false},
		{"claude with a price", gptX, "haiku", true, &reported, codexReview, 0, false},
		{"reported zero", gptX, "haiku", true, &zero, codexReview, 0, false},
		{"alias is a different key", map[string]workflow.TokenPrice{"claude-haiku-5-5": gptX["claude-haiku-5-5"]}, "haiku", true, nil, codexReview, 0, false},
		{"runner default model", gptX, "", true, nil, codexReview, 0, false},
		{"model not passed", gptX, "gpt-x", false, nil, codexReview, 0, false},
		{"case matters", gptX, "GPT-X", true, nil, codexReview, 0, false},
		{"reasoning not priced", gptX, "plain", true, nil, &executor.Usage{Input: cnt(1000), Output: cnt(10), Reasoning: cnt(1_000_000)}, 1020, true},
		{"rounded up from a fraction", gptX, "gpt-x", true, nil, &executor.Usage{Input: cnt(1), Output: cnt(0)}, 2, true},
		{"zero tokens", gptX, "gpt-x", true, nil, &executor.Usage{Input: cnt(0), Output: cnt(0)}, 0, true},
		{"no prices at all", nil, "gpt-x", true, nil, codexReview, 0, false},
		// 2^53 tokens at 1000 USD per million: 9007199254740992 × 10^9 / 10^6.
		{"2^53 tokens at 1000 USD", map[string]workflow.TokenPrice{"m": {Input: 1_000_000_000, Output: 0}}, "m", true, nil,
			&executor.Usage{Input: cnt(1 << 53), Output: cnt(0)}, 9007199254740992000, true},
		// Beyond int64 micro-USD: no estimate rather than a wrong one.
		{"sum beyond int64", map[string]workflow.TokenPrice{"m": {Input: 1_000_000_000, Output: 1_000_000_000}}, "m", true, nil,
			&executor.Usage{Input: cnt(1 << 53), Output: cnt(1 << 53)}, 0, false},
	}
	for _, c := range cases {
		got, ok := estimate(c.prices, c.model, c.passed, c.cost, c.usage)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: estimate = %d, %v; want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
