package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// Task.Config keys Prepare adds to agent tasks. Together with the keys the
// workflow parser sets they are everything the agent executor reads, and
// they are captured in the run's workflow snapshot.
const (
	ConfigRunnerSource = "runner_source"
	ConfigRunnerSpec   = "runner_spec"
	ConfigPrompt       = "prompt"
	// ConfigFollowupPrompt is the text of the task's follow-up prompt, sent
	// with the failure feedback when an iteration continues a session.
	ConfigFollowupPrompt = "followup_prompt"
)

// MaxPromptBytes bounds a prompt file; prompts are stored in the snapshot.
const MaxPromptBytes = 1 << 20

// MaxArgvPromptBytes is the largest prompt passed as a command-line
// argument: Linux refuses to start a program with a single argument of 128
// KiB or more (MAX_ARG_STRLEN, counting the terminating NUL). Runners that
// read the prompt from stdin have only MaxPromptBytes.
const MaxArgvPromptBytes = 128<<10 - 1

// Prepare resolves the runner and reads the prompt file of every agent task
// in wf, storing both in the task's Config so that the run snapshot freezes
// them. workflowDir is the directory relative prompt paths are read from.
// problems are validation errors; warnings are capabilities a task requests
// that its runner cannot express and that will be ignored.
func Prepare(wf *workflow.Workflow, workflowDir string, reg *Registry) (warnings, problems []string) {
	warnings = append(warnings, priceTableWarnings(wf.TokenPrices)...)
	for i := range wf.Tasks {
		t := &wf.Tasks[i]
		if !t.Caps().Runner {
			continue
		}
		label := fmt.Sprintf("task %q", t.ID)
		if t.Review != nil && t.Review.Config != nil {
			w, p := prepareReview(t, workflowDir, reg)
			warnings, problems = append(warnings, w...), append(problems, p...)
			if res, err := reg.Resolve(t.Review.Config[workflow.ConfigRunner]); err == nil {
				warnings = append(warnings, priceWarnings(label+": review", res.Spec, t.Review.Config, wf.TokenPrices)...)
				warnings = append(warnings, liveSpendWarnings(label+": review", res.Spec, t.Review.Config, wf)...)
			}
		}
		res, err := reg.Resolve(t.Config[workflow.ConfigRunner])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", label, err))
		} else {
			w, p := resolveInto(label, res, t.Config)
			warnings, problems = append(warnings, w...), append(problems, p...)
			w, p = checkCapabilities(label, res.Spec, t.Config)
			warnings, problems = append(warnings, w...), append(problems, p...)
			problems = append(problems, checkStallTimeout(label, res.Spec, t.StallTimeout)...)
			warnings = append(warnings, priceWarnings(label, res.Spec, t.Config, wf.TokenPrices)...)
			warnings = append(warnings, liveSpendWarnings(label, res.Spec, t.Config, wf)...)
			warnings = append(warnings, profileEnvWarnings(label, res.Spec, t.Env)...)
		}
		if file, ok := t.Config[workflow.ConfigFollowupPromptFile]; ok {
			// The follow-up is sent with the feedback block appended, so an
			// argv runner must have room for both.
			if res.Spec != nil && !res.Spec.Supports(CapResume) {
				problems = append(problems, fmt.Sprintf("%s: runner %q cannot continue a session (no resume capability), which followup_prompt needs",
					label, res.Spec.Name))
			} else if text, err := readPrompt(workflowDir, file); err != nil {
				problems = append(problems, fmt.Sprintf("%s: followup_prompt %q: %v", label, file, err))
			} else if p := checkArgvPrompt(res.Spec, "followup_prompt", file, text, append([]reservation{{MaxFeedbackBytes, "failure feedback"}}, decisionsReserve(t)...)...); p != "" {
				problems = append(problems, label+": "+p)
			} else if p := checkCommandPrompt(res.Spec, "followup_prompt", file, text); p != "" {
				problems = append(problems, label+": "+p)
			} else {
				t.Config[ConfigFollowupPrompt] = text
			}
		}
		prompt, err := readPrompt(workflowDir, t.Config[workflow.ConfigPromptFile])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: prompt %q: %v", label, t.Config[workflow.ConfigPromptFile], err))
			continue
		}
		// A fresh session gets the inputs block and, after earlier
		// attempts, the earlier-attempts block after its prompt.
		var reserves []reservation
		if len(t.Inputs) > 0 {
			reserves = append(reserves, reservation{MaxInputsBytes, "inputs"})
		}
		reserves = append(reserves, reservation{MaxHistoryBytes, "earlier attempts"})
		reserves = append(reserves, decisionsReserve(t)...)
		if p := checkArgvPrompt(res.Spec, "prompt", t.Config[workflow.ConfigPromptFile], prompt, reserves...); p != "" {
			problems = append(problems, label+": "+p)
			continue
		}
		if p := checkCommandPrompt(res.Spec, "prompt", t.Config[workflow.ConfigPromptFile], prompt); p != "" {
			problems = append(problems, label+": "+p)
			continue
		}
		t.Config[ConfigPrompt] = prompt
	}
	return warnings, problems
}

