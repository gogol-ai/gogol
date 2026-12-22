package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Run budget. Money is compared in micro-USD, whole integers: a
// reported cost or a cap is rounded to the nearest millionth of a dollar,
// far below anything an agent CLI reports, so sums and comparisons carry no
// floating-point drift. The arithmetic saturates: an amount or a sum that
// does not fit is the largest amount, never a wrapped or negative one, and
// the largest amount exceeds every limit (over), so a figure too large to
// count can only stop or refuse, never let an attempt through.
type micros int64

// maxMicros is the largest amount.
const maxMicros = micros(math.MaxInt64)

// toMicros converts an amount in USD: an amount that does not fit int64
// micro-USD (too large, infinite, NaN) is the largest amount, and a
// negative one is zero (runmodel.USDMicros, which the records use too).
func toMicros(usd float64) micros { return micros(runmodel.USDMicros(usd)) }

// satAdd adds non-negative amounts, saturating at the largest amount.
func satAdd(ms ...micros) micros {
	var s micros
	for _, m := range ms {
		if m < 0 {
			continue
		}
		if s > maxMicros-m {
			return maxMicros
		}
		s += m
	}
	return s
}

// satSub takes b from a, not below zero; the largest amount stays the
// largest, since what it stands for is unknown.
func satSub(a, b micros) micros {
	switch {
	case a == maxMicros:
		return a
	case b >= a:
		return 0
	}
	return a - b
}

// over reports whether sum exceeds limit. A saturated sum exceeds every
// limit, the largest amount too: what it stands for did not fit.
func over(sum, limit micros) bool { return sum > limit || sum == maxMicros }

func (m micros) usd() float64 { return float64(m) / 1e6 }

// BudgetLimits are the effective limits of a run; zero means none.
type BudgetLimits struct {
	SpendUSD  float64
	AgentRuns int
}

// EffectiveLimits are the run's operator overrides, if any, otherwise the
// snapshot's execution values.
func EffectiveLimits(run runmodel.RunRecord, wf *workflow.Workflow) BudgetLimits {
	l := BudgetLimits{SpendUSD: wf.MaxSpendUSD, AgentRuns: wf.MaxAgentRuns}
	if run.MaxSpendUSD != nil {
		l.SpendUSD = *run.MaxSpendUSD
	}
	if run.MaxAgentRuns != nil {
		l.AgentRuns = *run.MaxAgentRuns
	}
	return l
}

// Budget is what a run's agent attempts have used, derived from its stored
// attempts: never stored on its own.
type Budget struct {
	spent, reserved micros
	// Unknown: some finished attempt reported no cost and counts as its
	// task's cap (or as nothing if the task has none), so Spent is a
	// guess that errs high only where a cap exists.
	unknown   bool
	agentRuns int
}

// Spent is the USD spent by finished agent attempts: the reported cost, or
// the task's max_budget_usd where none was reported.
func (b Budget) Spent() float64 { return b.spent.usd() }

// Reserved is the USD capped for agent attempts still running.
func (b Budget) Reserved() float64 { return b.reserved.usd() }

// AgentRuns is the number of agent attempts started.
func (b Budget) AgentRuns() int { return b.agentRuns }

// Unknown reports that some attempt's cost was not reported.
func (b Budget) Unknown() bool { return b.unknown }

// workCap is the task's max_budget_usd, 0 if it has none.
func workCap(t workflow.Task) micros { return toMicros(capUSD(t.Config)) }

// capUSD is a Config's max_budget_usd as written, 0 if it has none; a
// value beyond the range of float64 is infinite, so that it counts as the
// largest amount.
func capUSD(cfg map[string]string) float64 {
	v, err := strconv.ParseFloat(cfg[workflow.ConfigMaxBudgetUSD], 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0
	}
	return v
}

// reviewCap is the max_budget_usd of the task's review, 0 if it has none
// or no review.
func reviewCap(t workflow.Task) micros { return toMicros(t.Review.CapUSD()) }

// attemptCap is what an attempt of t may spend: its work's cap and, for a
// reviewed task, its review's.
func attemptCap(t workflow.Task) micros { return satAdd(workCap(t), reviewCap(t)) }

// CapsUSD are the caps an attempt of t counts, in USD: its work's and its
// review's (0 for none).
func CapsUSD(t workflow.Task) (work, review float64) { return workCap(t).usd(), reviewCap(t).usd() }

// startAttempt accounts for an agent attempt that starts: it reserves the
// caps and the agent runs of its work and its review.
func (b *Budget) startAttempt(t workflow.Task) {
	b.reserved = satAdd(b.reserved, attemptCap(t))
	b.agentRuns += rules.AttemptRuns(t)
}

// endAttempt swaps an attempt's reservation for what it spent; a review
// that did not run gives its agent run back, and so does an attempt after
// which gogol waited for a rate-limit reset.
func (b *Budget) endAttempt(t workflow.Task, cost *float64, review *runmodel.ReviewRecord, waited bool) {
	b.reserved = satSub(b.reserved, attemptCap(t))
	b.addSpent(workCap(t), cost)
	if waited {
		b.agentRuns--
	}
	if t.Review == nil {
		return
	}
	if review == nil {
		b.agentRuns--
		return
	}
	b.addSpent(reviewCap(t), review.CostUSD)
}

// releaseAttempt gives back all an attempt reserved: its program is known
// not to have started, so neither its work nor its review ran.
func (b *Budget) releaseAttempt(t workflow.Task) {
	b.reserved = satSub(b.reserved, attemptCap(t))
	b.agentRuns -= rules.AttemptRuns(t)
}

