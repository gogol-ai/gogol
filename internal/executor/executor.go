// Package executor defines the minimal contract between the engine and
// anything that can run a task.
package executor

import "time"

// Process identifies an OS process group started for an attempt.
type Process struct {
	PGID      int
	StartTime string // fingerprint of the group leader; may be empty
	// Marker is a file locked by the attempt's processes while any of them
	// runs (see proc.Classify); empty if it could not be set up.
	Marker string
}

// Request describes one execution attempt. Config is opaque to the engine.
type Request struct {
	RunID     string
	TaskID    string
	AttemptID int64
	Attempt   int // 1-based attempt number within the task
	// Iteration is the loop iteration of the attempt, 1-based (0 means 1).
	Iteration  int
	WorkDir    string
	Config     map[string]string
	StdoutPath string
	StderrPath string
	// ArtifactDir is an existing directory private to this attempt where the
	// executor may write files it reports in Result.Artifacts.
	ArtifactDir string
	// NotesDir is an existing directory shared by all attempts of the task
	// in this run, passed to the work as GOGOL_ARTIFACT_DIR so that a later
	// attempt can read notes an interrupted one left. Empty means none.
	NotesDir string
	// LaneBase is the commit a lane's change is measured from,
	// passed to checks as GOGOL_LANE_BASE: the lane's base in the lane, the
	// run's tip on a merge candidate. Empty outside lanes.
	LaneBase string
	// Inputs are the outputs of earlier tasks this attempt receives; the
	// work gets each path as GOGOL_INPUT_<NAME>, and the agent executor
	// adds their contents to a new session's prompt.
	Inputs []Input
	// Sandbox, if non-nil, asks the executor to confine the work's
	// processes with the operating system's sandbox. The agent executor
	// does so for an agent, the shell executor for a check that
	// gogol verify or a landing gate re-runs; a run's own shell
	// commands are never confined, and are requested without it.
	Sandbox *Sandbox
	// Environ is the complete environment ("KEY=value") for the work, before
	// gogol's own variables are added. nil means inherit gogol
	// process's environment; a non-nil empty slice means start clean.
	Environ []string
	// OmitIdempotencyKey keeps GOGOL_IDEMPOTENCY_KEY out of the
	// environment although RunID and TaskID are set: the program is not one
	// of the task's, such as a notification about it. An inherited key is
	// removed all the same.
	OmitIdempotencyKey bool
	// OmitTaskEnv keeps GOGOL_TASK_ID, GOGOL_ATTEMPT and GOGOL_ITERATION
	// out of the environment: the program is no attempt of a task (the
	// setup of a checkout). Inherited ones are removed all the same.
	OmitTaskEnv bool
	// KillGrace is how long a stopping executor waits after a polite stop
	// request before forcing termination; zero means force immediately.
	KillGrace time.Duration
	// Started, if non-nil, is called synchronously once an OS process group
	// exists but before the task's command has begun, so the engine can
	// persist it for orphan detection. If it returns an error the executor
	// must not run the command and reports an infrastructure error.
	Started func(Process) error
	// BeforeRelease, if non-nil, is called synchronously after Started
	// returned and immediately before the held program is let go: the last
	// point at which the attempt can still be kept from running. If it
	// returns an error the executor must not run the command and reports a
	// result with NotStarted set.
	BeforeRelease func() error
	// Agent holds what only the agent executor reads; other executors
	// ignore it. The engine fills it only in the request of an attempt of
	// a task with a runner and in a review's: the request of a command (a
	// shell task, a check, a probe) has the zero value.
	Agent AgentRequest
}

