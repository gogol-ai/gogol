package rules

import (
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// RateLimitMargin is added to a reported reset time before the retry: it
// absorbs clock skew and the provider's rounding.
const RateLimitMargin = 30 * time.Second

// RateLimitWait is the wait for a rate-limit reset that an attempt asks for.
type RateLimitWait struct {
	Reset  time.Time     // the reported reset
	Until  time.Time     // not before: reset plus the margin
	Need   time.Duration // Until minus the attempt's end
	Beyond bool          // Need does not fit what is left of max_rate_limit_wait
}

// PlanRateLimitWait decides whether a rate-limited attempt that ended at
// end waits for its reported reset. It returns nil when it does
// not: waiting is disabled (max_rate_limit_wait 0), no reset was reported,
// or the reset is not after the end (a stale value); the attempt is then
// retried like transient. Otherwise Beyond says whether the wait exceeds
// what is left of the task's cap after waited.
func PlanRateLimitWait(t workflow.Task, waited time.Duration, reset *time.Time, end time.Time) *RateLimitWait {
	if reset == nil || t.MaxRateLimitWait <= 0 || !reset.After(end) {
		return nil
	}
	until := reset.Add(RateLimitMargin)
	need := until.Sub(end)
	return &RateLimitWait{Reset: *reset, Until: until, Need: need, Beyond: waited+need > t.MaxRateLimitWait}
}

// RateLimitWaits reports whether a rate-limited attempt of t whose reset
// comes after reset (measured from the attempt's end) waits for it, given
// what the task already waited: false when waiting is disabled or no reset
// was reported; beyond when the wait exceeds max_rate_limit_wait, so the
// task fails instead.
func RateLimitWaits(t workflow.Task, waited, reset time.Duration) (waits, beyond bool) {
	if reset <= 0 {
		return false, false
	}
	end := time.Unix(0, 0)
	at := end.Add(reset)
	rl := PlanRateLimitWait(t, waited, &at, end)
	if rl == nil {
		return false, false
	}
	return !rl.Beyond, rl.Beyond
}