// PricedModel returns the model an agent run's cost may be estimated for: the
// exact model the task or review sets, and only when its
// runner can pass it (options.model). Without one the run used a model gogol
// does not know.
func PricedModel(s *Spec, model string) (string, bool) {
	if s == nil || model == "" || !s.Supports(CapModel) {
		return "", false
	}
	return model, true
}

// profileEnvWarnings points out the variables of a task's env list that
// gogol removes from its program's environment all the same, or sets
// itself.
func profileEnvWarnings(label string, s *Spec, env []string) []string {
	p := s.Profile()
	if p == nil {
		return nil
	}
	var out []string
	for _, name := range env {
		if p.removedByName(name) {
			out = append(out, fmt.Sprintf("%s: env lists %s, which gogol removes from a %s process's environment (it selects %s's own sandbox, settings location, mode or permissions); the program will not get it", label, name, p.Name, p.Display))
		}
		if p.OwnHome != nil && name == "HOME" {
			out = append(out, fmt.Sprintf("%s: env lists HOME, which gogol sets to a home of its own for every %s attempt (per run, task and role); the program will not get another value", label, p.Name))
		}
		if contains(p.HomeEnv, name) {
			out = append(out, fmt.Sprintf("%s: env lists %s, which gogol sets to %s for a %s process, where its sandbox expects %s's settings and state; the program will not get another value", label, name, p.Home, p.Name, p.Display))
		}
	}
	return out
}

// priceWarnings explains, when execution.token_prices is set, why a task's
// or review's cost will not be estimated: its runner maps token usage but no
// cost, and it sets no model, a model its runner cannot pass, or one without
// a price.
func priceWarnings(label string, s *Spec, cfg map[string]string, prices map[string]workflow.TokenPrice) []string {
	if len(prices) == 0 || s == nil || s.Output.Usage == nil || s.Output.Cost != nil {
		return nil
	}
	model := cfg[workflow.ConfigModel]
	switch _, passed := PricedModel(s, model); {
	case model == "":
		return []string{fmt.Sprintf("%s: its cost cannot be estimated: it sets no model, so it runs runner %q's default model, which execution.token_prices cannot match; set model to a name listed there",
			label, s.Name)}
	case !passed:
		return []string{fmt.Sprintf("%s: its cost cannot be estimated: runner %q cannot pass model %q", label, s.Name, model)}
	}
	if _, ok := prices[model]; !ok {
		return []string{fmt.Sprintf("%s: its cost cannot be estimated: execution.token_prices has no entry for model %q (models are matched by exact name)", label, model)}
	}
	return nil
}

