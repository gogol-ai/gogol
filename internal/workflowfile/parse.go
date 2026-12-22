package workflowfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/yamlerr"
)

type rawWorkflow struct {
	Version   string       `yaml:"version"`
	Name      string       `yaml:"name"`
	Execution rawExecution `yaml:"execution"`
	Tasks     []rawTask    `yaml:"tasks"`
}

type rawExecution struct {
	MaxParallel *int `yaml:"max_parallel"`
	// A node, so that a value that is not a boolean is reported by name
	// (the decoder's own message names only the line).
	Worktree yaml.Node `yaml:"worktree"`
	// Sandbox is a node for the same reason; SandboxWrite is checked after
	// decoding, so that a bad entry is named.
	Sandbox      yaml.Node `yaml:"sandbox"`
	SandboxWrite []string  `yaml:"sandbox_write"`
	// Checked after decoding, as sandbox_write is.
	SandboxDenyRead  []string `yaml:"sandbox_deny_read"`
	SandboxAllowRead []string `yaml:"sandbox_allow_read"`
	// The run budget; pointers tell an explicit 0 (a mistake)
	// from absence.
	MaxSpendUSD *float64 `yaml:"max_spend_usd"`
	// A node: the decoder would truncate 1.5 to 1.
	MaxAgentRuns yaml.Node `yaml:"max_agent_runs"`
	// The default max_rate_limit_wait of the agent tasks.
	MaxRateLimitWait *string `yaml:"max_rate_limit_wait"`
	// Prices per model for estimated costs; a node, so that each
	// price is checked as written (a quoted number is an error).
	TokenPrices yaml.Node `yaml:"token_prices"`
	// The live spend stop; a node, so that a value that is not a boolean is
	// reported by name.
	LiveSpendStop yaml.Node `yaml:"live_spend_stop"`
	// The default of the agent tasks that end with a verdict line.
	AssumptionApproval string `yaml:"assumption_approval"`
	// The notification command; a node, since it is a command or a mapping.
	Notify yaml.Node `yaml:"notify"`
	// The command that prepares a checkout; a node, so that each key is
	// checked and named.
	Setup yaml.Node `yaml:"setup"`
}

type rawTask struct {
	ID            string   `yaml:"id"`
	Executor      string   `yaml:"executor"`
	DependsOn     []string `yaml:"depends_on"`
	Command       string   `yaml:"command"`
	Timeout       *string  `yaml:"timeout"`
	MaxAttempts   *int     `yaml:"max_attempts"`
	MaxIters      *int     `yaml:"max_iterations"`
	RetryDelay    *string  `yaml:"retry_delay"`
	RetrySafe     bool     `yaml:"retry_safe"`
	KillGrace     *string  `yaml:"kill_grace"`
	StallTimeout  *string  `yaml:"stall_timeout"`
	RateLimitWait *string  `yaml:"max_rate_limit_wait"`
	Runner        string   `yaml:"runner"`
	Prompt        string   `yaml:"prompt"`
	Followup      string   `yaml:"followup_prompt"`
	Model         string   `yaml:"model"`
	Effort        string   `yaml:"effort"`
	// Permissions and spend of agent tasks.
	PermissionMode string     `yaml:"permission_mode"`
	AllowedTools   *[]string  `yaml:"allowed_tools"`
	MaxBudgetUSD   *float64   `yaml:"max_budget_usd"`
	Env            []string   `yaml:"env"`
	Checks         []rawCheck `yaml:"checks"`
	Verdict        string     `yaml:"verdict"`
	// Pointers: an empty list is a mistake to report, not the same as absent.
	ProtectedFiles *[]string `yaml:"protected_files"`
	Writes         *[]string `yaml:"writes"`
	// Outputs and inputs between tasks.
	Outputs *rawOutputs       `yaml:"outputs"`
	Inputs  map[string]string `yaml:"inputs"`
	// Trigger rules. AlwaysRun is a node so that a value that is
	// not a boolean is reported by name.
	TriggerRule string    `yaml:"trigger_rule"`
	AlwaysRun   yaml.Node `yaml:"always_run"`
	// The independent reviewer.
	Review *rawReview `yaml:"review"`
	// Rollback before automatic follow-up attempts.
	Rollback string `yaml:"rollback"`
	// Whether reported assumptions need the operator's decision.
	AssumptionApproval string `yaml:"assumption_approval"`
	// The completion probe of an interrupted task. A node, so
	// that a value that is not a mapping is reported by name.
	DoneIf yaml.Node `yaml:"done_if"`
	// A lane of the task's own.
	Isolation string `yaml:"isolation"`
}