// AgentRequest is the part of a Request only the agent executor reads.
type AgentRequest struct {
	// ContinueSession, if set, is the agent session this attempt continues
	// (a loop iteration of a task with a follow-up prompt), and Feedback is
	// the block gogol appends to the follow-up: why the previous iteration
	// did not pass. Executors other than the agent executor ignore both.
	ContinueSession string
	Feedback        string
	// SessionCostUSD is the cost already counted for ContinueSession: the
	// costs of the attempts that built it, one per earlier iteration; nil
	// when one of them is unknown. A runner whose reported cost covers the
	// whole session is charged only the increase.
	SessionCostUSD *float64
	// History is the earlier-attempts block: what gogol recorded
	// about the task's earlier attempts in the run. The agent executor
	// appends it, after the inputs block, to the prompt of a new session that
	// is not a review; a continued session and a review ignore it, as do
	// other executors. Empty for a first attempt.
	History string
	// Decisions is the block of the operator's decisions on the task's
	// assumptions; empty when there are none. The agent executor
	// appends it to the prompt of a new session after the inputs block and
	// before History, and to a continued session's follow-up after
	// Feedback; a review and other executors ignore it.
	Decisions string
	// Review, if set, makes the attempt a review: the block of
	// facts gogol built about the work, which the agent executor appends to
	// the reviewer's prompt. A review starts a new session and gets no
	// feedback or inputs. Executors other than the agent executor ignore it.
	Review string
	// TrustedOwnSandbox says that the attempt is rollback-eligible because
	// its runner confines itself (own_sandbox), without the run's sandbox:
	// the agent executor notes that this confinement is trusted, not
	// checked by gogol.
	TrustedOwnSandbox bool
	// StallTimeout, if positive, asks the executor to stop the attempt as
	// stalled once its program has written nothing for this long.
	// Only the agent executor uses it, and only with a runner that declares
	// progress.
	StallTimeout time.Duration
	// HomeDir is the home directory of the attempt's role (worker or
	// reviewer) for the task in this run, not yet made: the agent executor
	// gives it as HOME to a program whose profile keeps its state in a home
	// of gogol's (agy), the same for every attempt of the role so that a
	// session can be resumed. Empty means none.
	HomeDir string
	// Spend, if non-nil, meters the agent run from the token usage its
	// stream reports while it runs, and may ask for it to be stopped (live
	// spend stop). Only the agent executor uses it, and only with a runner
	// that declares output.live_usage; a review gets its own meter.
	Spend SpendMeter
}

// Sandbox is what the sandbox needs to know to confine an agent or a
// re-run check.
type Sandbox struct {
	// StateDir is gogol's state directory, which the agent must not write.
	StateDir string
	// Write lists further paths the agent may write (the workflow's
	// sandbox_write), absolute or starting with "~/".
	Write []string
	// DenyRead lists paths the agent may neither read nor write (the
	// workflow's DeniedRead), absolute or starting with "~/"; empty for a
	// check verify re-runs, since checks read them in the run.
	DenyRead []string
	// ReadOnlyWorkDir keeps the agent from writing the working directory
	// and git's files: the sandbox of a reviewer.
	ReadOnlyWorkDir bool
}

// Result describes how an attempt ended. A judgement stores it as JSON
// (rules.Judgement), so the JSON names of Result and of the types it holds
// are a stored format: they stay when a field is renamed or moved.
type Result struct {
	Outcome    Outcome   `json:"Outcome"`
	ExitCode   *int      `json:"ExitCode"`
	StartedAt  time.Time `json:"StartedAt"`
	FinishedAt time.Time `json:"FinishedAt"`
	Error      string    `json:"Error"`
	Truncated  bool      `json:"Truncated"` // captured output was cut at the size limit
	// Artifacts are files the attempt produced besides its logs, inside
	// Request.ArtifactDir.
	Artifacts []Artifact `json:"Artifacts"`
	// ErrorClass types the cause of a failed attempt; empty means the
	// executor does not classify (shell) and Milestone 1 retry rules apply.
	ErrorClass ErrorClass `json:"ErrorClass"`
	// StallTimeout and Silence are set for an attempt stopped as stalled
	// (ErrorClass ClassStalled): the stall_timeout in force and the silence
	// the supervisor measured.
	StallTimeout time.Duration `json:"StallTimeout"`
	Silence      time.Duration `json:"Silence"`
	// ResetAt is when the limit of a rate-limited attempt (ErrorClass
	// ClassRateLimited) resets, as its runner reported it (output.reset_at);
	// nil when none was reported or the value was unreadable.
	ResetAt *time.Time `json:"ResetAt"`
	// NotStarted: the attempt ended before its program was released from
	// the start gate, so the program is known not to have run, although its
	// process group may have been recorded (Request.Started). An orchestrator
	// that dies cannot say this; one that is alive can.
	NotStarted bool `json:"NotStarted"`
	// Agent holds what only the agent executor reports; zero for other
	// executors.
	Agent AgentResult `json:"Agent"`
}

