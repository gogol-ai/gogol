// Package workflow defines declarative workflow definitions, their YAML
// loading, defaults and validation. It has no knowledge of execution,
// storage or any particular executor implementation.
package workflow

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Supported schema version, executor types and limits.
const (
	Version       = "v1"
	ExecutorShell = "shell"
	ExecutorAgent = "agent"

	DefaultMaxParallel  = 1
	MaxParallelLimit    = 64
	DefaultTimeout      = 10 * time.Minute
	DefaultMaxAttempts  = 1
	DefaultIterations   = 1
	DefaultKillGrace    = 5 * time.Second
	DefaultCheckTimeout = 5 * time.Minute

	// Upper bounds: larger values are almost certainly mistakes (a unit
	// left out, an extra zero) and would hold a run for days.
	MaxTimeout    = 7 * 24 * time.Hour
	MaxAttempts   = 100
	MaxIterations = 100
	MaxRetryDelay = 24 * time.Hour
	MaxKillGrace  = 10 * time.Minute

	// DefaultMaxRateLimitWait is an agent task's max_rate_limit_wait when
	// neither it nor execution sets one: a five-hour subscription window
	// plus slack. MaxRateLimitWait bounds the setting.
	DefaultMaxRateLimitWait = 6 * time.Hour
	MaxRateLimitWait        = 168 * time.Hour

	// MinStallTimeout is the shortest stall_timeout of a task and
	// min_stall_timeout of a runner: below it, ordinary pauses between
	// writes would stop healthy attempts.
	MinStallTimeout = 10 * time.Second
)

// RateLimitRange is MaxRateLimitWait as a workflow writes it.
const RateLimitRange = "168h"

// Trigger rules: when a task with dependencies may start.
// TriggerAllSuccess (the default; an empty TriggerRule reads as it) waits
// for every dependency to succeed and is blocked by one that cannot;
// TriggerAllDone waits for every dependency to settle (succeed, fail or be
// blocked) and is never blocked by them.
const (
	TriggerAllSuccess = "all_success"
	TriggerAllDone    = "all_done"
)

// Verdict modes of agent tasks. VerdictRequired makes the agent's
// reply end with a JSON verdict line; VerdictNone takes a successful exit as
// the verdict. Snapshots from before checks existed carry no mode, which the
// engine reads as VerdictNone.
const (
	VerdictRequired = "required"
	VerdictNone     = "none"
)

// Task.Config keys set by the parser. Agent tasks store the runner name,
// the prompt file path as written (relative to the workflow file) and the
// optional model, effort, permission mode, allowed tools (comma-separated)
// and budget (decimal USD); resolving them is the composition root's job.
const (
	ConfigCommand        = "command"
	ConfigRunner         = "runner"
	ConfigPromptFile     = "prompt_file"
	ConfigModel          = "model"
	ConfigEffort         = "effort"
	ConfigPermissionMode = "permission_mode"
	ConfigAllowedTools   = "allowed_tools"
	ConfigMaxBudgetUSD   = "max_budget_usd"
	// ConfigFollowupPromptFile is the follow-up prompt file as written. A
	// task with one continues its agent session in every iteration after
	// the first and sends the follow-up instead of the prompt.
	ConfigFollowupPromptFile = "followup_prompt_file"
)

// agentOnly are the Config keys only agent tasks may set.
var agentOnly = []string{ConfigRunner, ConfigPromptFile, ConfigModel, ConfigEffort,
	ConfigPermissionMode, ConfigAllowedTools, ConfigMaxBudgetUSD, ConfigFollowupPromptFile}

