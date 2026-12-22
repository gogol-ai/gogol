package runmodel

import (
	"fmt"
	"strings"
)

// Outcome classifies how an execution ended.
type Outcome string

const (
	OutcomeSucceeded  Outcome = "succeeded"
	OutcomeFailed     Outcome = "failed"      // the work ran and reported failure
	OutcomeTimeout    Outcome = "timeout"     // deadline elapsed
	OutcomeCancelled  Outcome = "cancelled"   // context cancelled
	OutcomeInfraError Outcome = "infra_error" // the executor could not run the work
	OutcomeUnknown    Outcome = "unknown"     // external effects cannot be determined
)

// PromptDrift is a replayed attempt's prompt that differs from the
// recording: the SHA-256 of each, normalized.
type PromptDrift struct {
	Recorded string `json:"recorded"`
	Actual   string `json:"actual"`
	// Expected: served because an injected fault came before the attempt
	// in its task, which changes the earlier-attempts block.
	Expected bool `json:"expected,omitempty"`
}

// Usage holds the token counts of one agent run, normalized:
// Input counts tokens neither read from nor written to a cache, so that each
// kind is priced once. A nil count is unknown, never zero. Reasoning is
// informational: the built-in CLIs count it inside Output.
type Usage struct {
	Input      *int64 `json:"input,omitempty"`
	CacheRead  *int64 `json:"cache_read,omitempty"`
	CacheWrite *int64 `json:"cache_write,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	Reasoning  *int64 `json:"reasoning,omitempty"`
}

// Limits a spend stop names.
const (
	SpendLimitTask = "task" // the run's own max_budget_usd
	SpendLimitRun  = "run"  // the run's spend limit
)

// SpendStop is why gogol stopped an agent run for its spending: the limit
// passed, the limit and the live estimate, and for the run's limit what the
// sum was made of (spent, the measured excess, the live figures of the
// running attempts, this one's included). Amounts are micro-USD.
type SpendStop struct {
	Limit          string `json:"Limit"`
	LimitMicros    int64  `json:"LimitMicros"`
	EstimateMicros int64  `json:"EstimateMicros"`
	SpentMicros    int64  `json:"SpentMicros"`
	ExcessMicros   int64  `json:"ExcessMicros"`
	RunningMicros  int64  `json:"RunningMicros"`
}

// LiveMeter is what a meter says at the end of an agent run: the models
// and, per priced model, the kinds of tokens it had no price for, whether
// tokens had no known model or a message two models, how many usage lines
// counted as nothing and how many lines of the stream were unreadable,
// whether no usage line was read, and ExcessMicros, the part of its last
// live estimate above its cap for a run that reported no cost.
type LiveMeter struct {
	UnpricedModels  []string            `json:"UnpricedModels"`
	UnpricedKinds   map[string][]string `json:"UnpricedKinds"`
	UnknownModel    bool                `json:"UnknownModel"`
	ModelConflict   bool                `json:"ModelConflict"`
	DiscardedLines  int                 `json:"DiscardedLines"`
	UnreadableLines int                 `json:"UnreadableLines"`
	NoUsage         bool                `json:"NoUsage"`
	ExcessMicros    int64               `json:"ExcessMicros"`
}

// Empty reports whether the meter has nothing to say.
func (m *LiveMeter) Empty() bool {
	return m == nil || (len(m.UnpricedModels) == 0 && len(m.UnpricedKinds) == 0 && !m.UnknownModel && !m.ModelConflict &&
		m.DiscardedLines == 0 && m.UnreadableLines == 0 && !m.NoUsage && m.ExcessMicros == 0)
}

// ErrorClass is the typed cause of a failed attempt. It is derived from
// structured signals only, never from message text.
type ErrorClass string

// Error classes. Only ClassTransient, ClassStalled and ClassRateLimited are
// retried automatically (see Retryable).
const (
	ClassTransient ErrorClass = "transient" // retrying may succeed: overload, network
	ClassFatal     ErrorClass = "fatal"     // setup must change: invalid arguments, configuration
	ClassBudget    ErrorClass = "budget"    // a spending limit was reached
	ClassUnmet     ErrorClass = "unmet"     // the work ran but did not achieve its goal
	ClassUnknown   ErrorClass = "unknown"   // no typed signal explains the failure
	// ClassViolation: the attempt changed files against its task's write
	// rules. Never retried, never starts a new iteration.
	ClassViolation ErrorClass = "violation"
	// ClassSchemaUnmet: the work passed, but its declared result was
	// missing, too large, not JSON or did not match its schema.
	// Never retried within max_attempts; ends a loop iteration like unmet.
	ClassSchemaUnmet ErrorClass = "schema_unmet"
	// ClassStalled: the attempt's program wrote nothing for its task's
	// stall_timeout and was stopped; its outcome is timeout. Set
	// only by the process supervisor from its own measurement. Retried like
	// transient; does not end a loop iteration.
	ClassStalled ErrorClass = "stalled"
	// ClassRateLimited: the provider refused the work for a rate or usage
	// limit, which resets at a time the runner may report (an attempt's
	// ResetAt).
	// A reply class, named by a runner's rules. Retried like transient, or
	// after the reported reset without using an attempt; does not
	// end a loop iteration.
	ClassRateLimited ErrorClass = "rate_limited"
	// ClassAnchorFailed: gogol could not record the tree the attempt's
	// evidence was given on, its tree hash or its run commit. Set
	// only by the engine; its outcome is infra_error. Never retried, does not
	// end a loop iteration: the operator fixes the repository and retries.
	ClassAnchorFailed ErrorClass = "anchor_failed"
	// ClassRollbackFailed: gogol could not roll the tree back to the task
	// start before the attempt's work, which therefore did not run. Set only
	// by the engine; its outcome is infra_error. Never
	// retried, does not end a loop iteration: the operator inspects the
	// tree and the rollback's evidence.
	ClassRollbackFailed ErrorClass = "rollback_failed"
	// ClassMergeConflict: the task's lane could not be merged into the
	// run's branch, for conflicting changes or because the run's tree
	// changed before the move. Set only by the engine. Never
	// retried, does not end a loop iteration: an operator's retry makes a
	// new lane from the run's current branch.
	ClassMergeConflict ErrorClass = "merge_conflict"
	// ClassMergeUnverified: the task's checks did not pass again on the
	// merge candidate of its lane. Set only by the engine; never
	// retried, does not end a loop iteration.
	ClassMergeUnverified ErrorClass = "merge_unverified"
	// ClassBranchMoved and ClassCommitMissing: the attempt was judged, but
	// its prepared run commit could not be published, because the branch
	// moved or HEAD names another branch, or because the commit's object
	// is gone. Set only by the engine on an interrupted
	// attempt; never retried automatically: the operator decides.
	//
	// branch_moved also stops the rollback of a rollback-eligible attempt
	// that was interrupted unjudged, when its branch is no longer at the
	// attempt's checkpoint.
	ClassBranchMoved   ErrorClass = "branch_moved"
	ClassCommitMissing ErrorClass = "commit_missing"
	// ClassCheckpointMissing: a rollback-eligible attempt was interrupted
	// after its program was released, but its git checkpoint or the
	// manifest of its copy is missing or unreadable, so it cannot be rolled
	// back. Set only by the engine on an interrupted attempt;
	// never retried automatically: the operator decides.
	ClassCheckpointMissing ErrorClass = "checkpoint_missing"
	// ClassSetupFailed: the setup of the checkout the attempt was to work
	// in (execution.setup) failed, changed the checkout or was refused, so
	// the attempt's program never started. Set only by the engine; never
	// retried, does not end a loop iteration, and the attempt counts
	// against no limit: the operator fixes the cause and retries.
	ClassSetupFailed ErrorClass = "setup_failed"
)

// ErrorClasses lists the valid classes.
var ErrorClasses = []ErrorClass{ClassTransient, ClassFatal, ClassBudget, ClassUnmet, ClassSchemaUnmet, ClassUnknown, ClassViolation, ClassStalled, ClassRateLimited, ClassAnchorFailed, ClassRollbackFailed, ClassMergeConflict, ClassMergeUnverified, ClassBranchMoved, ClassCommitMissing, ClassCheckpointMissing, ClassSetupFailed}

// GogolClasses are the classes gogol sets only from its own checks or
// measurements of an attempt, never from an agent's reply: a runner's class
// table may not name them.
var GogolClasses = []ErrorClass{ClassSchemaUnmet, ClassViolation, ClassStalled, ClassAnchorFailed, ClassRollbackFailed, ClassMergeConflict, ClassMergeUnverified, ClassBranchMoved, ClassCommitMissing, ClassCheckpointMissing, ClassSetupFailed}

// GogolOnly reports whether c is one of GogolClasses.
func (c ErrorClass) GogolOnly() bool {
	for _, k := range GogolClasses {
		if c == k {
			return true
		}
	}
	return false
}

// EndsIteration reports whether a failure of class c ends a loop
// iteration, so that the task's next attempt starts the next one: the work
// ran but did not achieve its goal (unmet) or its result did not come as
// declared (schema_unmet).
func (c ErrorClass) EndsIteration() bool {
	return c == ClassUnmet || c == ClassSchemaUnmet
}

// Retryable reports whether an attempt that failed or timed out with class
// c may be retried within max_attempts: no class (the rules for
// unclassified failures), transient, stalled or rate_limited. A rate_limited
// attempt with a usable reset time waits
// for it instead; the engine decides that after this rule.
func (c ErrorClass) Retryable() bool {
	return c == "" || c == ClassTransient || c == ClassStalled || c == ClassRateLimited
}

// Valid reports whether c is one of ErrorClasses.
func (c ErrorClass) Valid() bool {
	for _, k := range ErrorClasses {
		if c == k {
			return true
		}
	}
	return false
}

// Text is the error gogol writes for a run it stopped for its spending.
func (s SpendStop) Text() string {
	if s.Limit == SpendLimitRun {
		return fmt.Sprintf("stopped by gogol: the run's spend limit %s was passed: %s spent + %s measured excess + %s live in running attempts (this one's live estimate %s, gogol's estimate from its stream's token usage)",
			MicrosUSD(s.LimitMicros), MicrosUSD(s.SpentMicros), MicrosUSD(s.ExcessMicros), MicrosUSD(s.RunningMicros), MicrosUSD(s.EstimateMicros))
	}
	return fmt.Sprintf("stopped by gogol: its live estimate %s passed its max_budget_usd %s (gogol's estimate from its stream's token usage and execution.token_prices)",
		MicrosUSD(s.EstimateMicros), MicrosUSD(s.LimitMicros))
}

// MicrosUSD renders an amount in micro-USD as USD with at least two and at
// most six decimals: 2.03, 2.000001.
func MicrosUSD(m int64) string {
	sign := ""
	if m < 0 {
		sign, m = "-", -m
	}
	s := fmt.Sprintf("%d.%06d", m/1_000_000, m%1_000_000)
	for strings.HasSuffix(s, "0") && len(s)-strings.IndexByte(s, '.') > 3 {
		s = s[:len(s)-1]
	}
	return sign + s
}