// liveSpendWarnings explains, when execution.live_spend_stop is set, why a
// running agent run of a task or review cannot be stopped for its spending:
// its runner declares no live usage, or no limit applies to it (no
// max_budget_usd and no execution.max_spend_usd).
func liveSpendWarnings(label string, s *Spec, cfg map[string]string, wf *workflow.Workflow) []string {
	if !wf.LiveSpendStop || s == nil {
		return nil
	}
	if s.Output.LiveUsage == nil {
		return []string{fmt.Sprintf("%s: a running attempt of it cannot be stopped for its spending: runner %q declares no output.live_usage (it reports no usage while it runs), so execution.live_spend_stop does not meter it",
			label, s.Name)}
	}
	if cap, err := strconv.ParseFloat(cfg[workflow.ConfigMaxBudgetUSD], 64); (err != nil || cap <= 0) && wf.MaxSpendUSD <= 0 {
		return []string{fmt.Sprintf("%s: a running attempt of it cannot be stopped for its spending: it has no limit to stop at (no max_budget_usd, and the workflow sets no execution.max_spend_usd)", label)}
	}
	return nil
}

// priceTableWarnings points out price entries whose cache-read price is
// above the input price, which usually means swapped columns. A cache-write
// price above the input price is normal (Anthropic charges 1.25 times the
// input price for a 5-minute cache write), so it is not warned about
// (Deviations). Prices are the operator's to state: never an error.
func priceTableWarnings(prices map[string]workflow.TokenPrice) []string {
	var out []string
	for _, model := range sortedKeys(prices) {
		p := prices[model]
		if p.CacheRead != nil && *p.CacheRead > p.Input {
			out = append(out, fmt.Sprintf("execution.token_prices[%q]: cache_read price %s is above the input price %s (USD per million tokens); check the columns are not swapped",
				model, workflow.TokenPriceUSD(*p.CacheRead), workflow.TokenPriceUSD(p.Input)))
		}
	}
	return out
}

// resolveInto stores a resolved runner in cfg (a task's or a review's
// Config) and returns the warnings about where it comes from.
func resolveInto(label string, res Resolved, cfg map[string]string) (warnings, problems []string) {
	spec, err := json.Marshal(res.Spec)
	if err != nil {
		problems = append(problems, fmt.Sprintf("%s: encode runner: %v", label, err))
	}
	cfg[ConfigRunnerSpec] = string(spec)
	cfg[ConfigRunnerSource] = res.Location
	switch {
	case res.Source == SourceProject:
		// A runner file next to the workflow can be written by an agent
		// that edits the project: point out where the definition the
		// task runs with comes from.
		what := "a project runner"
		if isBuiltin(res.Spec.Name) {
			what = "a project runner that replaces the built-in definition"
		}
		warnings = append(warnings, fmt.Sprintf("%s: runner %q is %s (%s), which an agent editing the project could change; check it grants no more than you expect",
			label, res.Spec.Name, what, res.Location))
	case res.Source != SourceBuiltin && isBuiltin(res.Spec.Name):
		warnings = append(warnings, fmt.Sprintf("%s: runner %q comes from %s and replaces the built-in definition; check it grants no more than you expect",
			label, res.Spec.Name, res.Location))
	}
	if res.Spec.CustomProgram {
		warnings = append(warnings, fmt.Sprintf("%s: runner %q runs %q, a program whose flags gogol does not know (custom_program); check it grants no more than the task states",
			label, res.Spec.Name, res.Spec.Program()))
	}
	return warnings, problems
}

// MaxReviewBytes bounds the block of facts gogol appends to a reviewer's
// prompt. It is reserved for runners that pass the prompt as an
// argument, which is more than an argument can hold: such a runner cannot
// review.
const MaxReviewBytes = 256 << 10