type rawReview struct {
	Runner         string    `yaml:"runner"`
	Prompt         string    `yaml:"prompt"`
	Model          string    `yaml:"model"`
	Effort         string    `yaml:"effort"`
	PermissionMode string    `yaml:"permission_mode"`
	AllowedTools   *[]string `yaml:"allowed_tools"`
	MaxBudgetUSD   *float64  `yaml:"max_budget_usd"`
	Timeout        *string   `yaml:"timeout"`
}

type rawOutputs struct {
	Files  map[string]string `yaml:"files"`
	Result *rawResult        `yaml:"result"`
}

type rawResult struct {
	// Schema is a file path (a string) or the schema itself (a mapping); a
	// node, so that the mapping is converted exactly.
	Schema yaml.Node `yaml:"schema"`
}

type rawCheck struct {
	Name     string  `yaml:"name"`
	Command  string  `yaml:"command"`
	Timeout  *string `yaml:"timeout"`
	LaneOnly bool    `yaml:"lane_only"`
}

// workflowTypes are the types above, for the errors of the decoder.
var workflowTypes = []yamlerr.Type{
	{Value: rawWorkflow{}, Where: "the top level"},
	{Value: rawExecution{}, Where: "execution"},
	{Value: rawTask{}, Where: "a task"},
	{Value: rawCheck{}, Where: "a check"},
	{Value: rawOutputs{}, Where: "outputs"},
	{Value: rawResult{}, Where: "outputs.result"},
	{Value: rawReview{}, Where: "review"},
}

// parseDoneIf reads a task's done_if: a mapping with command and an
// optional timeout, like one check without a name. A problem leaves the
// probe unset, so that Validate does not report the same field again.
func parseDoneIf(n *yaml.Node, label string) (*workflow.Check, []string) {
	if n.Kind != yaml.MappingNode {
		return nil, []string{fmt.Sprintf("%s: done_if is a mapping with command (and an optional timeout), not a plain value", label)}
	}
	var problems []string
	c := &workflow.Check{Timeout: workflow.DefaultCheckTimeout}
	command := false
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		// A node is not checked for repeated keys as a decoded struct is,
		// and the last value would silently win.
		if seen[k.Value] {
			problems = append(problems, fmt.Sprintf("%s: done_if: key %q is given more than once", label, k.Value))
			continue
		}
		seen[k.Value] = true
		switch k.Value {
		case "command":
			command = true
			if v.Kind != yaml.ScalarNode || v.Decode(&c.Command) != nil {
				problems = append(problems, fmt.Sprintf("%s: done_if: command must be a string", label))
			}
		case "timeout":
			var raw string
			if v.Kind != yaml.ScalarNode || v.Decode(&raw) != nil {
				problems = append(problems, fmt.Sprintf("%s: done_if: timeout must be a duration", label))
				continue
			}
			d, err := time.ParseDuration(raw)
			switch {
			case err != nil:
				problems = append(problems, fmt.Sprintf("%s: done_if: invalid timeout %q: %v", label, raw, err))
			case d <= 0 || d > workflow.MaxTimeout:
				problems = append(problems, fmt.Sprintf("%s: done_if: timeout must be positive and at most %s, got %s", label, workflow.MaxTimeout, d))
			default:
				c.Timeout = d
			}
		default:
			problems = append(problems, fmt.Sprintf("%s: done_if: unknown key %q (allowed: command, timeout)", label, k.Value))
		}
	}
	if !command || (len(problems) == 0 && strings.TrimSpace(c.Command) == "") {
		problems = append(problems, fmt.Sprintf("%s: done_if requires a non-empty command", label))
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return c, nil
}

