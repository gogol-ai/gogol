package engine

import (
	"context"
	"sync"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The live spend stop (execution.live_spend_stop). Three things stay apart:
// the stream reader counts tokens (runner.StreamReader), a meter prices them
// and decides, and Budget keeps the accounting it has without the setting.
// A meter reads the budget's spent; nothing of a meter is written into the
// budget. What the meters decide on lives only in the running orchestrator;
// the measured excess, the one figure a later decision rests on, is recorded
// in the completion events and derived from them.

// liveSpend is the run's live figures (design D5), shared by the meters,
// which run in the goroutines that read the agents' output, and the
// coordinator, the only one that changes spent, the limit and the measured
// excess.
type liveSpend struct {
	mu sync.Mutex
	// runners reads whether and how a frozen runner is metered.
	runners Runners
	prices  map[string]workflow.TokenPrice
	// limit is the effective spend limit; 0 means none.
	limit micros
	// spent is the budget's spent: a run without a reported cost counts as
	// its cap.
	spent micros
	// excess is the measured excess of the run's agent runs that ended
	// without a reported cost above their caps.
	excess micros
	// figures holds the live figure of every running agent attempt.
	figures map[int64]micros
}

// newLiveSpend returns the live figures of a run that sets the switch.
func newLiveSpend(runners Runners, prices map[string]workflow.TokenPrice, l BudgetLimits, b Budget, excess micros) *liveSpend {
	ls := &liveSpend{runners: runners, prices: prices, spent: b.spent, excess: excess, figures: map[int64]micros{}}
	if l.SpendUSD > 0 {
		ls.limit = toMicros(l.SpendUSD)
	}
	return ls
}

// Excess is the run's measured excess.
func (ls *liveSpend) Excess() micros {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.excess
}

// endAttempt removes an ended attempt's figure, adds its excess and sets
// spent to the budget's figure, which now holds its cost, in one step, so
// that no meter sees the attempt counted twice or not at all.
func (ls *liveSpend) endAttempt(id int64, spent, excess micros) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	delete(ls.figures, id)
	ls.spent = spent
	ls.excess = satAdd(ls.excess, excess)
}

// fits is the check before a start with the measured excess (design D5):
// spent + excess + reserved + the attempt's cap must not exceed the limit.
// It runs in the coordinator after budgetFits, uses recorded figures only,
// and refuses as the run's spend limit does, naming the excess. Without an
// excess it is budgetFits' own check, so it adds nothing.
func (ls *liveSpend) fits(l BudgetLimits, b Budget, t workflow.Task) *runmodel.Refusal {
	excess := ls.Excess()
	if l.SpendUSD <= 0 || excess == 0 {
		return nil
	}
	limit, need := toMicros(l.SpendUSD), attemptCap(t)
	if over(satAdd(b.spent, excess, b.reserved, need), limit) {
		return &runmodel.Refusal{Kind: runmodel.RefusedSpend, LimitUSD: limit.usd(), SpentUSD: b.spent.usd(),
			ReservedUSD: b.reserved.usd(), NeededUSD: need.usd(), ExcessUSD: excess.usd()}
	}
	return nil
}

// attemptSpend is one running agent attempt's part of the live figures: it
// makes the meters of its work and its review.
type attemptSpend struct {
	ls   *liveSpend
	id   int64
	work *meter // nil when the work is not metered
}

// attempt registers a starting agent attempt with id and returns its handle;
// its figure is zero until a meter of it observes usage.
func (ls *liveSpend) attempt(id int64, t workflow.Task) *attemptSpend {
	ls.mu.Lock()
	ls.figures[id] = 0
	ls.mu.Unlock()
	as := &attemptSpend{ls: ls, id: id}
	as.work = ls.newMeter(id, t.Config, 0)
	return as
}

// workMeter is the meter of the attempt's work, for executor.Request.Spend:
// nil (an interface without a value) when the work is not metered.
func (as *attemptSpend) workMeter() executor.SpendMeter {
	if as == nil || as.work == nil {
		return nil
	}
	return as.work
}

