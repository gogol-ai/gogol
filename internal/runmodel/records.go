package runmodel

import (
	"errors"
	"time"

	"github.com/gogol-ai/gogol/internal/snapshot"
)

// ErrStateConflict is returned when a transition's expected current state
// does not match the stored state.
var ErrStateConflict = errors.New("task state conflict")

// ErrNotFound is returned when a run does not exist.
var ErrNotFound = errors.New("not found")

// ErrRunExists is returned by CreateRun for an id that already names a run.
var ErrRunExists = errors.New("a run with this id already exists")

// NewRun describes a run to create. Tasks are created Pending.
type NewRun struct {
	ID      string
	Name    string
	WorkDir string
	// Worktree is the run's git worktree, nil if it has none.
	Worktree *Worktree
	Snapshot []byte // serialized workflow, immutable for the run's lifetime
	SHA256   string
	TaskIDs  []string
	At       time.Time
	// RunCommits: the run makes run commits; set for a run created
	// in a worktree.
	RunCommits bool
	// WorkflowFile is the workflow file's path relative to the top of its
	// git work tree, "" outside one; WorkflowFileSHA256 the SHA-256 of the
	// bytes the run parsed, "" when unknown. Both go into run.created, from
	// which gogol verify finds its trusted definitions.
	WorkflowFile       string
	WorkflowFileSHA256 string
	// Replay marks a run replayed from a cassette; nil for a real
	// run. It is stored with the run and put under "replay" in run.created.
	Replay *ReplayMarker
}

// ReplayMarker is what a replayed run stores about its cassette: the cassette
// id (the SHA-256 of its manifest), the run it was
// exported from, and whether prompt drift was allowed. Its JSON form is the
// workflow_runs.replay column and the "replay" key of run.created.
type ReplayMarker struct {
	Cassette         string `json:"cassette"`
	SourceRun        string `json:"source_run"`
	AllowPromptDrift bool   `json:"allow_prompt_drift"`
}

// Short is the cassette id as shown: its first 12 hex digits.
func (m ReplayMarker) Short() string {
	if len(m.Cassette) > 12 {
		return m.Cassette[:12]
	}
	return m.Cassette
}

// WorkflowSource is where a run's workflow was read from.
type WorkflowSource struct {
	File   string // relative to the top of its git work tree; "" outside one
	SHA256 string // of the file's bytes as parsed
}

// Worktree is the git worktree a run works in.
type Worktree struct {
	Root       string // top level of the worktree
	Branch     string // the run's branch
	BaseCommit string // the commit it was created from
}

// RunRecord is a stored run.
type RunRecord struct {
	ID         string
	Name       string
	WorkDir    string
	Worktree   *Worktree // nil: the run works in the directory it was started in
	Status     RunStatus
	Snapshot   []byte
	SHA256     string // of Snapshot, as stored when the run was created
	CreatedAt  time.Time
	FinishedAt *time.Time
	// MaxSpendUSD and MaxAgentRuns are limits an operator set on resume; nil
	// means the snapshot's execution values apply.
	MaxSpendUSD  *float64
	MaxAgentRuns *int
	// RunCommits: the run makes run commits; false for a run
	// stored before the setting existed.
	RunCommits bool
	// Replay is set for a run replayed from a cassette; nil for a
	// real run, also for every run stored before migration 25.
	Replay *ReplayMarker
	// ExpectedTree is the tree the run's worktree must hash to while lanes
	// hold it; nil before lanes ever ran in the run.
	ExpectedTree *ExpectedTree
	// Halt is the run's stored halt; nil when none.
	Halt *Halt
}

// TaskRecord is the stored state of a task within a run.
type TaskRecord struct {
	RunID       string
	TaskID      string
	State       TaskState
	Attempts    int
	NextRetryAt *time.Time
	// MaxAttempts, if set, replaces the workflow's max_attempts: an
	// operator's --retry grants one more attempt and no automatic retries.
	MaxAttempts *int
	// Refusal is why the run budget refused the task's next attempt; set
	// while the task is Failed for it, cleared when it leaves Failed.
	Refusal *Refusal
	// RateLimitWaited is the total wait the task scheduled for rate-limit
	// resets since its start or an operator's last retry.
	RateLimitWaited time.Duration
}

