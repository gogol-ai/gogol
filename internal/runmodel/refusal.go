package runmodel

import (
	"fmt"
)

// Refusal kinds.
const (
	RefusedSpend     = "spend"
	RefusedAgentRuns = "agent_runs"
)

// Refusal says why the run budget did not let an agent attempt start. For
// kind "spend", amounts are USD; for "agent_runs", Limit and Used count
// agent attempts.
type Refusal struct {
	Kind        string  `json:"kind"`
	LimitUSD    float64 `json:"limit_usd,omitempty"`
	SpentUSD    float64 `json:"spent_usd,omitempty"`
	ReservedUSD float64 `json:"reserved_usd,omitempty"`
	NeededUSD   float64 `json:"needed_usd,omitempty"`
	// ExcessUSD is the measured excess the check before the start added
	// (live spend stop): what the run's agent runs were measured to spend
	// above the caps the budget counts for them; 0 when none was measured.
	ExcessUSD float64 `json:"excess_usd,omitempty"`
	Limit     int     `json:"limit,omitempty"`
	Used      int     `json:"used,omitempty"`
	// Needed is the number of agent runs the attempt may start: 2 for a
	// reviewed task; 0 in refusals stored before reviews meant 1.
	Needed int `json:"needed,omitempty"`
}

// String describes the refusal in numbers.
func (r Refusal) String() string {
	if r.Kind == RefusedAgentRuns {
		if r.Needed > 1 {
			return fmt.Sprintf("agent run limit reached: %d of %d agent runs started, and the attempt needs %d (its work and its review)", r.Used, r.Limit, r.Needed)
		}
		return fmt.Sprintf("agent run limit reached: %d of %d agent runs started", r.Used, r.Limit)
	}
	if r.ExcessUSD > 0 {
		return fmt.Sprintf("needs %.2f, %.2f of %.2f spent or reserved, and %s measured above the caps counted for earlier agent runs (gogol's estimate)",
			r.NeededUSD, r.SpentUSD+r.ReservedUSD, r.LimitUSD, MicrosUSD(USDMicros(r.ExcessUSD)))
	}
	return fmt.Sprintf("needs %.2f, %.2f of %.2f spent or reserved", r.NeededUSD, r.SpentUSD+r.ReservedUSD, r.LimitUSD)
}