// AgentResult is the part of a Result only the agent executor reports.
type AgentResult struct {
	// SessionID identifies an agent session the attempt used, if any.
	SessionID string `json:"SessionID"`
	// CostUSD is the reported cost of the attempt; nil means unknown.
	CostUSD *float64 `json:"CostUSD"`
	// Denials are the actions an agent was refused for lack of permission.
	Denials []string `json:"Denials"`
	// Reply is the text of an agent's reply. The engine reads the task's
	// verdict from its last line; empty for shell tasks.
	Reply string `json:"Reply"`
	// Usage is the token usage the agent reported (output.usage);
	// nil means unknown: no mapping, no reply, or an unreadable value.
	Usage *Usage `json:"Usage"`
	// SpendStop is set for an agent run gogol stopped because its live
	// estimate passed a limit (outcome failed, ErrorClass budget).
	SpendStop *SpendStop `json:"SpendStop"`
	// LiveMeter holds what the meter of a metered agent run has to say at
	// its end, whatever the outcome: what it could not see, and the excess
	// of its last live estimate over its cap; nil when it has nothing.
	LiveMeter *LiveMeter `json:"LiveMeter"`
	// PromptDrift is set for an attempt replayed from a cassette although
	// its prompt differs from the recorded one (--allow-prompt-drift): the
	// normalized prompt hashes of both.
	PromptDrift *PromptDrift `json:"PromptDrift"`
}

// LiveCounts are token counts of a running agent run, by kind; Input
// excludes cached tokens.
type LiveCounts struct {
	Input, CacheRead, CacheWrite, Output int64
}

// LiveUsage is the token usage an agent run's stream has reported so far
// (output.live_usage): per model, with the tokens of messages no line has
// named a model for under "". Lines counts the usage lines read, Discarded
// the matching lines that counted as nothing, Unreadable the lines of the
// stream that could not be parsed or were over the line limit.
type LiveUsage struct {
	Models        map[string]LiveCounts
	Lines         int
	Discarded     int
	Unreadable    int
	ModelConflict bool
}

// SpendMeter meters one running agent run. Observe is called with the
// usage so far after every usage line, from the goroutine that reads the
// program's output, and returns non-nil to stop the run. End is called once
// when the run has ended, with its final usage and whether it reported a
// cost, and returns what the meter has to say (nil: nothing).
type SpendMeter interface {
	Observe(LiveUsage) *SpendStop
	End(u LiveUsage, costReported bool) *LiveMeter
}

// Artifact is a file produced by an attempt.
type Artifact struct {
	Kind string `json:"Kind"` // e.g. "prompt", "reply", "note"
	Path string `json:"Path"` // absolute
}

// EnvInputPrefix starts the variable that holds the path of an input:
// GOGOL_INPUT_<NAME>. What runs a program sets the variable, and
// a workflow's validation names it when two inputs would share one.
const EnvInputPrefix = "GOGOL_INPUT_"

// Input is an output of an earlier task delivered to an attempt.
type Input struct {
	Name            string // the consumer's name for it
	Producer        string // the producing task
	ProducerAttempt int    // its attempt number within the producer
	Kind            string // "file" or "result"
	Path            string // absolute path of the read-only captured copy
	Size            int64
}