// prepareReview resolves the runner of a task's review, checks that it can
// express the review's limits and that they are read-only, and freezes its
// prompt. A review never continues a session, so its runner's
// resume capability is never used.
func prepareReview(t *workflow.Task, workflowDir string, reg *Registry) (warnings, problems []string) {
	r := t.Review
	label := fmt.Sprintf("task %q: review", t.ID)
	res, err := reg.Resolve(r.Config[workflow.ConfigRunner])
	if err != nil {
		return nil, []string{fmt.Sprintf("%s: %v", label, err)}
	}
	w, p := resolveInto(label, res, r.Config)
	warnings, problems = append(warnings, w...), append(problems, p...)
	w, p = checkCapabilities(label, res.Spec, r.Config)
	warnings, problems = append(warnings, w...), append(problems, p...)
	problems = append(problems, checkReadOnly(label, res.Spec, r.Config)...)
	file := r.Config[workflow.ConfigPromptFile]
	prompt, err := readPrompt(workflowDir, file)
	if err != nil {
		return warnings, append(problems, fmt.Sprintf("%s: prompt %q: %v", label, file, err))
	}
	if p := checkArgvPrompt(res.Spec, "review prompt", file, prompt, append([]reservation{{MaxReviewBytes, "review facts"}}, decisionsReserve(t)...)...); p != "" {
		return warnings, append(problems, label+": "+p)
	}
	if p := checkCommandPrompt(res.Spec, "review prompt", file, prompt); p != "" {
		return warnings, append(problems, label+": "+p)
	}
	r.Config[ConfigPrompt] = prompt
	return warnings, problems
}

// checkReadOnly reports a review whose runner declares no read-only use, or
// whose permission mode or tools are outside the declaration. These are
// errors, never warnings: a reviewer that can write could change what it
// judges.
func checkReadOnly(label string, s *Spec, cfg map[string]string) []string {
	ro := s.ReadOnly
	if ro == nil {
		return []string{fmt.Sprintf("%s: runner %q declares no read_only, so it cannot review (a reviewer must not be able to change what it judges)", label, s.Name)}
	}
	var p []string
	mode := cfg[workflow.ConfigPermissionMode]
	switch {
	case mode == "" && len(ro.PermissionModes) > 0:
		p = append(p, fmt.Sprintf("%s: permission_mode is required; runner %q is read-only only in %s",
			label, s.Name, strings.Join(ro.PermissionModes, ", ")))
	case mode != "" && !contains(ro.PermissionModes, mode):
		allowed := "none"
		if len(ro.PermissionModes) > 0 {
			allowed = strings.Join(ro.PermissionModes, ", ")
		}
		p = append(p, fmt.Sprintf("%s: permission_mode %q can change files; runner %q is read-only only in: %s",
			label, mode, s.Name, allowed))
	}
	tools := cfg[workflow.ConfigAllowedTools]
	if tools == "" && len(ro.Tools) > 0 {
		p = append(p, fmt.Sprintf("%s: allowed_tools is required; runner %q's read-only tools are %s",
			label, s.Name, strings.Join(ro.Tools, ", ")))
	}
	if tools != "" {
		for _, name := range strings.Split(toolNames(tools), ",") {
			if !contains(ro.Tools, name) {
				allowed := "none"
				if len(ro.Tools) > 0 {
					allowed = strings.Join(ro.Tools, ", ")
				}
				p = append(p, fmt.Sprintf("%s: tool %q in allowed_tools can change files or is not declared read-only by runner %q (read-only tools: %s)",
					label, name, s.Name, allowed))
			}
		}
	}
	return p
}

// MaxFeedbackBytes bounds the failure feedback gogol appends to a follow-up
// prompt (see the engine).
const MaxFeedbackBytes = 64 << 10

// Bounds of the inputs block gogol appends to the prompt of a task with
// inputs: one input's contents, and the whole block. The total is
// reserved for runners that pass the prompt as an argument.
const (
	MaxInputBytes  = 16 << 10
	MaxInputsBytes = 64 << 10
)

// MaxHistoryBytes bounds the earlier-attempts block gogol appends to a
// fresh agent session's prompt after earlier attempts of its task.
// It is reserved for every agent task on a runner that passes the prompt as
// an argument.
const MaxHistoryBytes = 16 << 10