// Parse reads a YAML workflow, rejects unknown fields, applies defaults and
// validates the result. Semantic problems are returned as *ValidationError.
func Parse(r io.Reader) (*workflow.Workflow, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read workflow: %w", err)
	}
	var raw rawWorkflow
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &workflow.ValidationError{Problems: []string{"workflow file is empty"}}
		}
		return nil, fmt.Errorf("parse workflow: %w", yamlerr.Explain(err, workflowTypes))
	}
	// A workflow file holds one document. Anything after a "---" would
	// otherwise be ignored without a word, even if it is malformed.
	// Empty documents (a trailing "---") are harmless and allowed.
	for {
		var extra yaml.Node
		err := dec.Decode(&extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || !emptyDocument(&extra) {
			return nil, &workflow.ValidationError{Problems: []string{"workflow file must contain a single YAML document (found content after \"---\")"}}
		}
	}

	var problems []string
	problems = append(problems, emptyLimits(data)...)
	w := &workflow.Workflow{Version: raw.Version, Name: raw.Name, MaxParallel: workflow.DefaultMaxParallel}
	rateLimitWait, ps := parseExecution(w, &raw.Execution)
	problems = append(problems, ps...)
	for i := range raw.Tasks {
		rt := &raw.Tasks[i]
		t, ps := parseTask(w, rt, workflow.TaskLabel(i, rt.ID), rateLimitWait)
		problems = append(problems, ps...)
		w.Tasks = append(w.Tasks, t)
	}
	problems = append(problems, workflow.Validate(w)...)
	if len(problems) > 0 {
		return nil, &workflow.ValidationError{Problems: problems}
	}
	return w, nil
}

// parseExecution applies the execution settings to w. It returns the
// default max_rate_limit_wait of the agent tasks.
func parseExecution(w *workflow.Workflow, ex *rawExecution) (time.Duration, []string) {
	var problems []string
	if ex.MaxParallel != nil {
		w.MaxParallel = *ex.MaxParallel
	}
	if n := &ex.Worktree; n.Kind != 0 {
		var b bool
		if n.Kind != yaml.ScalarNode || n.Decode(&b) != nil {
			problems = append(problems, "execution.worktree must be true or false")
		}
		w.Worktree = b
	}
	if n := &ex.Sandbox; n.Kind != 0 {
		var b bool
		if n.Kind != yaml.ScalarNode || n.Decode(&b) != nil {
			problems = append(problems, "execution.sandbox must be true or false")
		}
		w.Sandbox, w.SandboxChosen = b, true
	}
	w.SandboxWrite = ex.SandboxWrite
	w.SandboxDenyRead, w.SandboxAllowRead = ex.SandboxDenyRead, ex.SandboxAllowRead
	if v := ex.MaxSpendUSD; v != nil {
		if !workflow.ValidSpendLimit(*v) {
			problems = append(problems, "execution.max_spend_usd must be a positive amount in USD with at most 2 decimals")
		}
		w.MaxSpendUSD = *v
	}
	if n := &ex.MaxAgentRuns; n.Kind != 0 {
		var v int
		if n.Tag != "!!int" || n.Decode(&v) != nil || v < 1 || v > workflow.MaxAgentRunsLimit {
			problems = append(problems, fmt.Sprintf("execution.max_agent_runs must be a whole number between 1 and %d", workflow.MaxAgentRunsLimit))
		}
		w.MaxAgentRuns = v
	}
	prices, priceProblems := parseTokenPrices(&ex.TokenPrices)
	w.TokenPrices = prices
	problems = append(problems, priceProblems...)
	if n := &ex.LiveSpendStop; n.Kind != 0 {
		var b bool
		if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" || n.Decode(&b) != nil {
			problems = append(problems, "execution.live_spend_stop must be true or false")
		}
		w.LiveSpendStop = b
	}
	rateLimitWait := workflow.DefaultMaxRateLimitWait
	if v := ex.MaxRateLimitWait; v != nil {
		d, err := time.ParseDuration(*v)
		if err != nil || d < 0 || d > workflow.MaxRateLimitWait {
			problems = append(problems, fmt.Sprintf("execution.max_rate_limit_wait must be a duration from 0s to %s, got %q", workflow.RateLimitRange, *v))
		} else {
			rateLimitWait = d
		}
	}
	switch v := ex.AssumptionApproval; v {
	case "", workflow.AssumptionOff:
	case workflow.AssumptionTask:
		w.AssumptionApproval = workflow.AssumptionTask
	default:
		problems = append(problems, assumptionValueProblem("execution.assumption_approval", v))
	}
	if n := &ex.Notify; n.Kind != 0 {
		nt, ps := parseNotify(n)
		w.Notify = nt
		problems = append(problems, ps...)
	}
	if n := &ex.Setup; n.Kind != 0 {
		st, ps := parseSetup(n)
		w.Setup = st
		problems = append(problems, ps...)
	}
	return rateLimitWait, problems
}

