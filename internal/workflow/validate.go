package workflow

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/gogol-ai/gogol/internal/glob"
)

// ValidSandboxPath checks a path configured as writable for sandboxed
// agents, as written: absolute or starting with "~/", free of ".." and
// control characters, and not the file system root or the home directory.
func ValidSandboxPath(path string) error {
	switch {
	case path == "":
		return errors.New("is empty")
	case strings.ContainsAny(path, "\x00\n\r"):
		return errors.New("contains a control character")
	case !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "~/"):
		return errors.New("must be absolute or start with ~/")
	case path == "/" || path == "~/":
		return errors.New("is too broad")
	}
	if slices.Contains(strings.Split(path, "/"), "..") {
		return errors.New("must not contain ..")
	}
	return nil
}

// ValidSpendLimit reports whether v is a usable max_spend_usd: positive,
// finite, in whole cents (at most 2 fraction digits).
func ValidSpendLimit(v float64) bool {
	if !(v > 0) || math.IsInf(v, 0) {
		return false
	}
	c := v * 100
	return math.Abs(c-math.Round(c)) < 1e-6
}

// TaskLabel names task i of a workflow in a problem: by its id, or by its
// place when it has none.
func TaskLabel(i int, id string) string {
	if id == "" {
		return fmt.Sprintf("task #%d", i+1)
	}
	return fmt.Sprintf("task %q", id)
}

// Validate returns all problems found in w. An empty result means the
// workflow is valid.
func Validate(w *Workflow) []string {
	p := validateSettings(w)
	add := func(format string, args ...any) { p = append(p, fmt.Sprintf(format, args...)) }
	folded := map[string]string{} // lower-cased id -> first id
	for i, t := range w.Tasks {
		label := TaskLabel(i, t.ID)
		validateTaskID(t, label, folded, add)
		validateTask(w, t, label, add)
	}
	validateGraph(w, add)
	p = append(p, validateOutputs(w)...)
	return p
}

// validateSettings checks the workflow's own fields and its execution
// settings.
func validateSettings(w *Workflow) []string {
	var p []string
	add := func(format string, args ...any) { p = append(p, fmt.Sprintf(format, args...)) }

	if w.Version != Version {
		if w.Version == "" {
			add("version is required (version: %s)", Version)
		} else {
			add("unsupported version %q (want %q)", w.Version, Version)
		}
	}
	if !ValidID(w.Name) {
		add("invalid workflow name %q (allowed: %s)", w.Name, idPattern)
	}
	if w.MaxParallel < 1 || w.MaxParallel > MaxParallelLimit {
		add("execution.max_parallel must be between 1 and %d, got %d", MaxParallelLimit, w.MaxParallel)
	}
	if w.MaxSpendUSD != 0 && !ValidSpendLimit(w.MaxSpendUSD) {
		add("execution.max_spend_usd must be a positive amount in USD with at most 2 decimals, got %v", w.MaxSpendUSD)
	}
	if w.LiveSpendStop && len(w.TokenPrices) == 0 {
		add("execution.live_spend_stop needs execution.token_prices: a running attempt's spending is measured with execution.token_prices")
	}
	p = append(p, w.Notify.Problems()...)
	p = append(p, w.Setup.Problems()...)
	if w.MaxAgentRuns < 0 || w.MaxAgentRuns > MaxAgentRunsLimit {
		add("execution.max_agent_runs must be between 1 and %d, got %d", MaxAgentRunsLimit, w.MaxAgentRuns)
	}
	seenWrite := map[string]bool{}
	for i, path := range w.SandboxWrite {
		if err := ValidSandboxPath(path); err != nil {
			add("execution.sandbox_write[%d]: %q %v", i, path, err)
		} else if seenWrite[path] {
			add("execution.sandbox_write[%d]: duplicate path %q", i, path)
		}
		seenWrite[path] = true
	}
	p = append(p, w.readProblems()...)
	if len(w.Tasks) == 0 {
		add("workflow has no tasks")
	}
	return p
}