// AttemptRecord is a stored execution attempt. Outcome is empty while the
// attempt is in progress.
type AttemptRecord struct {
	ID         int64
	RunID      string
	TaskID     string
	N          int
	Outcome    Outcome
	ExitCode   *int
	StartedAt  time.Time
	FinishedAt *time.Time
	Error      string
	Truncated  bool
	StdoutPath string // relative to the state directory
	StderrPath string
	PGID       int    // process group of the attempt, 0 if not recorded
	ProcStart  string // start-time fingerprint of the group leader
	ProcMarker string // the attempt's marker file, relative to the state directory
	// LeftRunning: a resume let the attempt's processes go on running
	// (--fail); they are checked again before the task runs again.
	LeftRunning bool
	SessionID   string
	CostUSD     *float64 // nil: unknown or not applicable
	// Usage is the token usage the agent reported; nil when
	// unknown, also for attempts stored before usage was recorded.
	// CostEstimateMicros is the cost estimated from execution.token_prices
	// in micro-USD; nil when none. It is never a reported cost: the run
	// budget and a continued session's accounting read CostUSD only.
	Usage              *Usage
	CostEstimateMicros *int64
	ErrorClass         ErrorClass
	// Denials are the actions the agent was refused for lack of permission.
	Denials []string
	// Verdict is how the work judged itself; empty when the attempt ended
	// before a verdict could be read (timeout, cancellation, infra error).
	Verdict       Verdict
	VerdictReason string
	// Iteration is the loop iteration of the attempt, 1-based; attempts
	// stored before loops existed read as 1.
	Iteration int
	// ContinuedSession is the agent session the attempt continued; empty
	// when it started a new one.
	ContinuedSession string
	// Violations are the paths the attempt changed against its task's write
	// rules; empty for a clean or unguarded attempt.
	Violations []snapshot.Violation
	// ResultCheck is what the check of the attempt's result found when it
	// failed (class schema_unmet); nil when the result passed, was
	// not checked or the attempt predates the record.
	ResultCheck *ResultCheck
	// Review is the attempt's review; nil when no reviewer ran.
	Review *ReviewRecord
	// ResetAt is when the rate limit of a rate-limited attempt resets, as
	// reported; WaitUntil the not-before time gogol scheduled for it. An
	// attempt with WaitUntil is not counted against max_attempts, an
	// operator's granted attempts or max_agent_runs.
	ResetAt   *time.Time
	WaitUntil *time.Time
	// TreeSHA256 is the attempt's evidence anchor: the hash of the
	// tree its evidence was given on; empty when it has none. CommitSHA is
	// its run commit, CommitNew whether gogol made that commit (false: an
	// existing head was recorded). ApprovedTreeSHA256 is the tree an
	// operator accepted with --accept-changes.
	TreeSHA256         string
	CommitSHA          string
	CommitNew          bool
	ApprovedTreeSHA256 string
	// RollbackFrom is the attempt this one rolled the tree back from before
	// its work, stored when it started; 0 when it started without
	// a rollback, also for attempts stored before rollbacks existed.
	// Rollback is the rollback's result, stored when the attempt ended; nil
	// while it runs or when there was none.
	RollbackFrom int
	Rollback     *RollbackRecord
	// WaitCause is why the attempt left its task waiting for a person (one
	// of the Wait constants); empty when it did not, and for attempts
	// stored before causes existed.
	WaitCause string
	// AssumptionsReported is the number of assumptions the worker's verdict
	// line reported; nil when no valid list was read (none was expected, or
	// it was missing or invalid). ReviewAssumptionsReported is the same for
	// the attempt's reviewer.
	AssumptionsReported       *int
	ReviewAssumptionsReported *int
	// AssumptionsCheck is what the validation of the worker's assumptions
	// list found when it failed (class schema_unmet); nil otherwise.
	AssumptionsCheck *AssumptionsCheck
	// NotStarted: the attempt ended and its program is known not to have
	// run: no process was recorded, or gogol stopped the recorded process
	// before releasing the program. False for an attempt whose
	// program may have run, and for attempts stored before the record.
	NotStarted bool
	// Probe is the record of the latest done_if probe of this attempt; nil
	// when it was never probed.
	Probe *ProbeRecord
	// Judgement is the attempt's stored judgement as written,
	// "" when it has none.
	Judgement string
	// RollbackEligible is set when the attempt was rollback-eligible when
	// it was created; nil when it was not, and for every
	// attempt of an older binary, which is never rolled back after an
	// interruption.
	RollbackEligible *bool
	// InterruptedRollback is the record of the rollback that undid this
	// attempt after it was interrupted; nil when none was
	// begun. It is apart from Rollback, the loop rollback the attempt
	// started with.
	InterruptedRollback *RollbackRecord
}