// parseTask builds a task from its raw form, with defaults applied.
// rateLimitWait is the execution's max_rate_limit_wait; w carries the
// file's assumption_approval. Each field group is read by a function of
// its own, in this order: a group may use what an earlier one set (the
// review's timeout defaults to the task's, assumption_approval depends on
// the verdict), and the problems are reported in the order of the fields.
func parseTask(w *workflow.Workflow, rt *rawTask, label string, rateLimitWait time.Duration) (workflow.Task, []string) {
	t := workflow.Task{
		ID:          rt.ID,
		Executor:    rt.Executor,
		DependsOn:   append([]string{}, rt.DependsOn...),
		Config:      map[string]string{},
		Timeout:     workflow.DefaultTimeout,
		MaxAttempts: workflow.DefaultMaxAttempts,
		RetrySafe:   rt.RetrySafe,
		KillGrace:   workflow.DefaultKillGrace,

		MaxIterations: workflow.DefaultIterations,
	}
	var problems []string
	problems = append(problems, parseTaskConfig(&t, rt, label)...)
	problems = append(problems, parseAttempts(&t, rt, label)...)
	if rt.Env != nil {
		t.Env = append([]string{}, rt.Env...)
	}
	t.Verdict = rt.Verdict
	if t.Verdict == "" && t.Caps().Verdict {
		t.Verdict = workflow.VerdictRequired
	}
	problems = append(problems, parseChecks(&t, rt, label)...)
	problems = append(problems, parseGlobs(&t, rt, label)...)
	problems = append(problems, parseOutputs(&t, rt, label)...)
	problems = append(problems, parseInputs(&t, rt, label)...)
	problems = append(problems, parseTrigger(&t, rt, label)...)
	if rt.Review != nil {
		problems = append(problems, parseReview(&t, rt.Review, label)...)
	}
	t.Rollback = rt.Rollback
	t.Isolation = rt.Isolation
	if n := &rt.DoneIf; n.Kind != 0 {
		c, ps := parseDoneIf(n, label)
		t.DoneIf = c
		problems = append(problems, ps...)
	}
	problems = append(problems, parseLimits(&t, rt, label)...)
	problems = append(problems, parseRateLimitWait(&t, rt, label, rateLimitWait)...)
	problems = append(problems, parseAssumptionApproval(w, &t, rt, label)...)
	return t, problems
}

// parseTaskConfig fills t.Config from the executor settings: command,
// runner, prompt, model, effort, permission mode, follow-up prompt,
// allowed_tools and max_budget_usd.
func parseTaskConfig(t *workflow.Task, rt *rawTask, label string) []string {
	var problems []string
	for k, v := range map[string]string{
		workflow.ConfigCommand: rt.Command, workflow.ConfigRunner: rt.Runner, workflow.ConfigPromptFile: rt.Prompt,
		workflow.ConfigModel: rt.Model, workflow.ConfigEffort: rt.Effort, workflow.ConfigPermissionMode: rt.PermissionMode,
		workflow.ConfigFollowupPromptFile: rt.Followup,
	} {
		if v != "" {
			t.Config[k] = v
		}
	}
	if rt.AllowedTools != nil {
		tools := *rt.AllowedTools
		if len(tools) == 0 {
			problems = append(problems, fmt.Sprintf("%s: allowed_tools must list at least one tool", label))
		}
		for _, tool := range tools {
			if msg := checkToolRule(tool); msg != "" {
				problems = append(problems, fmt.Sprintf("%s: invalid entry %q in allowed_tools: %s", label, tool, msg))
			}
		}
		t.Config[workflow.ConfigAllowedTools] = strings.Join(tools, ",")
	}
	if rt.MaxBudgetUSD != nil {
		b := *rt.MaxBudgetUSD
		if !(b > 0) || math.IsInf(b, 0) {
			problems = append(problems, fmt.Sprintf("%s: max_budget_usd must be a positive number", label))
		}
		t.Config[workflow.ConfigMaxBudgetUSD] = strconv.FormatFloat(b, 'f', -1, 64)
	}
	return problems
}