// validateTaskID checks the id of task t against the ids before it;
// folded maps each lower-cased id seen so far to its first spelling.
// Ids and check names become file and directory names (logs, notes),
// and macOS file systems ignore case: "A" and "a" would share them.
func validateTaskID(t Task, label string, folded map[string]string, add func(string, ...any)) {
	prev, dup := folded[strings.ToLower(t.ID)]
	switch {
	case !ValidID(t.ID):
		add("%s: invalid id (allowed: %s)", label, idPattern)
	case dup && prev == t.ID:
		add("%s: duplicate task id", label)
	case dup:
		add("%s: id differs from task %q only in case; their logs and notes would share files", label, prev)
	case strings.Contains(strings.ToLower(t.ID), ".check-"):
		// Check logs are named <task>.<attempt>.check-<check>.
		add("%s: id must not contain \".check-\"; its logs could share files with another task's checks", label)
	}
	if !dup {
		folded[strings.ToLower(t.ID)] = t.ID
	}
}

// validateTask checks the fields of task t, in the order their problems
// are reported.
func validateTask(w *Workflow, t Task, label string, add func(string, ...any)) {
	validateNULBytes(t, label, add)
	caps, known := ExecutorCapabilities(t.Executor)
	switch {
	case t.Executor == "":
		add("%s: executor is required (%s)", label, executorList())
	case !known:
		add("%s: unsupported executor %q (want %s)", label, t.Executor, executorList())
	case !caps.Runner:
		validateShellTask(t, label, add)
	default:
		validateAgentTask(t, label, add)
	}
	// The run budget reserves each attempt's own cap.
	if caps.Metered && w.MaxSpendUSD > 0 {
		capUSD, err := strconv.ParseFloat(t.Config[ConfigMaxBudgetUSD], 64)
		switch {
		case t.Config[ConfigMaxBudgetUSD] == "":
			add("%s: execution.max_spend_usd needs max_budget_usd on every agent task: the run budget reserves each attempt's cap before it starts", label)
		case err == nil && capUSD > w.MaxSpendUSD:
			add("%s: max_budget_usd %v exceeds execution.max_spend_usd %v", label, capUSD, w.MaxSpendUSD)
		}
	}
	if t.Timeout <= 0 || t.Timeout > MaxTimeout {
		add("%s: timeout must be positive and at most %s, got %s", label, MaxTimeout, t.Timeout)
	}
	if t.Review != nil {
		validateReview(w, t, label, add)
	}
	validateIterations(t, label, add)
	if t.DoneIf != nil {
		validateDoneIf(t, label, add)
	}
	problemsOfLane(w, t, label, add)
	validateLimits(t, label, add)
	validateVerdict(t, label, add)
	validateGlobs(t, label, add)
	validateChecks(t, label, add)
	validateTrigger(t, label, add)
	validateEnv(t, label, add)
}

// validateNULBytes checks the strings of task t that reach a program.
func validateNULBytes(t Task, label string, add func(string, ...any)) {
	// A NUL byte cannot reach a program (argv and environment are
	// C strings): the attempt would fail at start instead.
	// Only the workflow's own fields: a stored snapshot also holds what
	// runner preparation added (the prompt text, which a stdin runner
	// may pass with NUL bytes).
	for _, k := range []string{ConfigCommand, ConfigRunner, ConfigPromptFile, ConfigModel, ConfigEffort,
		ConfigPermissionMode, ConfigAllowedTools, ConfigMaxBudgetUSD, ConfigFollowupPromptFile} {
		if strings.ContainsRune(t.Config[k], 0) {
			add("%s: %s must not contain a NUL byte", label, yamlName(k))
		}
	}
	for _, c := range t.Checks {
		if strings.ContainsRune(c.Command, 0) {
			add("%s: check %q: command must not contain a NUL byte", label, c.Name)
		}
	}
}

// validateShellTask checks what only a shell task has or must not have.
func validateShellTask(t Task, label string, add func(string, ...any)) {
	if strings.TrimSpace(t.Config[ConfigCommand]) == "" {
		add("%s: shell executor requires a non-empty command", label)
	}
	for _, k := range agentOnly {
		if _, ok := t.Config[k]; ok {
			add("%s: %s is only allowed on agent tasks", label, yamlName(k))
		}
	}
}