// MaxDecisionsBytes bounds the block of operator decisions gogol appends to
// every later attempt of a task under assumption approval. The
// engine refuses decisions that would exceed it, so the block is never cut.
// It is reserved for such a task on a runner that passes the prompt as an
// argument: after its prompt, after its follow-up prompt, and (inside the
// review facts) for its reviewer.
const MaxDecisionsBytes = 32 << 10

// decisionsReserve is the reservation for the decisions of t, if any.
func decisionsReserve(t *workflow.Task) []reservation {
	if !t.UnderAssumptionApproval() {
		return nil
	}
	return []reservation{{MaxDecisionsBytes, "operator decisions"}}
}

// FeedbackSeparator goes between a follow-up prompt and its feedback, and
// before every other block gogol appends to a prompt.
const FeedbackSeparator = "\n\n"

// reservation is room kept after a prompt for a block gogol appends at run
// time, after a blank line: its largest size and what it holds.
type reservation struct {
	bytes int
	what  string
}

// checkArgvPrompt checks a prompt text against the limits of a runner that
// passes it as an argument, with the reserved blocks appended to it at run
// time (each after a blank line).
// field and file name it in the problem; "" means it fits.
func checkArgvPrompt(s *Spec, field, file, text string, reserves ...reservation) string {
	if s == nil || s.PromptVia != PromptArgv {
		return ""
	}
	total := len(text)
	what := fmt.Sprintf("%d bytes", len(text))
	for _, r := range reserves {
		total += len(FeedbackSeparator) + r.bytes
		what += fmt.Sprintf(" plus up to %d bytes of %s", r.bytes, r.what)
	}
	switch {
	case total > MaxArgvPromptBytes:
		return fmt.Sprintf("%s %q is %s; runner %q passes it as an argument, limited to %d bytes (use a runner with prompt_via: stdin)",
			field, file, what, s.Name, MaxArgvPromptBytes)
	case strings.ContainsRune(text, 0):
		return fmt.Sprintf("%s %q contains a NUL byte, which an argument cannot carry (use a runner with prompt_via: stdin)", field, file)
	case strings.HasPrefix(text, "-") && !dashDashBeforePrompt(s):
		return fmt.Sprintf("%s %q starts with \"-\" and runner %q passes it as an argument, where the agent would read it as an option; "+
			"start the prompt with other text, or put \"--\" before {prompt} in the runner's command", field, file, s.Name)
	}
	return ""
}

// dashDashBeforePrompt reports whether the runner's command ends option
// parsing ("--") right before {prompt}.
func dashDashBeforePrompt(s *Spec) bool {
	for i, el := range s.Command {
		if el == promptPlaceholder {
			return i > 0 && s.Command[i-1] == "--"
		}
	}
	return false
}

// CapabilityConfig maps each capability a task can request to the Config
// key holding its value. resume is not requested by tasks.
var CapabilityConfig = map[string]string{
	CapModel:          workflow.ConfigModel,
	CapEffort:         workflow.ConfigEffort,
	CapPermissionMode: workflow.ConfigPermissionMode,
	CapTools:          workflow.ConfigAllowedTools,
	CapBudget:         workflow.ConfigMaxBudgetUSD,
}

// taskField names the workflow field that requests a capability.
func taskField(c string) string {
	switch c {
	case CapTools:
		return "allowed_tools"
	case CapBudget:
		return "max_budget_usd"
	}
	return c
}