// idPattern restricts identifiers so they are safe as path components.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ReservedEnvPrefix marks variables set by gogol itself.
const ReservedEnvPrefix = "GOGOL_"

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidID reports whether s is a valid workflow, task or run identifier.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Workflow is a validated workflow definition with defaults applied.
type Workflow struct {
	Version     string `json:"version"`
	Name        string `json:"name"`
	MaxParallel int    `json:"max_parallel"`
	// Worktree asks for the run to work in a git worktree of its own; the
	// run's stored fields say whether it has one.
	Worktree bool `json:"worktree,omitempty"`
	// Sandbox asks for the processes of agent tasks to be confined by the
	// operating system so that they cannot write outside the working
	// directory and the paths in SandboxWrite, nor to the state directory. It
	// is the effective value: a flag of `run` overrides the
	// workflow file's before the snapshot is taken, so a resume follows it.
	Sandbox bool `json:"sandbox,omitempty"`
	// SandboxChosen: the workflow file or a flag says whether to use the
	// sandbox, either way. It is not stored: it only tells a start whether
	// unconfined agents are what someone asked for.
	SandboxChosen bool `json:"-"`
	// SandboxWrite lists further paths sandboxed agents may write, absolute
	// or starting with "~/".
	SandboxWrite []string `json:"sandbox_write,omitempty"`
	// SandboxDenyRead lists paths sandboxed agents may neither read nor
	// write, besides BuiltinDenyRead; SandboxAllowRead lists the entries of
	// BuiltinDenyRead that do not apply. DeniedRead gives the result.
	SandboxDenyRead  []string `json:"sandbox_deny_read,omitempty"`
	SandboxAllowRead []string `json:"sandbox_allow_read,omitempty"`
	// MaxSpendUSD and MaxAgentRuns are the run budget: the most
	// the run's agent attempts may spend, in USD, and the most agent
	// attempts it may start. Zero (also in snapshots from before budgets
	// existed) means no limit.
	MaxSpendUSD  float64 `json:"max_spend_usd,omitempty"`
	MaxAgentRuns int     `json:"max_agent_runs,omitempty"`
	// TokenPrices are the operator's prices per model, used only
	// to estimate the cost of an agent run that reports token usage but no
	// cost; never by the run budget. Frozen with the snapshot; nil (also in
	// snapshots from before the setting) means no estimates.
	TokenPrices map[string]TokenPrice `json:"token_prices,omitempty"`
	// LiveSpendStop asks gogol to meter a running agent run from the token
	// usage its stream reports, priced with TokenPrices, and to stop it once
	// its live estimate passes its task's cap or the run's spend limit.
	// Frozen with the snapshot and omitted when false, so a workflow
	// without it has the snapshot it had before the setting existed.
	LiveSpendStop bool `json:"live_spend_stop,omitempty"`
	// AssumptionApproval is the file's default of the setting:
	// AssumptionTask or empty. It is kept for warnings and the plan; what
	// applies to a task is the task's own field.
	AssumptionApproval string `json:"assumption_approval,omitempty"`
	// Notify is the command run when a task or the run reaches a state it
	// lists (execution.notify); nil when none. Frozen with the snapshot and
	// omitted when unset, so a workflow without it has the snapshot it had
	// before the setting existed.
	Notify *Notify `json:"notify,omitempty"`
	// Setup is the command that prepares every checkout gogol makes
	// (execution.setup); nil when none. Frozen with the snapshot and
	// omitted when unset, so a workflow without it has the snapshot it had
	// before the setting existed.
	Setup *Setup `json:"setup,omitempty"`
	Tasks []Task `json:"tasks"`
}

// MaxAgentRunsLimit is the largest max_agent_runs: more is almost certainly
// a mistake.
const MaxAgentRunsLimit = 10000