// Eligible reports whether the attempt is stored as rollback-eligible.
func (a AttemptRecord) Eligible() bool { return a.RollbackEligible != nil && *a.RollbackEligible }

// Results of a done_if probe.
const (
	ProbeDone         = "done"         // exit status 0: the effect is there
	ProbeNotDone      = "not_done"     // exit status 1: the effect is absent
	ProbeUndetermined = "undetermined" // anything else: the probe did not answer
)

// Events of a done_if probe: EventProbed records a probe that did
// not adopt its task and changes no state; EventAdopted is the transition
// of a task whose probe answered done.
const (
	EventProbed  = "task.probed"
	EventAdopted = "task.adopted"
)

// ProbeRecord is the record of one done_if probe of an attempt:
// what ran, what it answered and where its output is (paths relative to the
// state directory, empty for a probe that was skipped). Its JSON form is
// stored with the attempt. RetryGranted marks the retry an answer of
// not_done granted in its resume, until a later attempt's program may have
// run or the grant is taken back.
type ProbeRecord struct {
	ID           string    `json:"id"`
	Command      string    `json:"command"`
	Result       string    `json:"result"`
	ExitCode     *int      `json:"exit_code,omitempty"`
	Error        string    `json:"error,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at"`
	StdoutPath   string    `json:"stdout,omitempty"`
	StderrPath   string    `json:"stderr,omitempty"`
	RetryGranted bool      `json:"retry_granted,omitempty"`
}

// Payload is the record as the "probe" key of its event: everything but the
// grant, which is not part of what the probe found.
func (p ProbeRecord) Payload() map[string]any {
	m := map[string]any{
		"id": p.ID, "command": p.Command, "result": p.Result,
		"started_at":  p.StartedAt.UTC().Format(time.RFC3339Nano),
		"finished_at": p.FinishedAt.UTC().Format(time.RFC3339Nano),
	}
	if p.ExitCode != nil {
		m["exit_code"] = *p.ExitCode
	}
	if p.Error != "" {
		m["error"] = p.Error
	}
	if p.StdoutPath != "" {
		m["stdout"] = p.StdoutPath
	}
	if p.StderrPath != "" {
		m["stderr"] = p.StderrPath
	}
	return m
}

// AttemptProbe stores Record as the probe record of attempt N of a task.
type AttemptProbe struct {
	N      int
	Record ProbeRecord
}

