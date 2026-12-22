package verify

import (
	"fmt"

	"github.com/gogol-ai/gogol/internal/executor"
)

// Outcome is how a recorded or re-run check ended.
type Outcome struct {
	Outcome executor.Outcome
	Exit    *int
	Error   string
}

// passed is the first half of the comparison key.
func (o Outcome) passed() bool { return o.Outcome == executor.OutcomeSucceeded }

// ran reports whether a re-run gave a result to compare: it passed or
// failed, rather than timing out, being cancelled or not starting.
func (o Outcome) ran() bool {
	return o.Outcome == executor.OutcomeSucceeded || o.Outcome == executor.OutcomeFailed
}

// same compares (passed, exit code), never output or duration.
func same(a, b Outcome) bool { return a.passed() == b.passed() && sameExit(a.Exit, b.Exit) }

// Text is the outcome as the report shows it: "pass 0", "fail 1".
func (o Outcome) Text() string { return checkText(string(o.Outcome), o.Exit) }

// NeedsRerun reports whether the first re-run must be confirmed by a second:
// it gave a result and that result differs from the record.
func NeedsRerun(rec, first Outcome) bool { return first.ran() && !same(rec, first) }

// Classify gives the result kind of a check from its record and its re-runs
// (second is nil when NeedsRerun said no), with its contribution and count
// key: a re-run that did not run is could not run; equal on
// the first re-run is reproduced; two re-runs that differ are flaky;
// otherwise the confirmed difference decides: recorded pass now fail is
// diverged, recorded fail now pass is recorded fail now passes, the same
// outcome with another exit code is exit code differs.
func Classify(rec, first Outcome, second *Outcome) (kind string, contrib Contribution, count string) {
	switch {
	case !first.ran():
		return KindCouldNotRun, Unverifiable, CountCouldNotRun
	case same(rec, first):
		return KindReproduced, Neutral, CountReproduced
	case second == nil:
		panic("verify: Classify needs the second re-run")
	case !second.ran():
		return KindCouldNotRun, Unverifiable, CountCouldNotRun
	case !same(first, *second):
		return KindFlaky, Unverifiable, CountFlaky
	case rec.passed() && !first.passed():
		return KindDiverged, Mismatch, CountDiverged
	case !rec.passed() && first.passed():
		return KindFailNowPasses, Neutral, CountFailNowPasses
	}
	return KindExitDiffers, Neutral, CountExitDiffers
}

// whyNotRun says why a re-run gave no result.
func whyNotRun(o Outcome) string {
	switch o.Outcome {
	case executor.OutcomeTimeout:
		return "timeout"
	case executor.OutcomeCancelled:
		return "cancelled"
	}
	if o.Error != "" {
		return o.Error
	}
	return fmt.Sprint(o.Outcome)
}