// validateAgentTask checks what only an agent task has or must not have.
func validateAgentTask(t Task, label string, add func(string, ...any)) {
	if strings.TrimSpace(t.Config[ConfigRunner]) == "" {
		add("%s: agent executor requires a runner", label)
	}
	if strings.TrimSpace(t.Config[ConfigPromptFile]) == "" {
		add("%s: agent executor requires a prompt file", label)
	}
	if _, ok := t.Config[ConfigCommand]; ok {
		add("%s: command is not allowed on agent tasks (the runner defines the program)", label)
	}
	// Passed as the argument after a flag: one starting with "-"
	// could be read as an option of its own.
	for _, k := range []string{ConfigModel, ConfigEffort} {
		if v := t.Config[k]; strings.HasPrefix(v, "-") {
			add("%s: %s %q must not start with \"-\"", label, k, v)
		}
	}
}

// validateIterations checks max_attempts, max_iterations and what needs
// a loop: followup_prompt and rollback.
func validateIterations(t Task, label string, add func(string, ...any)) {
	if t.MaxAttempts < 1 || t.MaxAttempts > MaxAttempts {
		add("%s: max_attempts must be between 1 and %d, got %d", label, MaxAttempts, t.MaxAttempts)
	}
	if t.MaxIterations < 0 || t.MaxIterations > MaxIterations {
		add("%s: max_iterations must be between 1 and %d, got %d", label, MaxIterations, t.MaxIterations)
	}
	if _, ok := t.Config[ConfigFollowupPromptFile]; ok && t.Caps().Session && t.Iterations() < 2 {
		add("%s: followup_prompt needs a loop (max_iterations above 1): it is sent when an iteration continues the previous one's agent session", label)
	}
	switch {
	case t.Rollback == "" || t.Rollback == RollbackNone:
	case t.Rollback != RollbackTaskStart:
		add("%s: rollback must be %q or %q, got %q", label, RollbackTaskStart, RollbackNone, t.Rollback)
	case t.Iterations() < 2:
		add("%s: rollback: %s needs max_iterations above 1: a rollback runs only before an automatic follow-up attempt of a loop", label, RollbackTaskStart)
	default:
		if _, ok := t.Config[ConfigFollowupPromptFile]; ok {
			add("%s: rollback: %s and followup_prompt exclude each other: a rolled-back attempt starts a new agent session, which cannot continue the previous one", label, RollbackTaskStart)
		}
	}
}

// validateDoneIf checks the completion probe of task t.
func validateDoneIf(t Task, label string, add func(string, ...any)) {
	d := t.DoneIf
	// The probe of an interrupted task. A task adopted by
	// it has no finished attempt, so nothing that only a finished
	// attempt produces may be declared with it.
	if strings.TrimSpace(d.Command) == "" {
		add("%s: done_if requires a non-empty command", label)
	}
	if strings.ContainsRune(d.Command, 0) {
		add("%s: done_if: command must not contain a NUL byte", label)
	}
	if d.Timeout <= 0 || d.Timeout > MaxTimeout {
		add("%s: done_if: timeout must be positive and at most %s, got %s", label, MaxTimeout, d.Timeout)
	}
	if caps, known := ExecutorCapabilities(t.Executor); known && !caps.DoneIf {
		add("%s: done_if is for shell tasks: an agent task's effect is the working tree, where running again is the answer", label)
	}
	for _, x := range []struct {
		field string
		set   bool
	}{
		{"checks", len(t.Checks) > 0},
		{"outputs", t.HasOutputs()},
		{"protected_files", len(t.ProtectedFiles) > 0},
		{"writes", len(t.Writes) > 0},
		{"rollback", t.RollsBack()},
	} {
		if x.set {
			add("%s: done_if and %s exclude each other: a task adopted by its probe has no finished attempt that could have produced them", label, x.field)
		}
	}
}