// Task is an immutable description of a task and its dependencies.
type Task struct {
	ID          string            `json:"id"`
	Executor    string            `json:"executor"`
	DependsOn   []string          `json:"depends_on"`
	Config      map[string]string `json:"config"` // executor-specific
	Timeout     time.Duration     `json:"timeout"`
	MaxAttempts int               `json:"max_attempts"`
	// MaxIterations bounds how often the task's work is redone after an
	// attempt ends unmet (a fail verdict or a failing check). Above 1 the
	// task loops until its checks pass; max_attempts then applies within
	// each iteration. Zero (snapshots from before loops existed) means 1:
	// use Iterations.
	MaxIterations int           `json:"max_iterations,omitempty"`
	RetryDelay    time.Duration `json:"retry_delay"`
	RetrySafe     bool          `json:"retry_safe"`
	// KillGrace is the time between the polite stop signal and a forced kill
	// on timeout or cancellation. Zero means kill immediately.
	KillGrace time.Duration `json:"kill_grace"`
	// StallTimeout, if set, stops an agent attempt whose program writes
	// nothing to stdout or stderr for this long, and records it as a
	// timeout of class stalled. Zero means off.
	StallTimeout time.Duration `json:"stall_timeout,omitempty"`
	// MaxRateLimitWait bounds the total time an agent task is scheduled to
	// wait for rate-limit resets, from its start or an operator's last retry.
	// The effective value (task, execution or the default) is
	// frozen here; zero (also in snapshots from before the setting, and for
	// shell tasks) means the task never waits for a reset.
	MaxRateLimitWait time.Duration `json:"max_rate_limit_wait,omitempty"`
	// Env is an allowlist of environment variable names for the task. nil
	// means the task inherits the whole environment; a non-nil list (even an
	// empty one) restricts it to the listed variables.
	Env []string `json:"env"`
	// Checks are shell commands the engine runs, in order, after the task's
	// work reports a pass verdict. They are the task's evidence of success.
	Checks []Check `json:"checks,omitempty"`
	// Verdict is the verdict mode of an agent task: VerdictRequired or
	// VerdictNone. Empty for shell tasks, whose exit status is the verdict.
	Verdict string `json:"verdict,omitempty"`
	// ProtectedFiles are path globs (relative to the working directory) the
	// attempt must not create, change or delete; Writes, if set, are the only
	// paths it may change. Either makes the task guarded.
	ProtectedFiles []string `json:"protected_files,omitempty"`
	Writes         []string `json:"writes,omitempty"`
	// OutputFiles are the files the task hands to its dependents:
	// output name -> path relative to the working directory, captured after
	// the task succeeds. ResultSchemaFile is the schema file of the task's
	// structured result as written (relative to the workflow file), empty
	// when it declares none or declares its schema inline; ResultSchema is
	// that file's text, frozen into the snapshot when the workflow is loaded
	// (LoadSchemas), or the inline schema converted to JSON by Parse.
	OutputFiles      map[string]string `json:"output_files,omitempty"`
	ResultSchemaFile string            `json:"result_schema_file,omitempty"`
	ResultSchema     string            `json:"result_schema,omitempty"`
	// Inputs are named references to outputs of tasks this one depends on:
	// input name -> "<task>.files.<name>" or "<task>.result".
	Inputs map[string]string `json:"inputs,omitempty"`
	// TriggerRule is TriggerAllSuccess or TriggerAllDone as written; empty
	// (also in snapshots from before trigger rules existed) is
	// TriggerAllSuccess. AlwaysRun makes the task a finalizer: it implies
	// TriggerAllDone (Parse sets it) and the task still runs while the run
	// is being cancelled. Use Rule for the effective rule.
	TriggerRule string `json:"trigger_rule,omitempty"`
	AlwaysRun   bool   `json:"always_run,omitempty"`
	// Review is the task's independent reviewer; nil when it has
	// none, also in snapshots from before reviews existed.
	Review *Review `json:"review,omitempty"`
	// Rollback is RollbackTaskStart when every automatic follow-up attempt
	// of a loop task starts from the tree as it was at the start of the
	// task; RollbackNone or empty (also in snapshots from before
	// the field) when the next attempt works in the tree the last one left.
	Rollback string `json:"rollback,omitempty"`
	// AssumptionApproval is the effective setting of the task:
	// AssumptionTask when the decisions the agent reports having taken on
	// its own need the operator's decision before the task succeeds, empty
	// (also in snapshots from before the setting) otherwise.
	AssumptionApproval string `json:"assumption_approval,omitempty"`
	// DoneIf is the task's completion probe: a shell command that
	// answers whether the task's effect is already there, which recovery
	// asks before it runs an interrupted attempt again. Its Name is empty.
	// nil when the task declares none, also in snapshots from before the
	// field.
	DoneIf *Check `json:"done_if,omitempty"`
	// Isolation is where the task's attempts work: empty (also in
	// snapshots from before the field) for the run's working directory,
	// IsolationWorktree for a lane, a linked worktree of the task's own
	// that is merged into the run's branch under evidence.
	Isolation string `json:"isolation,omitempty"`
}

