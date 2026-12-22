package engine

import (
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// runSpend is the coordinator's account of what the run's agent attempts
// may spend and have spent: the run budget, the live spend stop
// and the reservations of the attempts still in their lane's
// setup. Only the coordinator's goroutine uses it; tasks of
// other executors pass through it untouched.
type runSpend struct {
	// limits and budget are the run budget: derived from the
	// stored attempts, then kept up to date here as attempts start and end.
	// A resumed run counts exactly what an uninterrupted one would.
	limits BudgetLimits
	budget Budget
	// live is the live spend stop: the run's live figures, with the
	// measured excess derived from the stored completion events, so that a
	// resumed run starts from the excess the original had. Only for a run
	// whose snapshot sets the switch; nil otherwise.
	live *liveSpend
	// settingUp holds, by task, the attempt started here whose worker is
	// still in its lane's setup. Each holds a reservation of the run
	// budget that it gives back if it ends there, so a task the budget
	// has no room for waits for them instead of being refused.
	// A worker says on prepared that it is past its setup; one that ends
	// there is taken out with its result, however it ended. One attempt
	// of a task runs at a time, so prepared never blocks a worker.
	settingUp map[string]int
}

// admit checks the next attempt of agent task t against the run budget and
// the measured excess. It returns the refusal, if the attempt does not
// fit, or wait, if it is to wait instead: a lane in its setup may give its
// reservation back, decided when it is past the setup.
func (s *runSpend) admit(t workflow.Task) (r *runmodel.Refusal, wait bool) {
	r = budgetFits(s.limits, s.budget, t)
	if r == nil && s.live != nil {
		// What was measured above the caps counts too, for every agent
		// task, metered or not; recorded figures only, read here in the
		// coordinator.
		r = s.live.fits(s.limits, s.budget, t)
	}
	if r != nil && len(s.settingUp) > 0 {
		return nil, true
	}
	return r, false
}

// startAttempt reserves what a stored start of task may spend.
func (s *runSpend) startAttempt(task workflow.Task) {
	if task.Caps().Metered {
		s.budget.startAttempt(task)
	}
}

// meter registers the attempt attemptID of task with the live spend stop
// and returns its handle, which makes the meters of its work and review;
// nil without the stop or for a task that is not an agent's.
func (s *runSpend) meter(attemptID int64, task workflow.Task) *attemptSpend {
	if s.live == nil || !task.Caps().Metered {
		return nil
	}
	return s.live.attempt(attemptID, task)
}

// holdSetup records that attempt n of task is in its lane's setup.
func (s *runSpend) holdSetup(task string, n int) { s.settingUp[task] = n }

// setupDone records that attempt n of task is no longer in its lane's
// setup; a word from an earlier attempt of the task changes nothing.
func (s *runSpend) setupDone(task string, n int) {
	if m, ok := s.settingUp[task]; ok && m == n {
		delete(s.settingUp, task)
	}
}

// endAttempt settles the stored end fin of an attempt of task in the run
// budget and the live spend stop. release: no agent ran, so the attempt's
// whole reservation is given back, as BudgetFrom reads it from the stored
// attempts; waited: gogol waits for a rate-limit reset after it.
func (s *runSpend) endAttempt(task workflow.Task, wr workerResult, fin *runmodel.AttemptFinish, release, waited bool) {
	if !task.Caps().Metered {
		return
	}
	if release {
		s.budget.releaseAttempt(task)
	} else {
		s.budget.endAttempt(task, wr.res.Agent.CostUSD, wr.v.review, waited)
	}
	if s.live != nil {
		s.endLive(wr.attemptID, fin)
	}
}

// endLive settles an agent attempt's end in the live spend stop, in the
// step that moves its cost into spent: the attempt's figure goes, and what
// its runs were measured to spend above their caps stays (only a run
// without a reported cost has any).
func (s *runSpend) endLive(attemptID int64, fin *runmodel.AttemptFinish) {
	excess := micros(0)
	if lm := fin.LiveMeter; lm != nil {
		excess = satAdd(excess, micros(lm.ExcessMicros))
	}
	if r := fin.Review; r != nil && r.LiveMeter != nil {
		excess = satAdd(excess, micros(r.LiveMeter.ExcessMicros))
	}
	s.live.endAttempt(attemptID, s.budget.spent, excess)
}