// addSpent adds what an ended agent run spent: its reported cost, or its
// cap when it reported none. A negative or NaN cost is no cost (the runner
// reader does not report one), so a broken figure never lowers spent.
func (b *Budget) addSpent(capped micros, cost *float64) {
	if cost != nil && *cost >= 0 {
		b.spent = satAdd(b.spent, toMicros(*cost))
		return
	}
	b.unknown = true
	b.spent = satAdd(b.spent, capped)
}

// BudgetFrom derives the budget used from the run's attempts by task.
// Only metered tasks are counted, by their executor in the snapshot, which
// never changes within a run.
func BudgetFrom(wf *workflow.Workflow, attempts map[string][]runmodel.AttemptRecord) Budget {
	var b Budget
	for _, t := range wf.Tasks {
		if !t.Caps().Metered {
			continue
		}
		for _, a := range attempts[t.ID] {
			switch {
			case a.Outcome == "":
				b.agentRuns += rules.AttemptRuns(t)
				b.reserved = satAdd(b.reserved, attemptCap(t))
			case a.NotStarted || a.ErrorClass == executor.ClassSetupFailed:
				// Its program is known not to have started, in its lane's
				// setup or after it: no agent ran, whatever ended the
				// attempt.
			case a.Outcome == executor.OutcomeUnknown && t.Review != nil:
				// Interrupted: whether its review started is unknown, and
				// unknown is never zero.
				b.agentRuns += 2
				b.addSpent(workCap(t), a.CostUSD)
				var cost *float64
				if a.Review != nil {
					cost = a.Review.CostUSD
				}
				b.addSpent(reviewCap(t), cost)
			default:
				if !a.Waited() {
					// A waited attempt is not an agent run.
					b.agentRuns++
				}
				b.addSpent(workCap(t), a.CostUSD)
				if a.Review != nil {
					b.agentRuns++
					b.addSpent(reviewCap(t), a.Review.CostUSD)
				}
			}
		}
	}
	return b
}

// LoadBudget reads the run's attempts and derives its budget.
func LoadBudget(ctx context.Context, s interface {
	Attempts(context.Context, string, string) ([]runmodel.AttemptRecord, error)
}, runID string, wf *workflow.Workflow) (Budget, error) {
	atts := map[string][]runmodel.AttemptRecord{}
	for _, t := range wf.Tasks {
		if !t.Caps().Metered {
			continue
		}
		a, err := s.Attempts(ctx, runID, t.ID)
		if err != nil {
			return Budget{}, fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		atts[t.ID] = a
	}
	return BudgetFrom(wf, atts), nil
}

// budgetFits decides whether an agent attempt of task t may start: spent +
// reserved + the task's cap must not exceed max_spend_usd, and the agent
// attempts started so far must be below max_agent_runs. It returns nil if
// the attempt fits, else why not.
func budgetFits(l BudgetLimits, b Budget, t workflow.Task) *runmodel.Refusal {
	if l.SpendUSD > 0 {
		limit, need := toMicros(l.SpendUSD), attemptCap(t)
		if over(satAdd(b.spent, b.reserved, need), limit) {
			return &runmodel.Refusal{Kind: runmodel.RefusedSpend, LimitUSD: limit.usd(), SpentUSD: b.spent.usd(),
				ReservedUSD: b.reserved.usd(), NeededUSD: need.usd()}
		}
	}
	if runs := rules.AttemptRuns(t); l.AgentRuns > 0 && b.agentRuns+runs > l.AgentRuns {
		r := &runmodel.Refusal{Kind: runmodel.RefusedAgentRuns, Limit: l.AgentRuns, Used: b.agentRuns}
		if runs > 1 {
			r.Needed = runs
		}
		return r
	}
	return nil
}

// CheckLimits validates limits an operator gives on resume against what the
// run has used and its workflow; it returns the problem, or "".
func CheckLimits(wf *workflow.Workflow, b Budget, spend *float64, agentRuns *int) string {
	if spend != nil {
		switch {
		case !workflow.ValidSpendLimit(*spend):
			return "--max-spend-usd must be a positive amount in USD with at most 2 decimals"
		case over(satAdd(b.spent, b.reserved), toMicros(*spend)):
			return fmt.Sprintf("--max-spend-usd %.2f is below what the run has already used: %.2f spent and reserved", *spend, satAdd(b.spent, b.reserved).usd())
		}
		// Every agent attempt reserves its own cap.
		for _, t := range wf.Tasks {
			if !t.Caps().Metered {
				continue
			}
			if workCap(t) == 0 {
				return fmt.Sprintf("--max-spend-usd: task %q has no max_budget_usd, which the run budget reserves for each attempt", t.ID)
			} else if t.Review != nil && reviewCap(t) == 0 {
				return fmt.Sprintf("--max-spend-usd: the review of task %q has no max_budget_usd, which the run budget reserves for each attempt", t.ID)
			} else if c := attemptCap(t); over(c, toMicros(*spend)) {
				what := "max_budget_usd"
				if t.Review != nil {
					what = "max_budget_usd and review.max_budget_usd"
				}
				return fmt.Sprintf("--max-spend-usd %.2f is below %s %.2f of task %q", *spend, what, c.usd(), t.ID)
			}
		}
	}
	if agentRuns != nil {
		switch {
		case *agentRuns < 1 || *agentRuns > workflow.MaxAgentRunsLimit:
			return fmt.Sprintf("--max-agent-runs must be between 1 and %d", workflow.MaxAgentRunsLimit)
		case *agentRuns < b.agentRuns:
			return fmt.Sprintf("--max-agent-runs %d is below the %d agent runs already started", *agentRuns, b.agentRuns)
		}
	}
	return ""
}
