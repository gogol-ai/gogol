package runmodel

import (
	"math"
)

// SpendStopDetail is a spend stop as the completion event records it, in
// USD. For a stop at the run's limit it says what the sum was made of.
type SpendStopDetail struct {
	Limit       string   `json:"limit"`
	LimitUSD    float64  `json:"limit_usd"`
	EstimateUSD float64  `json:"estimate_usd"`
	SpentUSD    *float64 `json:"spent_usd,omitempty"`
	ExcessUSD   *float64 `json:"excess_usd,omitempty"`
	RunningUSD  *float64 `json:"running_usd,omitempty"`
}

// NewSpendStopDetail returns the event form of s; nil for nil.
func NewSpendStopDetail(s *SpendStop) *SpendStopDetail {
	if s == nil {
		return nil
	}
	d := &SpendStopDetail{Limit: s.Limit, LimitUSD: usdOf(s.LimitMicros), EstimateUSD: usdOf(s.EstimateMicros)}
	if s.Limit == SpendLimitRun {
		spent, excess, running := usdOf(s.SpentMicros), usdOf(s.ExcessMicros), usdOf(s.RunningMicros)
		d.SpentUSD, d.ExcessUSD, d.RunningUSD = &spent, &excess, &running
	}
	return d
}

// Stop is the spend stop the detail records.
func (d SpendStopDetail) Stop() SpendStop {
	s := SpendStop{Limit: d.Limit, LimitMicros: USDMicros(d.LimitUSD), EstimateMicros: USDMicros(d.EstimateUSD)}
	for _, f := range []struct {
		v   *float64
		dst *int64
	}{{d.SpentUSD, &s.SpentMicros}, {d.ExcessUSD, &s.ExcessMicros}, {d.RunningUSD, &s.RunningMicros}} {
		if f.v != nil {
			*f.dst = USDMicros(*f.v)
		}
	}
	return s
}

// LiveMeterDetail is what a meter said at the end of an agent run, as the
// completion event records it.
type LiveMeterDetail struct {
	UnpricedModels        []string            `json:"unpriced_models,omitempty"`
	UnpricedKinds         map[string][]string `json:"unpriced_kinds,omitempty"`
	UnknownModel          bool                `json:"unknown_model,omitempty"`
	ModelConflict         bool                `json:"model_conflict,omitempty"`
	DiscardedUsageLines   int                 `json:"discarded_usage_lines,omitempty"`
	UnreadableStreamLines int                 `json:"unreadable_stream_lines,omitempty"`
	NoUsage               bool                `json:"no_usage,omitempty"`
	ExcessUSD             float64             `json:"excess_usd,omitempty"`
}

// NewLiveMeterDetail returns the event form of m; nil when m has nothing
// to say.
func NewLiveMeterDetail(m *LiveMeter) *LiveMeterDetail {
	if m.Empty() {
		return nil
	}
	return &LiveMeterDetail{UnpricedModels: m.UnpricedModels, UnpricedKinds: m.UnpricedKinds, UnknownModel: m.UnknownModel,
		ModelConflict: m.ModelConflict, DiscardedUsageLines: m.DiscardedLines, UnreadableStreamLines: m.UnreadableLines,
		NoUsage: m.NoUsage, ExcessUSD: usdOf(m.ExcessMicros)}
}

// Meter is the meter's report the detail records.
func (d LiveMeterDetail) Meter() *LiveMeter {
	m := &LiveMeter{UnpricedModels: d.UnpricedModels, UnpricedKinds: d.UnpricedKinds, UnknownModel: d.UnknownModel,
		ModelConflict: d.ModelConflict, DiscardedLines: d.DiscardedUsageLines, UnreadableLines: d.UnreadableStreamLines,
		NoUsage: d.NoUsage, ExcessMicros: USDMicros(d.ExcessUSD)}
	if m.Empty() {
		return nil
	}
	return m
}

// usdOf converts an amount in micro-USD to USD.
func usdOf(m int64) float64 { return float64(m) / 1e6 }

// USDMicros converts an amount in USD to micro-USD, the one conversion of
// the records and the engine's budget: an amount that does not fit int64
// (too large, infinite, NaN) is the largest amount, and a negative one is
// zero.
func USDMicros(usd float64) int64 {
	switch {
	case math.IsNaN(usd) || usd*1e6 >= math.MaxInt64:
		return math.MaxInt64
	case usd <= 0:
		return 0
	}
	return int64(math.Round(usd * 1e6))
}