// parseAttempts reads how often and how long a task runs: max_attempts,
// max_iterations, timeout and retry_delay.
func parseAttempts(t *workflow.Task, rt *rawTask, label string) []string {
	var problems []string
	if rt.MaxAttempts != nil {
		t.MaxAttempts = *rt.MaxAttempts
	}
	if rt.MaxIters != nil {
		t.MaxIterations = *rt.MaxIters
		if t.MaxIterations < 1 {
			// Zero is how a stored snapshot says "no loop"; in a file it
			// is a mistake.
			problems = append(problems, fmt.Sprintf("%s: max_iterations must be between 1 and %d, got %d", label, workflow.MaxIterations, t.MaxIterations))
		}
	}
	if rt.Timeout != nil {
		d, err := time.ParseDuration(*rt.Timeout)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: invalid timeout %q: %v", label, *rt.Timeout, err))
		} else {
			t.Timeout = d
		}
	}
	if rt.RetryDelay != nil {
		d, err := time.ParseDuration(*rt.RetryDelay)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: invalid retry_delay %q: %v", label, *rt.RetryDelay, err))
		} else {
			t.RetryDelay = d
		}
	}
	return problems
}

// parseChecks reads the task's checks, each with its timeout defaulted.
func parseChecks(t *workflow.Task, rt *rawTask, label string) []string {
	var problems []string
	for _, rc := range rt.Checks {
		c := workflow.Check{Name: rc.Name, Command: rc.Command, Timeout: workflow.DefaultCheckTimeout, LaneOnly: rc.LaneOnly}
		if rc.Timeout != nil {
			d, err := time.ParseDuration(*rc.Timeout)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: check %q: invalid timeout %q: %v", label, rc.Name, *rc.Timeout, err))
			} else {
				c.Timeout = d
			}
		}
		t.Checks = append(t.Checks, c)
	}
	return problems
}

// parseGlobs reads protected_files and writes, each a non-empty list when
// given.
func parseGlobs(t *workflow.Task, rt *rawTask, label string) []string {
	var problems []string
	if rt.ProtectedFiles != nil {
		if len(*rt.ProtectedFiles) == 0 {
			problems = append(problems, fmt.Sprintf("%s: protected_files must list at least one glob", label))
		}
		t.ProtectedFiles = append([]string{}, *rt.ProtectedFiles...)
	}
	if rt.Writes != nil {
		if len(*rt.Writes) == 0 {
			problems = append(problems, fmt.Sprintf("%s: writes must list at least one glob", label))
		}
		t.Writes = append([]string{}, *rt.Writes...)
	}
	return problems
}

// parseOutputs reads outputs: files, a result schema, or both.
func parseOutputs(t *workflow.Task, rt *rawTask, label string) []string {
	o := rt.Outputs
	if o == nil {
		return nil
	}
	var problems []string
	if len(o.Files) == 0 && o.Result == nil {
		problems = append(problems, fmt.Sprintf("%s: outputs declares nothing; list files or a result", label))
	}
	if o.Files != nil {
		if len(o.Files) == 0 {
			problems = append(problems, fmt.Sprintf("%s: outputs.files must list at least one file", label))
		}
		t.OutputFiles = map[string]string{}
		for k, v := range o.Files {
			t.OutputFiles[k] = v
		}
	}
	if o.Result != nil {
		problems = append(problems, parseResultSchema(t, &o.Result.Schema, label)...)
	}
	return problems
}

// parseInputs reads inputs, a non-empty map when given.
func parseInputs(t *workflow.Task, rt *rawTask, label string) []string {
	if rt.Inputs == nil {
		return nil
	}
	var problems []string
	if len(rt.Inputs) == 0 {
		problems = append(problems, fmt.Sprintf("%s: inputs must list at least one input", label))
	}
	t.Inputs = map[string]string{}
	for k, v := range rt.Inputs {
		t.Inputs[k] = v
	}
	return problems
}

// parseTrigger reads trigger_rule and always_run; a task that always runs
// defaults to the all_done trigger rule.
func parseTrigger(t *workflow.Task, rt *rawTask, label string) []string {
	var problems []string
	t.TriggerRule = rt.TriggerRule
	if n := &rt.AlwaysRun; n.Kind != 0 {
		var b bool
		if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" || n.Decode(&b) != nil {
			problems = append(problems, fmt.Sprintf("%s: always_run must be true or false", label))
		}
		t.AlwaysRun = b
	}
	if t.AlwaysRun && t.TriggerRule == "" {
		// A finalizer waits for its dependencies to settle. An explicit
		// all_success is kept, for Validate to reject.
		t.TriggerRule = workflow.TriggerAllDone
	}
	return problems
}