// RollbackRecord is the result of the rollback an attempt started with: which
// attempt was rolled back to which task-start snapshot,
// the tree hashes before and after, what was restored, where the evidence
// is (paths relative to the state directory) and, for a rollback that
// failed, each path that could not be restored. Its JSON form is stored
// with the attempt.
type RollbackRecord struct {
	RolledBackAttempt int    `json:"rolled_back_attempt"`
	BaseAttempt       int    `json:"base_attempt"`
	BaseTreeSHA256    string `json:"base_tree_sha256"`
	TreeBefore        string `json:"tree_before"`
	// TreeAfter is the hash of the tree after the restore; it equals
	// BaseTreeSHA256 for a completed rollback, and is "" when the rollback
	// failed before restoring.
	TreeAfter   string `json:"tree_after"`
	Paths       int    `json:"paths"`
	Restored    int    `json:"restored"`
	Removed     int    `json:"removed"`
	DirsRemoved int    `json:"dirs_removed"`
	// BetweenChanged is the number of paths changed after the rolled-back
	// attempt ended, before the rollback; nil when unknown.
	BetweenChanged *int   `json:"between_changed"`
	Patch          string `json:"patch,omitempty"`
	Changes        string `json:"changes,omitempty"`
	PatchBytes     int64  `json:"patch_bytes"`
	// Recovered: the rollback was completed by recovery after a crash.
	Recovered bool            `json:"recovered,omitempty"`
	Errors    []RollbackError `json:"errors,omitempty"`

	// The fields below belong to the rollback of an interrupted attempt,
	// whose record is stored on the attempt it undid; a loop
	// rollback leaves them empty.
	//
	// Cause is RollbackCauseInterrupted; Checkpoint the attempt's git
	// checkpoint, ObservedHead the branch head read with the intent, and
	// IntentSeq the sequence number of its task.rollback_intent event (0
	// for an abandonment without intent). Outcome is set by the single
	// outcome event: RollbackDone, RollbackFailedOutcome or
	// RollbackAbandonedOutcome; "" while the rollback is pending.
	Cause        string      `json:"cause,omitempty"`
	Checkpoint   *Checkpoint `json:"checkpoint,omitempty"`
	ObservedHead string      `json:"observed_head,omitempty"`
	IntentSeq    int64       `json:"intent_seq,omitempty"`
	Outcome      string      `json:"outcome,omitempty"`
	// FailedStep is where a failed rollback stopped: RollbackStepValidation
	// (nothing changed) or RollbackStepRestore (the tree may be partially
	// restored, NotRestored naming what is left).
	FailedStep string `json:"failed_step,omitempty"`
	// Error is why a failed interrupted rollback stopped.
	Error       string   `json:"error,omitempty"`
	NotRestored []string `json:"not_restored,omitempty"`
	// RestoreBegun and CurrentHead describe an abandoned rollback: whether
	// its index or file steps had been reached, and the branch head found.
	RestoreBegun bool   `json:"restore_begun,omitempty"`
	CurrentHead  string `json:"current_head,omitempty"`
}

// Checkpoint is the git state an eligible attempt started from: the branch,
// its head, and what HEAD names (a ref, or a commit when
// detached). Its JSON form is checkpoint.json in the attempt's snapshot
// directory.
type Checkpoint struct {
	Branch string `json:"branch"`
	Head   string `json:"head"`
	HEAD   string `json:"HEAD"`
}

// The cause of an interrupted attempt's rollback, and its outcomes.
const (
	RollbackCauseInterrupted = "interrupted"

	RollbackDone             = "rolled_back"
	RollbackFailedOutcome    = "failed"
	RollbackAbandonedOutcome = "abandoned"

	RollbackStepValidation = "validation"
	RollbackStepRestore    = "restore"
)

// Events of an interrupted attempt's rollback: the intent,
// and the two outcomes besides EventRolledBack.
const (
	EventRollbackIntent    = "task.rollback_intent"
	EventRollbackFailed    = "task.rollback_failed"
	EventRollbackAbandoned = "task.rollback_abandoned"
)

// RollbackIntentDetail is the payload of task.rollback_intent for the
// rollback record rec of attempt n.
func RollbackIntentDetail(n int, rec RollbackRecord) map[string]any {
	m := map[string]any{"attempt": n, "cause": rec.Cause, "observed_head": rec.ObservedHead,
		"base_tree_sha256": rec.BaseTreeSHA256}
	if c := rec.Checkpoint; c != nil {
		m["checkpoint_branch"], m["checkpoint_head"], m["checkpoint_HEAD"] = c.Branch, c.Head, c.HEAD
	}
	return m
}

// RollbackOutcome ends the rollback of finished attempt N with a
// transition: Record replaces its stored record, and Event is
// appended after the transition's event with Detail, the attempt and the
// intent's sequence number. The store refuses an outcome for a rollback
// that has one, and any outcome but an abandonment without an intent.
type RollbackOutcome struct {
	N      int
	Event  string
	Record RollbackRecord
	Detail map[string]any
}