// validateLimits checks what ends a loop and the task's time limits:
// retry_delay, kill_grace, max_rate_limit_wait and stall_timeout.
func validateLimits(t Task, label string, add func(string, ...any)) {
	if t.Iterations() > 1 && len(t.Checks) == 0 && !t.HasResult() {
		add("%s: max_iterations %d needs a check or a declared result (outputs.result) to end on: a loop ends only when the task's checks pass and its result matches its schema", label, t.MaxIterations)
	}
	if t.RetryDelay < 0 || t.RetryDelay > MaxRetryDelay {
		add("%s: retry_delay must be between 0 and %s, got %s", label, MaxRetryDelay, t.RetryDelay)
	}
	if t.KillGrace < 0 || t.KillGrace > MaxKillGrace {
		add("%s: kill_grace must be between 0 and %s, got %s", label, MaxKillGrace, t.KillGrace)
	}
	switch {
	case t.MaxRateLimitWait == 0:
	case !t.Caps().Metered:
		add("%s: max_rate_limit_wait applies to agent tasks only", label)
	case t.MaxRateLimitWait < 0 || t.MaxRateLimitWait > MaxRateLimitWait:
		add("%s: max_rate_limit_wait must be a duration from 0s to %s, got %s", label, RateLimitRange, t.MaxRateLimitWait)
	}
	switch {
	case t.StallTimeout == 0:
	case !t.Caps().Stall:
		add("%s: stall_timeout applies to agent tasks only (a shell task is bounded by its timeout)", label)
	case t.StallTimeout < MinStallTimeout:
		add("%s: stall_timeout must be at least %s, got %s", label, MinStallTimeout, t.StallTimeout)
	case t.StallTimeout >= t.Timeout:
		add("%s: stall_timeout %s must be below timeout %s: it could never fire first", label, t.StallTimeout, t.Timeout)
	}
}

// validateVerdict checks the verdict mode of task t.
func validateVerdict(t Task, label string, add func(string, ...any)) {
	switch {
	case t.Verdict == "":
	case !t.Caps().Verdict:
		add("%s: verdict is only allowed on agent tasks (a shell task's exit status is its verdict)", label)
	case t.Verdict != VerdictRequired && t.Verdict != VerdictNone:
		add("%s: verdict must be %q or %q, got %q", label, VerdictRequired, VerdictNone, t.Verdict)
	}
}

// validateGlobs checks protected_files and writes.
func validateGlobs(t Task, label string, add func(string, ...any)) {
	for _, list := range []struct {
		field string
		globs []string
	}{{"protected_files", t.ProtectedFiles}, {"writes", t.Writes}} {
		seenGlob := map[string]bool{}
		for _, g := range list.globs {
			if err := glob.Validate(g); err != nil {
				add("%s: invalid glob %q in %s: %v", label, g, list.field, err)
			} else if seenGlob[g] {
				add("%s: glob %q listed more than once in %s", label, g, list.field)
			}
			seenGlob[g] = true
		}
	}
}

// validateChecks checks the names, commands and timeouts of the checks.
func validateChecks(t Task, label string, add func(string, ...any)) {
	seenCheck := map[string]bool{}
	for j, c := range t.Checks {
		switch {
		case !ValidID(c.Name):
			add("%s: check #%d: invalid name %q (allowed: %s)", label, j+1, c.Name, idPattern)
		case seenCheck[strings.ToLower(c.Name)]:
			add("%s: duplicate check name %q (names are compared ignoring case)", label, c.Name)
		}
		seenCheck[strings.ToLower(c.Name)] = true
		if strings.TrimSpace(c.Command) == "" {
			add("%s: check %q requires a non-empty command", label, c.Name)
		}
		if c.Timeout <= 0 || c.Timeout > MaxTimeout {
			add("%s: check %q: timeout must be positive and at most %s", label, c.Name, MaxTimeout)
		}
	}
}

// validateTrigger checks trigger_rule and always_run.
func validateTrigger(t Task, label string, add func(string, ...any)) {
	switch {
	case t.TriggerRule != "" && t.TriggerRule != TriggerAllSuccess && t.TriggerRule != TriggerAllDone:
		add("%s: trigger_rule must be %q or %q, got %q", label, TriggerAllSuccess, TriggerAllDone, t.TriggerRule)
	case t.AlwaysRun && t.TriggerRule == TriggerAllSuccess:
		add("%s: always_run: true runs the task after failed dependencies (it implies trigger_rule: %s) and contradicts trigger_rule: %s; remove one", label, TriggerAllDone, TriggerAllSuccess)
	}
}

// validateEnv checks the env allowlist.
func validateEnv(t Task, label string, add func(string, ...any)) {
	seenEnv := map[string]bool{}
	for _, name := range t.Env {
		switch {
		case !envNamePattern.MatchString(name):
			add("%s: invalid env name %q (allowed: %s)", label, name, envNamePattern)
		case strings.HasPrefix(name, ReservedEnvPrefix):
			add("%s: env name %q is reserved (%s* is set by gogol)", label, name, ReservedEnvPrefix)
		case seenEnv[name]:
			add("%s: env name %q listed more than once", label, name)
		}
		seenEnv[name] = true
	}
}

