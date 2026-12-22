// Package runner describes coding-agent CLIs as data: how to build their
// argv, how to deliver the prompt and how to read their reply. Runner files
// are resolved by name from the project, the user's config directory and
// the definitions built into the binary.
//
// Runner files are trusted executable configuration, exactly like workflow
// files: a runner names a program that runs with gogol's privileges.
package runner

import (
	"time"

	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/yamlerr"
)

// Prompt delivery modes.
const (
	PromptArgv  = "argv"
	PromptStdin = "stdin"
	// PromptStdinJSON writes PromptMessage, with the prompt in the place
	// of its one "{prompt}" string, as one JSON line on stdin.
	PromptStdinJSON = "stdin_json"
)

// Response formats.
const (
	FormatText  = "text"
	FormatJSON  = "json"
	FormatJSONL = "jsonl"
)

// Capabilities a runner may declare under options, and the placeholder
// each one's argv fragment must reference.
const (
	CapModel          = "model"
	CapEffort         = "effort"
	CapResume         = "resume"
	CapPermissionMode = "permission_mode"
	CapTools          = "tools"
	CapBudget         = "budget"
)

var capPlaceholder = map[string]string{
	CapModel:          "{model}",
	CapEffort:         "{effort}",
	CapResume:         "{session}",
	CapPermissionMode: "{permission_mode}",
	CapTools:          "{tools}",
	CapBudget:         "{budget}",
}

// capExtra lists further placeholders a capability's fragment may use
// besides its own. {tool_names} is the tool list reduced to bare tool
// names ("Bash(go test:*)" becomes "Bash"), for CLIs that take the set of
// available tools and the permission rules as separate flags.
var capExtra = map[string][]string{
	CapTools: {toolNamesPlaceholder},
}

const toolNamesPlaceholder = "{tool_names}"

// Capabilities lists the known capabilities in display order.
var Capabilities = []string{CapModel, CapEffort, CapPermissionMode, CapTools, CapBudget, CapResume}

// Advisory capabilities only tune the agent: a runner that cannot express
// one gets a warning and the value is not passed. Every other capability a
// task requests limits what the agent may do or spend, so a runner that
// cannot express it is a validation error: the agent would otherwise run
// with more rights than the workflow asked for.
var advisory = map[string]bool{CapModel: true, CapEffort: true}

// Advisory reports whether capability c may be dropped with a warning.
func Advisory(c string) bool { return advisory[c] }

// requirable are the capabilities a runner may list under requires.
var requirable = map[string]bool{CapPermissionMode: true, CapTools: true, CapBudget: true}

// Runner argv is checked against three lists. They guard against the known
// ways a runner file could grant an agent more than its task states; they
// are not a guarantee (an agent CLI may add flags), so runner files other
// than the built-ins are also pointed out at validation (see Prepare).

// bypassTokens are fragments that disable an agent's permission checks or
// sandbox wherever they appear in an element.
var bypassTokens = []string{
	"dangerously-skip-permissions", // also --allow-dangerously-skip-permissions
	"bypassPermissions",
	"dangerously-bypass-approvals-and-sandbox",
	"dangerously-bypass-hook-trust", "dangerously-load-development-channels",
	"danger-full-access",
	"--yolo",
	"--full-auto",
}

// forbiddenFlags are options (see flagOf for how they are matched) that
// grant more than the task's own limits: extra settings or setting sources
// (their permission rules apply), more directories, MCP servers, plugins and
// agent definitions, a tool that answers permission prompts, arguments from
// the environment or a file, another session, a session that runs in the
// background or in the cloud (out of reach of timeouts and orphan
// detection), browser control, and Codex configuration overrides and
// profiles.
var forbiddenFlags = []string{
	"--settings", "--managed-settings", "--setting-sources",
	"--add-dir", "--mcp-config", "--permission-prompt-tool", "--permission-prompts",
	"--plugin-dir", "--plugin-url", "--agents", "--agent",
	"--inherit-permission-mode", "--args-from-env", "--session-args-file", "--initialize-fields",
	"--continue", "-c", "--fork-session", "--session-id", "--from-pr", "--teleport",
	"--remote-control", "--cloud", "--environment", "--bg", "--background", "--chrome",
	"--config", "--profile",
	// A session handed to another program or run detached (out of reach of
	// timeouts and orphan detection), IDE tools, another git worktree,
	// files fetched at startup, another account.
	"--desktop", "--tmux", "--worktree", "--ide", "--file", "--allow-account-switch",
}