// RollbackError is one path a rollback could not restore, or whose
// task-start copy it could not use.
type RollbackError struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// Waited reports whether gogol waited for a rate-limit reset after the
// attempt, which therefore does not count as an attempt.
func (a AttemptRecord) Waited() bool { return a.WaitUntil != nil }

// Uncounted reports whether the attempt counts against neither
// max_attempts, an operator's granted attempt nor max_agent_runs: gogol
// waited for a rate-limit reset after it, or it ended in the
// setup of its lane, before its program started.
func (a AttemptRecord) Uncounted() bool {
	return a.Waited() || a.ErrorClass == ClassSetupFailed
}

// ReviewRecord is the stored review of an attempt: who reviewed,
// how the reviewer ended and what it judged, the tree it was given and
// where its input and output are. Paths are relative to the state
// directory.
type ReviewRecord struct {
	Runner     string
	Model      string
	Outcome    Outcome
	ExitCode   *int
	Error      string
	ErrorClass ErrorClass
	// Verdict is the reviewer's verdict; empty when it did not finish.
	Verdict   Verdict
	Reason    string
	SessionID string
	CostUSD   *float64 // nil: unknown
	// Usage and CostEstimateMicros are the review's token usage and
	// estimated cost, as for an attempt.
	Usage              *Usage
	CostEstimateMicros *int64
	StartedAt          time.Time
	// FinishedAt is zero for a review recorded by recovery.
	FinishedAt time.Time
	// TreeSHA256 is the hash of the tree the reviewer was given.
	TreeSHA256 string
	// DiffPath, DiffBytes and ChangedPaths describe the diff since the task
	// started; for a record without a base (BaseAttempt 0), the
	// diff since the start of its own attempt.
	DiffPath     string
	DiffBytes    int64
	ChangedPaths int
	// BaseAttempt is the attempt whose snapshot is the diff's base, the
	// tree at the start of the task, and BaseTreeSHA256 that tree's hash;
	// 0 and "" for a review recorded before bases were stored.
	BaseAttempt    int
	BaseTreeSHA256 string
	// AttemptChangedPaths is the number of paths this attempt changed;
	// BetweenChangedPaths the number changed between the task's attempts,
	// not by them, nil when unknown.
	AttemptChangedPaths int
	BetweenChangedPaths *int
	PromptPath          string
	StdoutPath          string
	StderrPath          string
	ReplyPath           string
	// Violations are the changes the reviewer made, each restored or not.
	Violations []snapshot.Violation
	// PromptDrift is set for a review replayed with a prompt other than the
	// recorded one; it goes into the completion event only.
	PromptDrift *PromptDrift
	// SpendStop and LiveMeter are the live spend stop's record of the
	// review (a stop, the meter's notes and excess); they go into the
	// completion event only.
	SpendStop *SpendStop
	LiveMeter *LiveMeter
}

// CheckRecord is the stored result of one check of an attempt.
type CheckRecord struct {
	N          int // 1-based position in the task's checks
	Name       string
	Command    string
	Outcome    Outcome
	ExitCode   *int
	StartedAt  time.Time
	FinishedAt time.Time
	Error      string
	StdoutPath string // relative to the state directory
	StderrPath string
}

// Passed reports whether the check succeeded.
func (c CheckRecord) Passed() bool { return c.Outcome == OutcomeSucceeded }

// EventRecord is an append-only journal entry.
type EventRecord struct {
	Seq     int64
	RunID   string
	TaskID  string
	Type    string
	Payload string // JSON
	At      time.Time
	// PrevHash and Hash are the event's chain hashes, "" for an
	// event written before chaining.
	PrevHash string
	Hash     string
}

// ArtifactRecord is metadata about a file produced by an attempt.
type ArtifactRecord struct {
	Kind string
	Path string // relative to the state directory
	Size int64
}

// Kinds of captured outputs.
const (
	OutputFile   = "file"
	OutputResult = "result"
)

// OutputRecord is one output an attempt captured: a file copied
// into the state directory, or the task's structured result.
type OutputRecord struct {
	Name string // the output's name; "result" for the result
	Kind string // OutputFile or OutputResult
	Path string // the stored copy, relative to the state directory
	Size int64
	// SHA256 is the hex digest of the stored copy.
	SHA256 string
	// JSON is the result, compact; empty for files.
	JSON string
}