// IsolationWorktree is the value of isolation that makes a task a lane.
const IsolationWorktree = "worktree"

// Lane reports whether the task's attempts work in a lane of their own.
func (t Task) Lane() bool { return t.Isolation == IsolationWorktree }

// Values of assumption_approval. AssumptionRun, approval at the
// end of the run, is reserved and refused until it is built.
const (
	AssumptionOff  = "off"
	AssumptionTask = "task"
	AssumptionRun  = "run"
)

// UnderAssumptionApproval reports whether the task's reported assumptions
// need the operator's decision.
func (t Task) UnderAssumptionApproval() bool { return t.AssumptionApproval == AssumptionTask }

// Values of Task.Rollback.
const (
	RollbackTaskStart = "task_start"
	RollbackNone      = "none"
)

// RollsBack reports whether the task's automatic follow-up attempts start
// with a rollback to the task start.
func (t Task) RollsBack() bool { return t.Rollback == RollbackTaskStart }

// Review is the independent reviewer of an agent task. Config has
// the shape of an agent task's Config: the parser sets runner, prompt_file,
// model, effort, permission_mode, allowed_tools and max_budget_usd; runner
// preparation adds the resolved runner and the prompt text, so that the
// snapshot freezes them. Timeout bounds the reviewer's run.
type Review struct {
	Config  map[string]string `json:"config"`
	Timeout time.Duration     `json:"timeout"`
}

// CapUSD is the review's max_budget_usd, 0 when it sets none.
func (r *Review) CapUSD() float64 {
	if r == nil {
		return 0
	}
	v, err := strconv.ParseFloat(r.Config[ConfigMaxBudgetUSD], 64)
	if err != nil {
		return 0
	}
	return v
}

// Exclusive reports whether the task's attempts run alone: a guarded task, a
// reviewed one, whose reviewer must be the only one that
// could change the tree while it runs, and one that rolls back,
// whose rollback rewrites the tree.
func (t Task) Exclusive() bool { return t.Guarded() || t.Review != nil || t.RollsBack() }

// Rule returns the task's effective trigger rule.
func (t Task) Rule() string {
	if t.AlwaysRun || t.TriggerRule == TriggerAllDone {
		return TriggerAllDone
	}
	return TriggerAllSuccess
}

// HasResult reports whether the task declares a structured result.
func (t Task) HasResult() bool { return t.ResultSchemaFile != "" || t.ResultSchema != "" }

// HasOutputs reports whether the task declares any output.
func (t Task) HasOutputs() bool { return len(t.OutputFiles) > 0 || t.HasResult() }

// Guarded reports whether the task's attempts run under the write boundary.
func (t Task) Guarded() bool { return len(t.ProtectedFiles) > 0 || len(t.Writes) > 0 }

// Iterations returns the task's iteration limit: MaxIterations, or 1 for
// a task stored before loops existed.
func (t Task) Iterations() int {
	if t.MaxIterations < 1 {
		return 1
	}
	return t.MaxIterations
}

// Check is a named shell command whose exit status is evidence for a task.
type Check struct {
	Name    string        `json:"name"`
	Command string        `json:"command"`
	Timeout time.Duration `json:"timeout"`
	// LaneOnly marks a check of a lane task that judges the lane's own
	// change, measured from GOGOL_LANE_BASE: it runs in the
	// lane, on the lane's merge candidate and in verify's re-runs at those
	// commits, and nowhere else.
	LaneOnly bool `json:"lane_only,omitempty"`
}

// Task returns the task with the given id.
func (w *Workflow) Task(id string) (Task, bool) {
	for _, t := range w.Tasks {
		if t.ID == id {
			return t, true
		}
	}
	return Task{}, false
}

// ValidationError lists every problem found in a workflow.
type ValidationError struct {
	Problems []string
}

func (e *ValidationError) Error() string {
	return "invalid workflow:\n  - " + strings.Join(e.Problems, "\n  - ")
}