// reviewMeter sets the attempt's figure for its review and returns the
// review's meter (nil when the review is not metered). While the review
// runs the figure is the work's reported cost, or without one the larger of
// the work's cap and its last live estimate, plus the review's live
// estimate: the work's cost enters spent only when the attempt ends, and
// the review's check against the run's limit must not miss it, whatever
// runners the two use.
func (as *attemptSpend) reviewMeter(t workflow.Task, workCost *float64) executor.SpendMeter {
	if as == nil {
		return nil
	}
	var base micros
	if workCost != nil && *workCost >= 0 {
		base = toMicros(*workCost)
	} else {
		base = toMicros(capUSD(t.Config))
		if as.work != nil {
			as.ls.mu.Lock()
			base = max(base, as.work.est)
			as.ls.mu.Unlock()
		}
	}
	as.ls.mu.Lock()
	as.ls.figures[as.id] = base
	as.ls.mu.Unlock()
	if m := as.ls.newMeter(as.id, t.Review.Config, base); m != nil {
		return m
	}
	return nil
}

// newMeter returns the meter of one agent run whose Config is cfg, or nil
// when it is not metered: its frozen runner declares no live usage, or no
// limit applies to it (no cap and no run limit). base is what the attempt's
// figure holds besides the run's own estimate.
func (ls *liveSpend) newMeter(id int64, cfg map[string]string, base micros) *meter {
	f, ok := ls.runners.Facts(cfg)
	if !ok || !f.LiveUsage {
		return nil
	}
	capped := toMicros(capUSD(cfg))
	if capped == 0 && ls.limit == 0 {
		return nil
	}
	return &meter{ls: ls, id: id, cap: capped, base: base,
		modelDeclared: f.LiveModel, priced: f.Model, passed: f.ModelPassed}
}

// meter is the executor.SpendMeter of one agent run.
type meter struct {
	ls   *liveSpend
	id   int64
	cap  micros // 0: none
	base micros
	// How a message without a model of its own is priced (D4).
	modelDeclared bool
	priced        string
	passed        bool
	// est is the run's last live estimate; guarded by ls.mu.
	est micros
}

var _ executor.SpendMeter = (*meter)(nil)

// Observe prices the usage so far, stores the run's figure, and decides:
// first the task's cap, then the run's limit. Comparisons are strict: a
// figure equal to a limit goes on.
func (m *meter) Observe(u executor.LiveUsage) *executor.SpendStop {
	e, _ := liveEstimate(m.ls.prices, u, m.modelDeclared, m.priced, m.passed)
	est := micros(e)
	ls := m.ls
	ls.mu.Lock()
	defer ls.mu.Unlock()
	m.est = est
	ls.figures[m.id] = satAdd(m.base, est)
	if m.cap > 0 && over(est, m.cap) {
		return &executor.SpendStop{Limit: executor.SpendLimitTask, LimitMicros: int64(m.cap), EstimateMicros: int64(est)}
	}
	if ls.limit > 0 {
		var running micros
		for _, f := range ls.figures {
			running = satAdd(running, f)
		}
		if over(satAdd(ls.spent, ls.excess, running), ls.limit) {
			return &executor.SpendStop{Limit: executor.SpendLimitRun, LimitMicros: int64(ls.limit), EstimateMicros: int64(est),
				SpentMicros: int64(ls.spent), ExcessMicros: int64(ls.excess), RunningMicros: int64(running)}
		}
	}
	return nil
}

// End says what the meter could not see and, for a run that reported no
// cost, the part of its last live estimate above its cap: its excess. Its
// figure stays until the coordinator ends the attempt.
func (m *meter) End(u executor.LiveUsage, costReported bool) *executor.LiveMeter {
	e, notes := liveEstimate(m.ls.prices, u, m.modelDeclared, m.priced, m.passed)
	est := micros(e)
	m.ls.mu.Lock()
	m.est = max(m.est, est)
	est = m.est
	m.ls.mu.Unlock()
	lm := &executor.LiveMeter{UnpricedModels: notes.unpricedModels, UnpricedKinds: notes.unpricedKinds,
		UnknownModel: notes.unknownModel, ModelConflict: u.ModelConflict, DiscardedLines: u.Discarded,
		UnreadableLines: u.Unreadable, NoUsage: u.Lines == 0}
	if !costReported && m.cap > 0 && est > m.cap {
		lm.ExcessMicros = int64(est - m.cap)
	}
	if lm.Empty() {
		return nil
	}
	return lm
}

// attemptSpendKey carries an attempt's handle to its review.
type attemptSpendKey struct{}

func withAttemptSpend(ctx context.Context, as *attemptSpend) context.Context {
	if as == nil {
		return ctx
	}
	return context.WithValue(ctx, attemptSpendKey{}, as)
}

func attemptSpendFrom(ctx context.Context) *attemptSpend {
	as, _ := ctx.Value(attemptSpendKey{}).(*attemptSpend)
	return as
}