// wrapperPrograms start another program given in their arguments: the
// checks below would see the wrapper, not the agent CLI and its flags.
// Interpreters (also wrappers) may only run a known agent CLI's script
// ("node .../codex.js"), never code given inline (node -e).
var wrapperPrograms = []string{
	"env", "sh", "bash", "zsh", "dash", "ksh", "fish", "csh", "tcsh", "busybox", "command", "exec",
	"npx", "pnpx", "bunx", "npm", "pnpm", "yarn", "uvx", "pipx", "uv",
	"sudo", "doas", "su", "nohup", "nice", "ionice", "timeout", "xargs", "stdbuf", "unbuffer", "script",
	"setsid", "caffeinate", "arch", "time", "flock", "chroot", "watch", "tmux", "screen", "ssh",
	"cmd", "powershell", "pwsh", "osascript",
}

var interpreters = []string{
	"node", "nodejs", "bun", "deno", "python", "python3", "perl", "ruby", "php", "lua", "tclsh", "java",
}

// limitingCaps are the capabilities whose flags limit the agent: their
// splices must not be taken as the value of an option before them.
var limitingCaps = []string{CapPermissionMode, CapTools, CapBudget}

// capabilityFlags set a limit the task states. They may appear only in the
// option of that capability, where the task's value fills them in, never
// as fixed arguments that would add to or override it.
var capabilityFlags = map[string]string{
	"--permission-mode": CapPermissionMode, "--sandbox": CapPermissionMode,
	"--ask-for-approval": CapPermissionMode,
	"--tools":            CapTools, "--allowedTools": CapTools, "--allowed-tools": CapTools,
	"--max-budget-usd": CapBudget,
	"--resume":         CapResume, "-r": CapResume,
}

// bypassModes are permission modes a runner may not offer or pass: they
// skip permission checks (auto decides on its own what to allow).
var bypassModes = []string{"auto", "bypassPermissions", "yolo", "danger-full-access"}

const promptPlaceholder = "{prompt}"