// parseLimits reads kill_grace and stall_timeout.
func parseLimits(t *workflow.Task, rt *rawTask, label string) []string {
	var problems []string
	if rt.KillGrace != nil {
		d, err := time.ParseDuration(*rt.KillGrace)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: invalid kill_grace %q: %v", label, *rt.KillGrace, err))
		} else {
			t.KillGrace = d
		}
	}
	if rt.StallTimeout != nil {
		d, err := time.ParseDuration(*rt.StallTimeout)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: invalid stall_timeout %q: %v", label, *rt.StallTimeout, err))
		case d <= 0:
			// Zero is how a snapshot says "off"; in a file it is a
			// mistake (leave the field out instead).
			problems = append(problems, fmt.Sprintf("%s: stall_timeout must be positive, got %s (leave it out to turn stall detection off)", label, d))
		default:
			t.StallTimeout = d
		}
	}
	return problems
}

// parseRateLimitWait reads max_rate_limit_wait, which only a metered task
// takes; such a task without one gets the execution's, rateLimitWait.
func parseRateLimitWait(t *workflow.Task, rt *rawTask, label string, rateLimitWait time.Duration) []string {
	switch {
	case rt.RateLimitWait != nil && !t.Caps().Metered:
		return []string{fmt.Sprintf("%s: max_rate_limit_wait applies to agent tasks only", label)}
	case rt.RateLimitWait != nil:
		d, err := time.ParseDuration(*rt.RateLimitWait)
		if err != nil || d < 0 || d > workflow.MaxRateLimitWait {
			return []string{fmt.Sprintf("%s: max_rate_limit_wait must be a duration from 0s to %s, got %q", label, workflow.RateLimitRange, *rt.RateLimitWait)}
		}
		t.MaxRateLimitWait = d
	case t.Caps().Metered:
		t.MaxRateLimitWait = rateLimitWait
	}
	return nil
}

// parseAssumptionApproval reads assumption_approval. It is called once the
// verdict is set: the file's default reaches only agent tasks that end
// with a verdict line, which is where assumptions are reported.
func parseAssumptionApproval(w *workflow.Workflow, t *workflow.Task, rt *rawTask, label string) []string {
	switch v := rt.AssumptionApproval; {
	case v == "":
		if t.Caps().Verdict && t.Verdict == workflow.VerdictRequired {
			t.AssumptionApproval = w.AssumptionApproval
		}
	case v == workflow.AssumptionOff:
	case v != workflow.AssumptionTask:
		return []string{assumptionValueProblem(label+": assumption_approval", v)}
	case !t.Caps().Verdict:
		return []string{fmt.Sprintf("%s: assumption_approval: %s applies to agent tasks only: assumptions are reported on an agent's verdict line", label, workflow.AssumptionTask)}
	case t.Verdict == workflow.VerdictNone:
		return []string{fmt.Sprintf("%s: assumption_approval: %s and verdict: %s exclude each other: assumptions are reported on the verdict line", label, workflow.AssumptionTask, workflow.VerdictNone)}
	default:
		t.AssumptionApproval = workflow.AssumptionTask
	}
	return nil
}

// parseReview fills t.Review from the raw review of a task. Its timeout
// defaults to the task's, which is set by the time it is called unless the
// task's own was invalid (then the default).
func parseReview(t *workflow.Task, rr *rawReview, label string) []string {
	var problems []string
	r := &workflow.Review{Config: map[string]string{}, Timeout: t.Timeout}
	for k, v := range map[string]string{
		workflow.ConfigRunner: rr.Runner, workflow.ConfigPromptFile: rr.Prompt, workflow.ConfigModel: rr.Model,
		workflow.ConfigEffort: rr.Effort, workflow.ConfigPermissionMode: rr.PermissionMode,
	} {
		if v != "" {
			r.Config[k] = v
		}
	}
	if rr.AllowedTools != nil {
		tools := *rr.AllowedTools
		if len(tools) == 0 {
			problems = append(problems, fmt.Sprintf("%s: review.allowed_tools must list at least one tool", label))
		}
		for _, tool := range tools {
			if msg := checkToolRule(tool); msg != "" {
				problems = append(problems, fmt.Sprintf("%s: invalid entry %q in review.allowed_tools: %s", label, tool, msg))
			}
		}
		r.Config[workflow.ConfigAllowedTools] = strings.Join(tools, ",")
	}
	if rr.MaxBudgetUSD != nil {
		b := *rr.MaxBudgetUSD
		if !(b > 0) || math.IsInf(b, 0) {
			problems = append(problems, fmt.Sprintf("%s: review.max_budget_usd must be a positive number", label))
		}
		r.Config[workflow.ConfigMaxBudgetUSD] = strconv.FormatFloat(b, 'f', -1, 64)
	}
	if rr.Timeout != nil {
		d, err := time.ParseDuration(*rr.Timeout)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: invalid review.timeout %q: %v", label, *rr.Timeout, err))
		} else {
			r.Timeout = d
		}
	}
	t.Review = r
	return problems
}