// checkCapabilities compares what a task requests with what its runner can
// express. An advisory capability the runner lacks is a warning; any other
// is a problem, as is a required capability the task does not set or a
// permission mode the runner does not allow.
func checkCapabilities(label string, s *Spec, cfg map[string]string) (warnings, problems []string) {
	for _, c := range Capabilities {
		key, ok := CapabilityConfig[c]
		if !ok || cfg[key] == "" || s.Supports(c) {
			continue
		}
		if Advisory(c) {
			warnings = append(warnings, fmt.Sprintf("%s: runner %q does not support %s; %s %q will be ignored",
				label, s.Name, c, c, cfg[key]))
		} else {
			problems = append(problems, fmt.Sprintf("%s: runner %q cannot express %s, so the agent would run without the limit the task asks for",
				label, s.Name, taskField(c)))
		}
	}
	for _, c := range s.Requires {
		if cfg[CapabilityConfig[c]] == "" {
			problems = append(problems, fmt.Sprintf("%s: runner %q requires %s to be set explicitly", label, s.Name, taskField(c)))
		}
	}
	if m := cfg[workflow.ConfigPermissionMode]; contains(s.BroadPermissionModes, m) {
		for _, tool := range strings.Split(cfg[workflow.ConfigAllowedTools], ",") {
			if strings.Contains(tool, "(") {
				problems = append(problems, fmt.Sprintf("%s: permission_mode %q approves actions beyond the rule %q in allowed_tools; use a mode that enforces rules (e.g. dontAsk) or list whole tools",
					label, m, tool))
				break
			}
		}
	}
	if m := cfg[workflow.ConfigPermissionMode]; m != "" && s.Supports(CapPermissionMode) && !contains(s.PermissionModes, m) {
		problems = append(problems, fmt.Sprintf("%s: runner %q does not allow permission_mode %q (allowed: %s)",
			label, s.Name, m, strings.Join(s.PermissionModes, ", ")))
	}
	return warnings, problems
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// readPrompt reads a prompt file given relative to the workflow's directory.
// The file must lie inside that directory, symlinks resolved: a workflow
// cannot pull an arbitrary file of the machine into the snapshot and the
// agent's input.
func readPrompt(dir, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("no prompt file")
	}
	if filepath.IsAbs(path) {
		return "", fmt.Errorf("must be relative to the workflow file's directory")
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(filepath.Join(base, path))
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(base, path); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("must be inside the workflow file's directory")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if st.Size() > MaxPromptBytes {
		return "", fmt.Errorf("larger than %d bytes", MaxPromptBytes)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	// The stored snapshot is JSON, which would replace invalid bytes: a
	// resume would send a different prompt than the first attempt.
	if !utf8.Valid(b) {
		return "", fmt.Errorf("not valid UTF-8 text")
	}
	return string(b), nil
}

// SpecFromConfig decodes the runner definition Prepare stored in a task's
// Config.
func SpecFromConfig(cfg map[string]string) (*Spec, error) {
	raw, ok := cfg[ConfigRunnerSpec]
	if !ok {
		return nil, fmt.Errorf("task has no resolved runner (%s missing)", ConfigRunnerSpec)
	}
	var s Spec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, fmt.Errorf("decode runner: %w", err)
	}
	if p := Validate(&s); len(p) > 0 {
		return nil, fmt.Errorf("invalid stored runner %q: %v", s.Name, p)
	}
	return &s, nil
}

// checkStallTimeout checks a task's stall_timeout against its runner: the
// runner must declare a progress signal, and the task may
// not go below the runner's min_stall_timeout.
func checkStallTimeout(label string, spec *Spec, d time.Duration) []string {
	if d == 0 || spec == nil {
		return nil
	}
	if spec.Progress == "" {
		return []string{fmt.Sprintf("%s: stall_timeout needs a runner that declares progress, but runner %q declares no progress signal (its program may be silent until it exits)", label, spec.Name)}
	}
	if m := time.Duration(spec.MinStallTimeout); d < m {
		return []string{fmt.Sprintf("%s: stall_timeout %s is below runner %q's min_stall_timeout of %s, the silence its program shows in normal work", label, d, spec.Name, m)}
	}
	return nil
}

// checkCommandPrompt reports a prompt file whose text the runner's program
// would read as one of its own commands (a leading "/" for agy), so that
// validate and run refuse it before any attempt.
func checkCommandPrompt(s *Spec, field, file, text string) string {
	if s == nil {
		return ""
	}
	if why := CommandPrompt(s, text); why != "" {
		return fmt.Sprintf("%s %q: %s", field, file, why)
	}
	return ""
}