// problemsOfLane checks isolation and lane_only on task t.
func problemsOfLane(w *Workflow, t Task, label string, add func(string, ...any)) {
	for _, c := range t.Checks {
		if c.LaneOnly && !t.Lane() {
			add("%s: check %q: lane_only applies to checks of a task with isolation: %s", label, c.Name, IsolationWorktree)
		}
	}
	switch t.Isolation {
	case "":
		return
	case IsolationWorktree:
	default:
		add("%s: isolation must be %q, got %q", label, IsolationWorktree, t.Isolation)
		return
	}
	if !t.Caps().Lanes {
		add("%s: isolation: %s is for agent tasks", label, IsolationWorktree)
	}
	if len(t.Writes) == 0 {
		add("%s: isolation: %s needs writes: a lane's area is declared", label, IsolationWorktree)
	}
	if t.RollsBack() {
		add("%s: isolation: %s and rollback exclude each other", label, IsolationWorktree)
	}
	if t.AlwaysRun {
		add("%s: isolation: %s and always_run exclude each other: a finalizer belongs on the run's tree", label, IsolationWorktree)
	}
	if t.AssumptionApproval == AssumptionTask || w.AssumptionApproval == AssumptionTask {
		add("%s: isolation: %s and assumption_approval exclude each other: an approval of assumptions anchors the run's tree", label, IsolationWorktree)
	}
	if !w.Worktree {
		add("%s: isolation: %s needs execution.worktree: true: a lane is made from the run's branch", label, IsolationWorktree)
	}
}

// validateReview checks the review of task t. What its runner can
// express, and whether it is read-only, is checked when the runner is
// resolved (runner.Prepare).
func validateReview(w *Workflow, t Task, label string, add func(string, ...any)) {
	r := t.Review
	if !t.Caps().Verdict {
		add("%s: review is only allowed on agent tasks (a reviewer judges an agent's verdict and changes)", label)
		return
	}
	if r.Config == nil {
		add("%s: review has no settings", label)
		return
	}
	if strings.TrimSpace(r.Config[ConfigRunner]) == "" {
		add("%s: review requires a runner", label)
	}
	if strings.TrimSpace(r.Config[ConfigPromptFile]) == "" {
		add("%s: review requires a prompt file", label)
	}
	for _, k := range []string{ConfigRunner, ConfigPromptFile, ConfigModel, ConfigEffort,
		ConfigPermissionMode, ConfigAllowedTools, ConfigMaxBudgetUSD} {
		if strings.ContainsRune(r.Config[k], 0) {
			add("%s: review.%s must not contain a NUL byte", label, yamlName(k))
		}
	}
	for _, k := range []string{ConfigModel, ConfigEffort} {
		if v := r.Config[k]; strings.HasPrefix(v, "-") {
			add("%s: review.%s %q must not start with \"-\"", label, k, v)
		}
	}
	if r.Timeout <= 0 || r.Timeout > MaxTimeout {
		add("%s: review.timeout must be positive and at most %s, got %s", label, MaxTimeout, r.Timeout)
	}
	// The run budget reserves the work's and the review's caps together
	// before an attempt starts.
	if w.MaxSpendUSD > 0 {
		reviewCap := r.CapUSD()
		taskCap, err := strconv.ParseFloat(t.Config[ConfigMaxBudgetUSD], 64)
		switch {
		case r.Config[ConfigMaxBudgetUSD] == "":
			add("%s: execution.max_spend_usd needs review.max_budget_usd: the run budget reserves the review's cap with the work's before an attempt starts", label)
		case err == nil && reviewCap > 0 && math.Round((taskCap+reviewCap)*100) > math.Round(w.MaxSpendUSD*100):
			add("%s: max_budget_usd %v and review.max_budget_usd %v exceed execution.max_spend_usd %v: one attempt could need %.2f",
				label, taskCap, reviewCap, w.MaxSpendUSD, taskCap+reviewCap)
		}
	}
}

// yamlName maps a Config key back to the workflow field that sets it.
func yamlName(configKey string) string {
	switch configKey {
	case ConfigPromptFile:
		return "prompt"
	case ConfigFollowupPromptFile:
		return "followup_prompt"
	}
	return configKey
}