var (
	namePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	placeholderRe   = regexp.MustCompile(`\{[A-Za-z_@][A-Za-z0-9_]*\}`)
	splicePatternRe = regexp.MustCompile(`^\{@([A-Za-z0-9_]+)\}$`)
	// toolNamePattern is a bare tool name, as in a read-only declaration.
	toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// Spec is a validated runner definition. It is serialised to JSON into the
// workflow snapshot, so its JSON form must stay stable.
type Spec struct {
	Name        string   `yaml:"name" json:"name"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Command     []string `yaml:"command" json:"command"`
	PromptVia   string   `yaml:"prompt_via,omitempty" json:"prompt_via"`
	// PromptMessage is the JSON object written for prompt_via stdin_json:
	// exactly one of its string values is "{prompt}", replaced by the
	// prompt. Set when and only when prompt_via is stdin_json.
	PromptMessage Message             `yaml:"prompt_message,omitempty" json:"prompt_message,omitempty"`
	Output        Output              `yaml:"output" json:"output"`
	Options       map[string][]string `yaml:"options,omitempty" json:"options,omitempty"`
	// PermissionModes lists the values a task may give permission_mode.
	// Required when options.permission_mode is declared.
	PermissionModes []string `yaml:"permission_modes,omitempty" json:"permission_modes,omitempty"`
	// Requires lists capabilities every task using the runner must set.
	Requires []string `yaml:"requires,omitempty" json:"requires,omitempty"`
	// CustomProgram acknowledges that the program is not an agent CLI the
	// checks know (claude, codex), so its flags cannot be checked;
	// validate warns about every runner that sets it.
	CustomProgram bool `yaml:"custom_program,omitempty" json:"custom_program,omitempty"`
	// BroadPermissionModes are permission modes that approve actions beyond
	// the task's tool rules (e.g. any file edit). A task using one may only
	// list whole tools in allowed_tools, not scoped rules such as
	// "Edit(docs/**)", which the mode would not enforce.
	BroadPermissionModes []string `yaml:"broad_permission_modes,omitempty" json:"broad_permission_modes,omitempty"`
	// SandboxWrite lists paths the program writes to as part of normal
	// operation (its configuration and cache), absolute or starting with
	// "~/". A task of a run with a sandbox may write them, in
	// addition to its working directory.
	SandboxWrite []string `yaml:"sandbox_write,omitempty" json:"sandbox_write,omitempty"`
	// OwnSandbox says the program confines its own processes with an OS
	// sandbox in every permission mode it offers. A run's sandbox does not
	// wrap such a program, because the OS does not nest sandboxes (macOS
	// refuses a second one, so the program could not run its commands), and
	// relies on the program's own, which the task's permission_mode selects.
	OwnSandbox bool `yaml:"own_sandbox,omitempty" json:"own_sandbox,omitempty"`
	// ReadOnly declares the permission modes under which the program cannot
	// change files, and the tools that only read. A review may use
	// the runner only with them; a runner without it cannot review.
	ReadOnly *ReadOnly `yaml:"read_only,omitempty" json:"read_only,omitempty"`
	// Progress says what counts as progress of the program while it runs,
	// so that a task may set stall_timeout: ProgressOutput, any
	// byte on stdout or stderr. Empty means the runner offers no stall
	// detection (a program silent until it exits).
	Progress string `yaml:"progress,omitempty" json:"progress,omitempty"`
	// MinStallTimeout is the shortest stall_timeout a task may use with the
	// runner: the longest silence its program shows in normal work. It
	// requires Progress; zero means workflow.MinStallTimeout.
	MinStallTimeout Duration `yaml:"min_stall_timeout,omitempty" json:"min_stall_timeout,omitempty"`
}

// ProgressOutput is the one value of Spec.Progress: any byte the program
// writes to stdout or stderr is progress. Output is never parsed for it.
const ProgressOutput = "output"

// Duration is a time.Duration written as a duration string ("5m") in a
// runner file. Its JSON form, in snapshots, is nanoseconds, like a task's
// timeout.
type Duration time.Duration

// UnmarshalYAML reads a duration string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return fmt.Errorf("line %d: a duration such as \"5m\" is expected", n.Line)
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q: %v", n.Line, n.Value, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML writes the duration string.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// ReadOnly is a runner's read-only declaration.
type ReadOnly struct {
	// PermissionModes is a subset of the runner's permission_modes.
	PermissionModes []string `yaml:"permission_modes,omitempty" json:"permission_modes,omitempty"`
	// Tools are tool names (without rules) that only read.
	Tools []string `yaml:"tools,omitempty" json:"tools,omitempty"`
}

// Decode reads one runner definition, rejecting unknown fields, applies
// defaults and validates it.
func Decode(r io.Reader) (*Spec, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read runner: %w", err)
	}
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("runner file is empty")
		}
		return nil, fmt.Errorf("parse runner: %w", yamlerr.Explain(err, []yamlerr.Type{{Value: Spec{}, Where: "the runner"}, {Value: Output{}, Where: "output"}}))
	}
	// One document: a second one would be ignored, whatever it says.
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse runner: %w", err)
		}
		if len(n.Content) > 0 && !(n.Content[0].Kind == yaml.ScalarNode && n.Content[0].Tag == "!!null") {
			return nil, errors.New("parse runner: a runner file holds a single YAML document")
		}
	}
	if s.PromptVia == "" {
		s.PromptVia = PromptArgv
	}
	if problems := Validate(&s); len(problems) > 0 {
		return nil, fmt.Errorf("invalid runner %q: %s", s.Name, strings.Join(problems, "; "))
	}
	return &s, nil
}

// Supports reports whether the runner declares capability c.
func (s *Spec) Supports(c string) bool {
	_, ok := s.Options[c]
	return ok
}

// Program is the executable the runner starts.
func (s *Spec) Program() string {
	if len(s.Command) == 0 {
		return ""
	}
	return s.Command[0]
}

// Script is the script the runner's program runs when that program is an
// interpreter ("node /opt/codex/bin/codex.js"), "" otherwise.
func (s *Spec) Script() string {
	if len(s.Command) > 1 && contains(interpreters, programName(s.Command[0])) {
		return s.Command[1]
	}
	return ""
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