// AttemptOutputs are the outputs captured for attempt N of a task, stored
// in the same transaction as the transition they belong to.
type AttemptOutputs struct {
	N       int
	Records []OutputRecord
}

// InputLink names the output an attempt received as an input: the
// attempt that produced it.
type InputLink struct {
	Name              string
	ProducerAttemptID int64
}

// InputRecord is a stored input of an attempt, with its producer.
type InputRecord struct {
	Name              string
	ProducerTask      string
	ProducerAttempt   int // attempt number within the producer task
	ProducerAttemptID int64
}

// LatestOutputs are the outputs of a task's latest attempt that captured
// any: its latest success.
type LatestOutputs struct {
	AttemptID int64
	Attempt   int
	Records   []OutputRecord
}

// AttemptStart asks the store to begin a new attempt as part of a transition.
type AttemptStart struct {
	StdoutPath string
	StderrPath string
	Iteration  int // 1-based; 0 is stored as 1
	// ContinuedSession is the agent session the attempt continues, if any.
	ContinuedSession string
	// Inputs are the outputs the attempt receives, recorded with its start.
	Inputs []InputLink
	// RollbackFrom is the attempt whose tree this attempt rolls back before
	// its work; 0 for none. It is the marker recovery completes an
	// interrupted rollback by.
	RollbackFrom int
	// RollbackEligible is stored with the attempt: decided once, when it is
	// created.
	RollbackEligible bool
}

// AttemptFinish records the result of attempt N as part of a transition.
type AttemptFinish struct {
	N         int
	Outcome   Outcome
	ExitCode  *int
	Error     string
	Truncated bool
	Artifacts []ArtifactRecord
	SessionID string
	CostUSD   *float64
	// Usage and CostEstimateMicros are stored with the attempt and added to
	// its event (usage, cost_estimate_usd) when present.
	Usage              *Usage
	CostEstimateMicros *int64
	ErrorClass         ErrorClass
	Denials            []string
	// Verdict, its reason and the checks that ran are the attempt's
	// evidence; they are stored in the same transaction as the transition.
	Verdict       Verdict
	VerdictReason string
	Checks        []CheckRecord
	// LeftRunning records that the attempt's processes were left running.
	LeftRunning bool
	// Violations are stored with the attempt in the same transaction.
	Violations []snapshot.Violation
	// ResultCheck is stored with the attempt in the same transaction, and
	// its number of violations added to the event.
	ResultCheck *ResultCheck
	// Review is stored with the attempt in the same transaction.
	Review *ReviewRecord
	// StallTimeout and Silence are the supervisor's measurement of a
	// stalled attempt (ErrorClass stalled), added to the event.
	StallTimeout, Silence time.Duration
	// ResetAt is the reported reset of a rate-limited attempt, WaitUntil
	// the not-before time gogol scheduled for it; both are added
	// to the event.
	ResetAt, WaitUntil *time.Time
	// TreeSHA256, CommitSHA and CommitNew are the attempt's evidence anchor,
	// stored with it and added to the event. UnrecordedCommit
	// marks CommitSHA as a run commit found by recovery, whose evidence was
	// never stored (event key unrecorded_commit instead of commit).
	// PreviousCommitMissing is the last recorded run commit when the head
	// the new one builds on does not contain it.
	TreeSHA256            string
	CommitSHA             string
	CommitNew             bool
	UnrecordedCommit      bool
	PreviousCommitMissing string
	// Rollback is the result of the rollback the attempt started with, stored
	// with it and summarized in the event.
	Rollback *RollbackRecord
	// InterruptedRollback is the intent to roll this interrupted attempt
	// back: stored with it, with a task.rollback_intent event
	// appended after the transition's, whose sequence number the store
	// sets as the record's IntentSeq.
	InterruptedRollback *RollbackRecord
	// WaitCause is stored with an attempt that ends NeedsHuman and added to
	// the event as "cause".
	WaitCause string
	// Assumptions and ReviewAssumptions are the lists read from the
	// worker's and the reviewer's verdict lines, nil when no valid list was
	// read. Their entries are stored as the task's assumptions in
	// AssumptionsState, and listed in the event by identifier and hash,
	// however the attempt ends.
	Assumptions       *AssumptionReport
	ReviewAssumptions *AssumptionReport
	AssumptionsState  AssumptionState
	// AssumptionsCheck is stored with the attempt and its kind added to the
	// event.
	AssumptionsCheck *AssumptionsCheck
	// NotStarted is stored with the attempt: its program is known not to
	// have run.
	NotStarted bool
	// SpendStop and LiveMeter are the live spend stop's record of the work
	// (a stop, the meter's notes and excess), added to the event only: the
	// run's measured excess is derived from the events.
	SpendStop *SpendStop
	LiveMeter *LiveMeter
}