// assumptionValueProblem describes a value assumption_approval does not
// accept, at place ("execution.assumption_approval" or a task's label).
func assumptionValueProblem(place, v string) string {
	if v == workflow.AssumptionRun {
		return fmt.Sprintf("%s: %q is not available: approval at the end of a run is not built yet; %q and %q are accepted", place, workflow.AssumptionRun, workflow.AssumptionOff, workflow.AssumptionTask)
	}
	return fmt.Sprintf("%s must be %q or %q, got %q", place, workflow.AssumptionOff, workflow.AssumptionTask, v)
}

// emptyDocument reports whether n is a YAML document without content.
func emptyDocument(n *yaml.Node) bool {
	if n.Kind == 0 {
		return true
	}
	if n.Kind != yaml.DocumentNode {
		return false
	}
	for _, c := range n.Content {
		if !(c.Kind == yaml.ScalarNode && c.Tag == "!!null" && c.Value == "") {
			return false
		}
	}
	return true
}

// toolNamePattern is a tool name: letters, digits and _ . * - (MCP tools
// look like mcp__server__tool), not starting with "-".
var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.*-]*$`)

// checkToolRule validates one allowed_tools entry: a tool name, optionally
// followed by a rule in parentheses, e.g. "Bash(go test:*)". It returns
// why the entry is invalid, or "". Each entry must be exactly one tool: a
// space-separated or comma-separated list, a reserved word such as
// "default" (all tools) or a value that looks like a flag would widen or
// change what the agent may do.
func checkToolRule(tool string) string {
	name, rule, scoped := strings.Cut(tool, "(")
	switch {
	case strings.Contains(tool, ","):
		return "one tool per entry, without commas"
	case !toolNamePattern.MatchString(name):
		return "must be a tool name, optionally with a rule in parentheses, without spaces outside them"
	case strings.EqualFold(name, "default") || strings.EqualFold(name, "all"):
		return "reserved word, not a tool; list the tools explicitly"
	case scoped && (!strings.HasSuffix(rule, ")") || strings.TrimSpace(strings.TrimSuffix(rule, ")")) == ""):
		return "a rule must be non-empty and end with \")\""
	case scoped && strings.ContainsAny(strings.TrimSuffix(rule, ")"), "()"):
		// "Read(src/**) Bash(rm:*)" would pass as one Read rule, but the
		// agent reads two rules from it.
		return "one rule per entry: parentheses may not appear inside a rule"
	}
	return ""
}

// emptyLimits reports tasks whose env, allowed_tools, protected_files or
// writes key is present with no value ("env:" with every entry commented
// out). YAML reads that as absent, which means no limit at all: the whole
// environment, every tool, no protection.
func emptyLimits(data []byte) []string {
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 {
		return nil
	}
	tasks := mappingValue(doc.Content[0], "tasks")
	if tasks == nil || tasks.Kind != yaml.SequenceNode {
		return nil
	}
	var out []string
	for i, t := range tasks.Content {
		if t.Kind != yaml.MappingNode {
			continue
		}
		id := ""
		if n := mappingValue(t, "id"); n != nil {
			id = n.Value
		}
		for _, key := range []string{"env", "allowed_tools", "protected_files", "writes"} {
			if v := mappingValue(t, key); v != nil && v.Tag == "!!null" {
				out = append(out, fmt.Sprintf("%s: %s has no value, which would lift the limit; list the entries, use [] for none, or remove the key", workflow.TaskLabel(i, id), key))
			}
		}
	}
	return out
}

// mappingValue returns the value of key in mapping node m, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