// AttemptAnchor records the run commit an operator's approval made (or
// found) and the tree it accepted with changes, on attempt N.
type AttemptAnchor struct {
	N            int
	CommitSHA    string
	CommitNew    bool
	ApprovedTree string
}

// AttemptClass sets the error class of a finished attempt, e.g. when an
// operator rejects a task waiting for a person.
type AttemptClass struct {
	N     int
	Class ErrorClass
}

// Transition is one atomic task state change. The store must apply the
// state update, the attempt changes and the journal event in a single
// transaction, and fail with ErrStateConflict unless the task is in From.
// Besides the state change and the attempt it starts or finishes, a
// transition may carry changes to the task's row (Task) and to finished
// attempts (Attempts); their zero values change nothing.
type Transition struct {
	RunID         string
	TaskID        string
	From, To      TaskState
	Event         string
	Detail        map[string]any
	At            time.Time
	StartAttempt  *AttemptStart
	FinishAttempt *AttemptFinish
	Task          TaskChanges
	Attempts      AttemptChanges
}

// TaskChanges are the changes a transition makes to the task's row and its
// assumptions, besides its state.
type TaskChanges struct {
	NextRetryAt *time.Time // for RetryWaiting
	MaxAttempts *int       // if set, stored as the task's TaskRecord.MaxAttempts
	// Refusal is stored with the task and added to the event. The store
	// clears the task's refusal in every transition that has none, so it
	// is gone once the task leaves Failed.
	Refusal *Refusal
	// RateLimitWaited is added to the task's cumulative rate-limit wait;
	// ResetRateLimitWait first sets it to zero (an operator's retry).
	RateLimitWaited    time.Duration
	ResetRateLimitWait bool
	// UndecideAssumptions marks the task's open assumptions undecided: the
	// wait for them ends by a retry or a rejection of the task.
	UndecideAssumptions bool
}

// AttemptChanges are the changes a transition makes to the task's finished
// attempts, each naming its attempt by number.
type AttemptChanges struct {
	// Class sets the error class of a finished attempt, e.g. when an
	// operator rejects a task waiting for a person.
	Class *AttemptClass
	// Outputs are the outputs captured by an attempt that succeeds with this
	// transition; written in the same transaction.
	Outputs *AttemptOutputs
	// Anchor is stored on a finished attempt with the transition (an
	// approval's run commit and accepted tree).
	Anchor *AttemptAnchor
	// Probe replaces the probe record of a finished attempt with the
	// transition: an adoption, the grant of a retry after
	// not_done, and the changes that take a grant back.
	Probe *AttemptProbe
	// RollbackOutcome ends an interrupted attempt's rollback with the
	// transition; its event follows the transition's.
	RollbackOutcome *RollbackOutcome
}

// ProbedAttempt is the attempt a task's probe is about: its latest attempt
// whose program may have run. An attempt without a recorded process, and
// one that was finished as not started, certainly ran nothing and is passed
// over; an attempt with a recorded process and anything else, also no
// finish at all, may have run. nil when the task has no such attempt.
func ProbedAttempt(atts []AttemptRecord) *AttemptRecord {
	for i := len(atts) - 1; i >= 0; i-- {
		if a := &atts[i]; a.PGID != 0 && !a.NotStarted {
			return a
		}
	}
	return nil
}
