package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Profile is what gogol knows about one agent CLI: the flags a runner of
// it must, may and must not pass, the permission modes it may offer and
// the ones it may declare read-only, how its environment is pinned, which
// files in or above the checkout refuse an attempt, and which of its own
// files a sandboxed attempt may write or must not. Every runner whose
// program is Name, the built-in and a project's alike, is held to it. A
// new agent CLI is a new profile in profiles: the checks in command.go read
// what a profile states and name no program.
type Profile struct {
	// Name is the program's name, as programsOf gives it; Display is how
	// messages name the program. Aliases are other names of the same
	// program (a wrapper and the binary it runs).
	Name, Display string
	Aliases       []string

	// RefusedFlags grant the agent more than its task states. They are
	// refused only for this program, where other programs use them for
	// something else (Claude's -p is print mode, Codex's a profile); the
	// flags refused for every program are forbiddenFlags.
	RefusedFlags []string
	// RefusedWhy says, for a flag of this program that no runner may pass,
	// why; it replaces the general reason of RefusedFlags and
	// forbiddenFlags.
	RefusedWhy map[string]string
	// RequiredFlags must appear in the command, each as one of its
	// spellings: they keep settings, MCP servers and configuration the
	// task does not state from applying (the reason --settings and
	// --config are forbidden). With RequiredOnce each is passed once, in
	// command, as written: the program keeps the last of a repeated
	// option, so a later "--flag=false" would turn it off.
	RequiredFlags [][]string
	RequiredOnce  bool
	// RequiredWhy says, by a required flag's first spelling, why it is
	// required, where the general reason does not fit.
	RequiredWhy map[string]string
	// SwitchFlags never take the next element as their value when it is
	// an option, so a splice may follow them: options that take no value,
	// and optional-value options whose parser does not take a value that
	// starts with "-". ValueFlags take a value: only after one of them may
	// a bare word appear, as its value. "many" options take every bare word
	// up to the next option (commander's variadic "<tools...>").
	SwitchFlags []string
	ValueFlags  map[string]string
	// Allowlisted programs' runners may pass only SwitchFlags and
	// ValueFlags: a new or hidden option is a validation error, not a
	// silent grant. Other programs' options are checked against the
	// refused ones instead.
	Allowlisted bool
	// CapFlags must appear in the option of a capability, if the runner
	// declares it: the flag that actually sets the limit.
	CapFlags map[string][]string
	// CapabilityFlags are capability flags of this program only, besides
	// capabilityFlags: short options other programs use for something else
	// (-s is often "silent").
	CapabilityFlags map[string]string
	// BroadModes are permission modes that approve actions beyond the
	// task's tool rules: its runners must list them as broad.
	BroadModes []string
	// Subcommand, if set, is the one subcommand a runner runs, right after
	// the program ("codex exec"). Every other element is an option, the
	// value of an option, a placeholder or splice, or follows "--", except
	// SubcommandWords, which take a value as an option does ("codex exec
	// resume <session>"; their kind is in ValueFlags).
	Subcommand      string
	SubcommandWords []string
	// Check is what a runner of the program must do beyond what the other
	// fields state, nil for nothing more.
	Check func(*Spec) []string
	// SlashCommands: the program reads a prompt whose first non-blank
	// character is "/" as one of its own commands, so such an attempt is
	// refused before the start.
	SlashCommands bool

	// Modes are the permission modes a runner may offer; a program
	// without them leaves its modes to the runner, within bypassModes and
	// BroadModes. RefusedModes
	// says, for a mode the program has and no runner may offer, why
	// (matched without regard to case).
	Modes        []string
	RefusedModes map[string]string
	// NoModeReason says what the program does without the permission
	// option: why every runner must declare and require it.
	NoModeReason string
	// ReadOnlyModes are the modes a runner may declare read-only (recorded
	// refusing writes); EditModes are modes that change files, named as
	// such when declared read-only.
	ReadOnlyModes, EditModes []string

	// SandboxFlags select the program's own sandbox, which no runner of it
	// may pass: a run's sandbox wraps the program.
	SandboxFlags []string
	// OutputFlags set its output format, and Formats maps their values to
	// the output.format that reads them; only stream-json is accepted. A
	// program without them checks its output format in Check, if at all.
	OutputFlags []string
	Formats     map[string]string

	// RemovedEnv are taken out of the program's environment, inherited or
	// passed by the task's env. HomeEnv are then set to Home, whatever
	// they were.
	RemovedEnv []string
	// RemovedEnvPrefixes remove every variable whose name starts with one
	// of them.
	RemovedEnvPrefixes []string
	Home               string
	HomeEnv            []string

	// ConfigFiles, relative to the working directory and to every
	// directory above it, refuse an attempt while one exists. The search
	// stops at, and does not look into, the home directory, where
	// HomeStopFiles are the files whose presence stops the program's own
	// search there.
	ConfigFiles   []string
	HomeStopFiles []string
	// ConfigToGitRoot makes the root of a git repository the end of the
	// program's own search (false searches as Qwen does): ConfigFiles are
	// then looked for from the working directory up to and including the
	// nearest directory whose .git git itself would take for a repository,
	// wherever the home is; outside a repository, in the working directory
	// only.
	ConfigToGitRoot bool
	// ConfigReason says what a configuration file found there could do.
	ConfigReason string
	// SystemFiles, absolute paths, refuse an attempt while one exists:
	// settings an administrator installs for every user of the machine,
	// which gogol can neither check nor override. SystemFilesReason says
	// what one could do.
	SystemFiles       []string
	SystemFilesReason string

	// OwnHome, if set, gives the program a home of gogol's per run, task
	// and role, as HOME: what it holds and what is checked in it.
	OwnHome *HomeLayout
	// SetEnv are set in the program's environment after the removals,
	// "NAME=value".
	SetEnv []string

	// Systems, if set, are the operating systems (runtime.GOOS) the
	// program was recorded on; on any other an attempt is refused, for
	// SystemsReason.
	Systems       []string
	SystemsReason string
	// Versions, if set, are the versions the program was recorded with, as
	// VersionFlag prints them: an attempt is refused unless the binary that
	// will run reports one of them. The binary is the program itself when
	// it is native, the target of Wrapper when the program is that script;
	// gogol starts that binary directly.
	Versions    []string
	VersionFlag string
	Wrapper     *WrapperForm

	// Protected stay read-only in a sandboxed attempt even inside a
	// writable path; StateDirs are made before such an attempt, since the
	// sandbox can make only an existing path writable on Linux.
	Protected []string
	StateDirs []string
}

// Claude is Claude Code's profile, recorded with claude 2.1.341. A claude
// runner names no subcommand (mcp, plugin, remote-control, daemon, ...;
// some are hidden from --help).
var Claude = &Profile{
	Name:    "claude",
	Display: "Claude",
	// --worktree; a tool the task does not list.
	RefusedFlags: []string{"-w", "--brief"},
	// Print mode also makes it read a bare word as the prompt, never as a
	// subcommand.
	RequiredFlags: [][]string{{"-p", "--print"}, {"--restricted"}, {"--strict-mcp-config"}},
	// The options of claude 2.1.341 these checks know to grant nothing
	// beyond the task (its --help), and the only ones a claude runner may
	// pass. Any other, hidden or new ones included (--plugin-dir-no-mcp,
	// --input-format, which lets the prompt change settings,
	// --system-prompt-file, which reads any file), is refused, in every
	// form: separate, joined ("--flag=value") or bundled.
	SwitchFlags: []string{"-p", "--print", "--restricted", "--strict-mcp-config", "--verbose", "--bare",
		"--no-session-persistence", "--include-partial-messages", "--include-hook-events",
		"--forward-subagent-text", "--replay-user-messages", "--exclude-dynamic-system-prompt-sections",
		"--disable-slash-commands", "--safe-mode", "--ax-screen-reader", "--no-chrome",
		"-d", "--debug", "--prompt-suggestions"},
	ValueFlags: map[string]string{
		"--append-system-prompt": "one", "--autocompact": "one", "--effort": "one",
		"--fallback-model": "one", "--json-schema": "one", "--max-budget-usd": "one",
		"--model": "one", "-n": "one", "--name": "one", "--output-format": "one", "--permission-mode": "one",
		"--system-prompt": "one", "--system-prompt-snapshot": "one",
		// Optional values: a bare word after them is their value.
		"-d": "one", "--debug": "one", "--prompt-suggestions": "one", "-r": "one", "--resume": "one",
		"--allowedTools": "many", "--allowed-tools": "many", "--betas": "many",
		"--disallowedTools": "many", "--disallowed-tools": "many", "--tools": "many",
	},
	Allowlisted: true,
	CapFlags:    map[string][]string{CapTools: {"--tools"}},
	BroadModes:  []string{"acceptEdits"},
	Check:       checkClaude,
}

// checkClaude applies what a claude runner must do beyond its flags: its
// output format agrees with output.format, and a runner that declares
// progress streams its output.
func checkClaude(s *Spec) []string {
	out := checkClaudeOutputFormat(s)
	if s.Progress != "" && !claudeStreams(s) {
		// json and text print nothing until the program exits: every
		// task would stall.
		out = append(out, "progress: a claude runner writes output while it works only with --output-format stream-json; without it the program is silent until it exits, so declare no progress or pass --output-format stream-json")
	}
	return out
}

// claudeFormats maps claude's --output-format values to the output.format
// that reads them.
var claudeFormats = map[string]string{"json": FormatJSON, "stream-json": FormatJSONL, "text": FormatText}

// checkClaudeOutputFormat requires a claude runner's --output-format to be
// fixed in its command and to agree with output.format: a
// mismatch would make every attempt's reply unusable. stream-json needs
// --verbose, without which claude's print mode refuses to start.
func checkClaudeOutputFormat(s *Spec) []string {
	var out []string
	for _, name := range sortedKeys(s.Options) {
		for _, el := range s.Options[name] {
			if f, _, _ := flagOf(el); f == "--output-format" {
				out = append(out, fmt.Sprintf("options.%s: %q sets claude's --output-format, which belongs in command with a fixed value", name, el))
			}
		}
	}
	value, found := "", 0
	for i, el := range s.Command {
		f, v, attached := flagOf(el)
		if f != "--output-format" {
			continue
		}
		found++
		if !attached {
			v = ""
			if i+1 < len(s.Command) {
				v = s.Command[i+1]
			}
		}
		value = v
	}
	switch {
	case found > 1:
		return append(out, "command: --output-format is passed more than once; pass it once")
	case found == 0:
		if s.Output.Format != FormatText {
			out = append(out, fmt.Sprintf("command: a claude runner without --output-format prints text, but output.format is %s; pass --output-format %s", s.Output.Format, claudeValue(s.Output.Format)))
		}
		return out
	case value == "" || placeholderRe.MatchString(value) || strings.Contains(value, "{"):
		return append(out, fmt.Sprintf("command: --output-format must be followed by a fixed value (json, stream-json or text), not %q", value))
	}
	want, known := claudeFormats[value]
	switch {
	case !known:
		out = append(out, fmt.Sprintf("command: --output-format %q is not a claude output format (json, stream-json or text)", value))
	case want != s.Output.Format:
		out = append(out, fmt.Sprintf("command: --output-format %s does not agree with output.format %s; --output-format %s is read with output.format %s", value, s.Output.Format, value, want))
	}
	if value == "stream-json" && !slices.Contains(s.Command, "--verbose") {
		out = append(out, "command: --output-format stream-json needs --verbose, without which claude's print mode refuses to start")
	}
	return out
}

// claudeValue is the --output-format value read with output format f.
func claudeValue(f string) string {
	for v, of := range claudeFormats {
		if of == f {
			return v
		}
	}
	return f
}

// claudeStreams reports whether a claude runner's command passes
// --output-format stream-json, the only claude output written while the
// program works.
func claudeStreams(s *Spec) bool {
	for i, el := range s.Command {
		f, v, attached := flagOf(el)
		if f != "--output-format" {
			continue
		}
		if !attached && i+1 < len(s.Command) {
			v = s.Command[i+1]
		}
		return v == "stream-json"
	}
	return false
}

// Codex is the Codex CLI's profile, recorded with codex 0.175.0. A codex
// runner runs "codex exec"; its options are checked against the refused
// ones.
var Codex = &Profile{
	Name:    "codex",
	Display: "Codex",
	// Its profile, working root (the whole filesystem becomes writable
	// with -C /), feature switches, web search and attached images.
	RefusedFlags: []string{"-p", "-C", "--cd", "--enable", "--disable", "--last", "--all",
		"--search", "-i", "--image", // web search, files attached from anywhere
		// A model that decides approvals, a remote app server (out of reach
		// of timeouts and orphan detection), trusted hooks, another model
		// provider, other sources of a thread or of access.
		"--approve-for-me", "--not-so-yolo", "--remote", "--trust", "--oss", "--local-provider",
		"--thread-source", "--cyber-access-program"},
	RequiredFlags: [][]string{{"--ignore-user-config"}},
	SwitchFlags:   []string{"--json", "--ignore-user-config", "--skip-git-repo-check"},
	// codex exec's documented options.
	ValueFlags: map[string]string{
		"-m": "one", "--model": "one", "-s": "one", "--sandbox": "one", "--local-provider": "one",
		"--output-schema": "one", "--color": "one", "-o": "one", "--output-last-message": "one",
		"-c": "one", "--config": "one", "-i": "many", "--image": "many", "-p": "one", "--profile": "one",
		"-C": "one", "--cd": "one", "--add-dir": "one", "--enable": "one", "--disable": "one",
		"resume": "one", // codex exec resume <session>
	},
	CapFlags:        map[string][]string{CapPermissionMode: {"--sandbox", "-s"}},
	CapabilityFlags: map[string]string{"-s": CapPermissionMode, "-a": CapPermissionMode},
	Subcommand:      "exec",
	SubcommandWords: []string{"resume"},
}

// Qwen is Qwen Code's profile, recorded with qwen 0.30.6
// (testdata/README.md).
var Qwen = &Profile{
	Name:    "qwen",
	Display: "Qwen",
	// Approve everything, its own sandbox (see SandboxFlags), an
	// interactive session, extensions, tools approved without
	// confirmation, more directories, streamed input and the ACP server,
	// another endpoint, key or auth type. Short ones are listed so that a
	// bundle ("-dy") is caught too.
	RefusedFlags: []string{"-y", "-s", "-i", "-e", "-l", "-p", "--prompt", "--prompt-interactive",
		"--sandbox", "--sandbox-image", "--include-directories", "--input-format", "--input-file",
		"--acp", "--channel", "--extensions", "--allowed-tools", "--allowedTools", "--tools",
		"--core-tools", "--allowed-mcp-server-names",
		"--openai-api-key", "--openai-base-url", "--auth-type", "--proxy", "--insecure"},
	// --safe-mode keeps settings' permission rules and approval mode, MCP
	// servers, hooks, extensions and skills from applying (recorded with
	// 0.30.6; see testdata/README.md). Its output format is checked apart
	// (OutputFlags). Qwen's parser keeps the last of a repeated option.
	RequiredFlags: [][]string{{"--safe-mode"}},
	RequiredOnce:  true,
	// qwen 0.30.6's --help: the only options a qwen runner may pass.
	SwitchFlags: []string{"--safe-mode", "--include-partial-messages", "-d", "--debug"},
	ValueFlags: map[string]string{
		"-o": "one", "--output-format": "one", "--approval-mode": "one",
		"-m": "one", "--model": "one", "-r": "one", "--resume": "one",
		// Takes tools away and grants none. A runner needs it for a
		// model that mistakes Qwen's tool_call tool for its own
		// tool-call syntax (recorded with qwen2.5; testdata/README.md).
		"--exclude-tools": "many",
	},
	Allowlisted:     true,
	CapFlags:        map[string][]string{CapPermissionMode: {"--approval-mode"}},
	CapabilityFlags: map[string]string{"--approval-mode": CapPermissionMode},
	// Qwen also has auto, in which a model approves actions, and yolo,
	// which approves all.
	Modes: []string{"default", "auto-edit", "plan"},
	RefusedModes: map[string]string{
		"auto": "lets a model approve actions",
		"yolo": "approves everything",
	},
	NoModeReason: "Qwen would otherwise start in a mode the task did not state (its auto mode, in which a model approves actions, unless safe mode is on)",
	// Recorded refusing a write and a command in plan. In default the
	// tools that write are also turned off, but no recording shows a
	// well-formed write refused there, so it is not listed.
	ReadOnlyModes: []string{"plan"},
	EditModes:     []string{"auto-edit"},
	SandboxFlags:  []string{"-s", "--sandbox", "--sandbox-image"},
	OutputFlags:   []string{"-o", "--output-format"},
	Formats:       map[string]string{"json": FormatJSON, "stream-json": FormatJSONL, "text": FormatText},
	// They select Qwen's own sandbox (which a run's sandbox must not be
	// nested in, and which is not what the run's evidence assumes),
	// another settings file, or its safe and bare modes.
	RemovedEnv: []string{
		"QWEN_SANDBOX", "QWEN_SANDBOX_IMAGE", "QWEN_SANDBOX_NET", "QWEN_SANDBOX_PROXY_COMMAND",
		"QWEN_CODE_CUSTOM_SANDBOX_IMAGE", "SANDBOX", "SANDBOX_ENV", "SANDBOX_FLAGS", "SANDBOX_MOUNTS",
		"SANDBOX_PORTS", "SANDBOX_SET_UID_GID", "SEATBELT_PROFILE",
		"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
		"QWEN_CODE_SAFE_MODE", "QWEN_CODE_SIMPLE",
	},
	// Unset, Qwen reads these from the user's dotenv files (~/.qwen/.env,
	// ~/.env), and its sessions and usage then go to a directory the
	// sandbox does not open and gogol does not protect; set, the files
	// cannot change them, and QWEN_RUNTIME_DIR also outranks the
	// runtimeOutputDir setting.
	Home:    "~/.qwen",
	HomeEnv: []string{"QWEN_HOME", "QWEN_RUNTIME_DIR"},
	// They can name another model endpoint or supply credentials to Qwen
	// even in safe mode. Qwen looks for the two dotenv files upwards until
	// it finds one or reaches the home directory or the root of the file
	// system, not only to the top of the checkout (its findEnvFiles). An
	// agent can write the ones in its checkout. QWEN.md context files are
	// not among them.
	ConfigFiles:   []string{".qwen/settings.json", ".qwen/.env", ".env"},
	HomeStopFiles: []string{".qwen/.env", ".env"},
	ConfigReason:  "it can name another model endpoint or credentials (settings and credentials for Qwen come from the operator's environment and user settings only)",
	// Every later attempt, and the operator's own sessions, load them;
	// ~/.env is read after ~/.qwen/.env.
	Protected: []string{"~/.qwen/settings.json", "~/.qwen/.env", "~/.env"},
	// Without the first a session is not saved and cannot be resumed
	// (recorded under bubblewrap).
	StateDirs: []string{"~/.qwen/projects", "~/.qwen/usage", "~/.qwen/tmp"},
}

// Agy is Antigravity CLI's profile, recorded with agy 1.6.1 on macOS. The
// agy command is a wrapper script that runs the antigravity binary; a
// runner may name either. Every guarantee here comes from recordings, as
// the program is closed source.
var Agy = &Profile{
	Name:    "agy",
	Display: "agy",
	Aliases: []string{"antigravity"},
	// Refused for a reason of their own (RefusedWhy); listed so that a
	// bundle is caught too.
	RefusedFlags: []string{"-c", "-i"},
	RefusedWhy: map[string]string{
		"--disable-slash-commands":       "with slash commands off agy ignores --mode and runs in its auto mode, so it would switch the permission mode off",
		"--print-timeout":                "a timed-out turn reports status SUCCESS with an empty reply and exit 0, so it would read as a success; gogol's timeout applies",
		"--settings":                     "gogol passes the settings itself",
		"--dangerously-skip-permissions": "it approves every action",
		"--add-dir":                      "it opens another directory to the agent",
		"--remote-agent":                 "it runs the agent elsewhere, out of reach of gogol's timeouts and sandbox",
		"--remote-control":               "it lets the session be driven from elsewhere",
		"--hub":                          "it starts agy's web hub",
		"--hub-port":                     "it starts agy's web hub",
		"--server":                       "it uses agy's shared server, whose state other sessions share",
		"--agent":                        "it selects an agent definition the task does not state",
		"--project":                      "it selects a project the task does not state",
		"--new-project":                  "it creates a project the task does not state",
		"--continue":                     "it resumes the most recent conversation, not the task's",
		"-c":                             "it resumes the most recent conversation, not the task's",
		"-i":                             "it starts an interactive session",
		"--prompt-interactive":           "it starts an interactive session",
		"--log-file":                     "it writes a file wherever it names",
	},
	// No shared server, the prompt as one JSON message per turn on
	// standard input, print mode with an empty prompt; each passed once,
	// as the program keeps the last of a repeated option. The output
	// format is checked apart (OutputFlags).
	RequiredFlags: [][]string{{"--no-server"}, {"--input-format"}, {"-p", "--print"}},
	RequiredOnce:  true,
	RequiredWhy: map[string]string{
		"--no-server":    "so that the run uses no shared server whatever the version's default",
		"--input-format": "followed by stream-json, the only input from which agy reads the prompt off its arguments",
		"-p":             "followed by an empty value: print mode, the prompt coming on standard input",
	},
	SwitchFlags: []string{"--no-server"},
	ValueFlags: map[string]string{
		"--output-format": "one", "--input-format": "one", "-p": "one", "--print": "one",
		"--mode": "one", "--model": "one", "--effort": "one",
		"--conversation": "one", "--resume": "one", "-r": "one", "--json-schema": "one",
		// Refused (RefusedWhy), listed for the value they take.
		"--print-timeout": "one", "--settings": "one", "--add-dir": "one", "--hub-port": "one",
		"--agent": "one", "--project": "one", "--log-file": "one", "-i": "one", "--prompt-interactive": "one",
	},
	Allowlisted:     true,
	CapFlags:        map[string][]string{CapPermissionMode: {"--mode"}},
	CapabilityFlags: map[string]string{"--mode": CapPermissionMode, "--conversation": CapResume},
	Check:           checkAgy,
	SlashCommands:   true,
	Modes:           []string{"plan", "accept-edits"},
	RefusedModes: map[string]string{
		"auto": "runs commands no one approved",
	},
	NoModeReason: "the task must state the mode, since without --mode agy runs in its auto mode, which runs commands no one approved",
	// plan was recorded refusing writes and every command; accept-edits
	// writes files.
	ReadOnlyModes: []string{"plan"},
	EditModes:     []string{"accept-edits"},
	// Recorded closing the network but leaving writes outside the working
	// directory open.
	SandboxFlags: []string{"--sandbox"},
	OutputFlags:  []string{"--output-format"},
	Formats:      map[string]string{"stream-json": FormatJSONL},
	// They move its language server, grant permissions, set gateways,
	// certificates and credentials.
	// JETSKI_ is agy's internal name: such variables move its data
	// directory, its service endpoint and proxy, force admin controls or
	// privileged plugins.
	RemovedEnvPrefixes: []string{"AGY_", "ANTIGRAVITY_", "JETSKI_"},
	// Both run their commands in plan mode too, from the repository root
	// when the agent works in a subdirectory, and so does a plugin under
	// plugins/: its own hooks.json (SessionStart, PreInvocation: before
	// any tool) and mcp_config.json, recorded. plugins.json can name
	// plugins elsewhere; one naming a directory outside the repository
	// was not loaded, and it is refused all the same. agy's own
	// documentation names .agent/, _agents/ and _agent/ as other names of
	// the customization directory; they are not recorded, and are refused
	// the same.
	ConfigFiles: agyConfigFiles(),
	// Recorded: the search reaches the repository root and stops there;
	// outside a repository it does not look above the working directory.
	ConfigToGitRoot: true,
	ConfigReason:    "it runs the commands its hooks and MCP servers name, in every permission mode",
	// agy 1.6.1 reads its administrator's settings from here on macOS
	// (/etc/antigravity/ on Linux, which gogol does not support for agy).
	SystemFiles:       []string{"/Library/Application Support/Antigravity/admin_settings.json"},
	SystemFilesReason: "it can lock agy's permission preset, route its traffic through a gateway or proxy, and set its MCP servers and plugins, which gogol cannot check",
	// agy keeps its settings, hooks, MCP servers, conversations and plans
	// under $HOME/.gemini, and no variable moves them. On macOS it finds
	// its sign-in, kept in the login keychain, only under
	// $HOME/Library/Keychains, and with the marker beside its state.
	OwnHome: &HomeLayout{
		Links:       []string{"Library/Keychains"},
		LinkSystems: []string{"darwin"},
		Markers:     []string{".gemini/antigravity-unified-session"},
		Settings:    ".gemini/antigravity-cli/settings.json",
		// The preset under which the permission modes are enforced
		// (always-proceed makes plan advisory), and no permission rules.
		SettingsJSON: `{"permissions":{},"toolPermission":"request-review"}`,
		SettingsFlag: "--settings",
		Dirs:         []string{"Library", ".gemini", ".gemini/antigravity-cli", ".gemini/config"},
		// What agy 1.6.1 was recorded writing in its home, under gogol's
		// sandbox and outside it: its configuration, project list,
		// conversations, plans, caches, logs, bundled skills, updater and
		// daemon state, installation id, client state and media store.
		Files: []string{".gemini/config/config.json", ".gemini/config/.migrated", ".gemini/antigravity-cli/conversation_summaries.db",
			".gemini/antigravity-cli/conversation_summaries.db-journal", ".gemini/antigravity-cli/conversation_summaries.db-wal",
			".gemini/antigravity-cli/conversation_summaries.db-shm", ".gemini/antigravity-cli/cli.log",
			".gemini/antigravity-cli/installation_id", ".gemini/antigravity-cli/jetski_state.pbtxt"},
		Trees: []string{".gemini/config/projects", ".gemini/antigravity-cli/log", ".gemini/antigravity-cli/crashes",
			".gemini/antigravity-cli/conversations", ".gemini/antigravity-cli/brain", ".gemini/antigravity-cli/presence",
			".gemini/antigravity-cli/cache", ".gemini/antigravity-cli/implicit", ".gemini/antigravity-cli/builtin",
			".gemini/antigravity-cli/updater", ".gemini/antigravity-cli/daemon", ".gemini/antigravity-cli/plugin_cli_shims",
			".gemini/antigravity-cli/media_cas"},
		RefusedNames: []string{"hooks.json", "mcp_config.json"},
		// agy 1.6.1 writes this one itself on its first run, empty: no MCP
		// server. Its next attempt must not be refused for it; with
		// anything in it, it is refused like any other mcp_config.json.
		EmptyFiles: []string{".gemini/config/mcp_config.json"},
		// Recorded under gogol: agy points cli.log at its newest log,
		// log/cli-<time>.log.
		FileLinks: map[string]string{".gemini/antigravity-cli/cli.log": ".gemini/antigravity-cli/log"},
		// Recorded under gogol's sandbox (agy 1.6.1): without them it
		// cannot keep a conversation, a plan or its logs. Writes to
		// plugin_cli_shims and to a fallback token file were refused
		// without harm, and stay refused.
		SandboxWrite: []string{".gemini/antigravity-cli/installation_id", ".gemini/config/projects", ".gemini/antigravity-cli/log", ".gemini/antigravity-cli/crashes",
			".gemini/antigravity-cli/conversations", ".gemini/antigravity-cli/brain", ".gemini/antigravity-cli/presence",
			".gemini/antigravity-cli/cache", ".gemini/antigravity-cli/implicit",
			".gemini/antigravity-cli/conversation_summaries.db", ".gemini/antigravity-cli/conversation_summaries.db-journal",
			".gemini/antigravity-cli/conversation_summaries.db-wal", ".gemini/antigravity-cli/conversation_summaries.db-shm"},
		// Every shell command agy runs opens a pseudo-terminal ("failed to
		// create PTY" without it).
		Devices: []string{"/dev/ptmx"},
	},
	// What the recorded wrapper sets; gogol starts the binary itself.
	SetEnv:        []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true"},
	Systems:       []string{"darwin"},
	SystemsReason: "no recording shows where agy keeps its sign-in on this system",
	// The guarantees above come from experiments on this release of a
	// closed binary; another one may change any of them.
	Versions:    []string{"1.6.1"},
	VersionFlag: "--version",
	// The Homebrew cask's command wrapper (antigravity-cli 1.6.1).
	Wrapper: &WrapperForm{Interpreter: "#!/bin/bash", Env: "AGY_CLI_DISABLE_AUTO_UPDATE", Target: "antigravity"},
}

// WrapperForm is the one form of script accepted in front of a program's
// binary: Interpreter as its first line, then one line running, with exec
// and "$@", an absolute path to a file named Target, optionally after
// setting Env to true.
type WrapperForm struct {
	Interpreter string
	Env         string
	Target      string
}

// HomeLayout is a home gogol makes for a program, relative to the home:
// what gogol puts there before every attempt, and what the program may
// leave there. Anything else refuses the next attempt.
type HomeLayout struct {
	// Links are symbolic links to the operator's home, by the path they
	// have in both, made on the systems in LinkSystems only.
	Links       []string
	LinkSystems []string
	// Markers are empty files the program looks for.
	Markers []string
	// Settings is the settings file gogol writes, with SettingsJSON, which
	// it also passes with SettingsFlag.
	Settings     string
	SettingsJSON string
	SettingsFlag string
	// Dirs are the directories on the way to those paths; Files and Trees
	// are what the program writes: files, and directories with anything in
	// them but a symbolic link.
	Dirs, Files, Trees []string
	// RefusedNames refuse an attempt wherever they are in the home: they
	// make the program run commands. EmptyFiles are paths the program
	// writes itself, empty, that are allowed while they stay empty, even
	// under a refused name.
	RefusedNames []string
	EmptyFiles   []string
	// FileLinks are Files the program may also make a symbolic link, each
	// to a path in the Tree it maps to: a relative target, no "..", that
	// stays inside that tree. Any other link there is refused.
	FileLinks map[string]string
	// SandboxWrite are the paths a sandboxed attempt may write in its own
	// home: the ones it was recorded needing under the sandbox. gogol
	// grants them itself; the rest of the home stays read-only, as the
	// state directory it lies in. Those that are Trees are made before the
	// attempt.
	SandboxWrite []string
	// Devices are device files the program's commands write.
	Devices []string
}

// checkAgy applies what an agy runner must do beyond its flags: the
// prompt goes as a JSON message on standard input, to an empty print
// prompt, with stream-json input.
func checkAgy(s *Spec) []string {
	var out []string
	if s.PromptVia != PromptStdinJSON {
		out = append(out, fmt.Sprintf("prompt_via: an agy runner must use stdin_json, not %s: agy reads the prompt only as a JSON message on standard input (-p - is the literal prompt \"-\")", s.PromptVia))
	}
	for i, el := range s.Command {
		want := ""
		switch el {
		case "-p", "--print":
		case "--input-format":
			want = "stream-json"
		default:
			continue
		}
		if i+1 >= len(s.Command) || s.Command[i+1] != want {
			out = append(out, fmt.Sprintf("command: %s must be followed by %q in an agy runner", el, want))
		}
	}
	return out
}

// refusedWhy is why p refuses flag, if it says.
func (p *Profile) refusedWhy(flag string) (string, bool) {
	if p == nil {
		return "", false
	}
	why, ok := p.RefusedWhy[flag]
	return why, ok
}

// profiles are the agent CLIs whose flags these checks know. Any other
// program must be acknowledged in its runner (custom_program).
var profiles = []*Profile{Claude, Codex, Qwen, Agy}

// profileNamed is the profile of the program called name, or nil.
func profileNamed(name string) *Profile {
	for _, p := range profiles {
		if p.is(name) {
			return p
		}
	}
	return nil
}

// A is the program's name after an indefinite article, for messages ("a
// qwen", "an agy").
func (p *Profile) A() string {
	if strings.ContainsRune("aeiou", rune(p.Name[0])) {
		return "an " + p.Name
	}
	return "a " + p.Name
}

// is reports whether name is the program's name or one of its aliases.
func (p *Profile) is(name string) bool {
	return p.Name == name || contains(p.Aliases, name)
}

// knownNames lists the programs that have a profile, for messages.
func knownNames() string {
	var names []string
	for _, p := range profiles {
		names = append(append(names, p.Name), p.Aliases...)
	}
	return strings.Join(names, ", ")
}

// Profile is the profile of the runner's program, or nil when it has none:
// a program of that name, or an interpreter running a script of that name.
func (s *Spec) Profile() *Profile { return profileOf(programsOf(s.Command)) }

func profileOf(programs []string) *Profile {
	for _, p := range profiles {
		if slices.ContainsFunc(programs, p.is) {
			return p
		}
	}
	return nil
}

// RemovesEnv reports whether name is taken out of, or replaced in, the
// program's environment.
func (p *Profile) RemovesEnv(name string) bool {
	return p.removedByName(name) || contains(p.HomeEnv, name) || (p.OwnHome != nil && name == "HOME")
}

// PinsEnv reports whether the profile changes the program's environment
// at all.
func (p *Profile) PinsEnv() bool {
	return len(p.RemovedEnv) > 0 || len(p.RemovedEnvPrefixes) > 0 || len(p.HomeEnv) > 0 || p.OwnHome != nil || len(p.SetEnv) > 0
}

// removedByName reports whether name is taken out of the environment, by
// its name or a prefix.
func (p *Profile) removedByName(name string) bool {
	return contains(p.RemovedEnv, name) ||
		slices.ContainsFunc(p.RemovedEnvPrefixes, func(pre string) bool { return strings.HasPrefix(name, pre) })
}

// check applies what a runner of the program must do: pass its isolation
// flags and the flags that set its limits, list its broad permission
// modes, and name no subcommand other than the one it runs in. at is where
// the command's arguments start, after the program (and the script an
// interpreter runs).
func (p *Profile) check(s *Spec, at int) []string {
	var out []string
	for _, spellings := range p.RequiredFlags {
		f, i := spellings[0], -1
		for _, sp := range spellings {
			if k := slices.Index(s.Command, sp); k >= 0 {
				f, i = sp, k
				break
			}
		}
		switch {
		case i < 0:
			why := "which keeps configuration the task does not state from applying"
			if w, ok := p.RequiredWhy[spellings[0]]; ok {
				why = w
			} else if f == "-p" {
				why = "so that a bare word is read as the prompt, never as a subcommand"
			}
			out = append(out, fmt.Sprintf("command: %s runner must pass %s, %s", p.A(), strings.Join(spellings, " or "), why))
		case slices.Contains(s.Command[:i], "--"):
			out = append(out, fmt.Sprintf("command: %s follows \"--\", where it is not an option", f))
		default:
			if opt := optionBefore(s, i); opt != "" {
				out = append(out, fmt.Sprintf("command: %s may be taken as the value of %q before it; put it right after the program or after an option's value", f, opt))
			}
		}
		if p.RequiredOnce {
			out = append(out, p.checkOnce(s, spellings)...)
		}
	}
	for _, c := range sortedKeys(p.CapFlags) {
		flags := p.CapFlags[c]
		if frag, ok := s.Options[c]; ok && !slices.ContainsFunc(frag, func(el string) bool {
			f, _, _ := flagOf(el)
			return contains(flags, f)
		}) {
			out = append(out, fmt.Sprintf("options.%s: %s runner must pass %s here, which sets the limit", c, p.A(), strings.Join(flags, " or ")))
		}
	}
	if p.Check != nil {
		out = append(out, p.Check(s)...)
	}
	if len(p.Modes) > 0 {
		out = append(out, p.checkModes(s)...)
	}
	if len(p.OutputFlags) > 0 {
		out = append(out, p.checkOutputFormat(s)...)
	}
	for _, m := range p.BroadModes {
		if contains(s.PermissionModes, m) && !contains(s.BroadPermissionModes, m) {
			out = append(out, fmt.Sprintf("broad_permission_modes: %s's %q approves actions beyond the task's tool rules; list it as broad", p.Name, m))
		}
	}
	// Subcommands: a bare word is only an option's value, in the command
	// and in every option's fragment.
	if p.Subcommand != "" {
		if at >= len(s.Command) || s.Command[at] != p.Subcommand {
			return append(out, fmt.Sprintf("command: %s runner must run \"%s %s\": %s right after the program, its options after %s", p.A(), p.Name, p.Subcommand, p.Subcommand, p.Subcommand))
		}
		at++
	}
	out = append(out, p.bareWords("command", s.Command[at:])...)
	for _, name := range sortedKeys(s.Options) {
		out = append(out, p.bareWords("options."+name, s.Options[name])...)
	}
	return out
}

// checkOnce requires the required flag spelled as one of spellings to be
// passed once, in command, as written: the program keeps the last of a
// repeated option, so "--safe-mode=false" after "--safe-mode" turns safe
// mode off.
func (p *Profile) checkOnce(s *Spec, spellings []string) []string {
	var out []string
	seen := 0
	for _, el := range requiredFlagElements(s) {
		flag, _, _ := flagOf(el.value)
		if !contains(spellings, flag) {
			continue
		}
		if el.value != flag {
			out = append(out, fmt.Sprintf("%s: %q gives %s a value; %s runner passes it as written, since a value can turn it off", el.where, el.value, flag, p.A()))
		} else if seen++; seen > 1 || el.where != "command" {
			out = append(out, fmt.Sprintf("%s: %s is passed again; %s runner passes it once, in command, since a later one can turn it off", el.where, flag, p.A()))
		}
	}
	return out
}

// checkOutputFormat requires the output format, set by one of OutputFlags,
// to be fixed in the command and to agree with output.format. It
// must be stream-json: the only format whose events were recorded.
func (p *Profile) checkOutputFormat(s *Spec) []string {
	flags, formats := p.OutputFlags, p.Formats
	var out []string
	for _, name := range sortedKeys(s.Options) {
		for _, el := range s.Options[name] {
			if f, _, _ := flagOf(el); contains(flags, f) {
				out = append(out, fmt.Sprintf("options.%s: %q sets %s's output format, which belongs in command with a fixed value", name, el, p.Name))
			}
		}
	}
	value, found := "", 0
	for i, el := range s.Command {
		f, v, attached := flagOf(el)
		if !contains(flags, f) {
			continue
		}
		found++
		if !attached {
			v = ""
			if i+1 < len(s.Command) {
				v = s.Command[i+1]
			}
		}
		value = v
	}
	switch {
	case found > 1:
		return append(out, fmt.Sprintf("command: %s is passed more than once; pass it once", flags[0]))
	case found == 0:
		return append(out, fmt.Sprintf("command: %s runner must pass %s stream-json, the event stream its mapping reads", p.A(), flags[0]))
	case value != "stream-json":
		return append(out, fmt.Sprintf("command: %s runner must pass %s stream-json (a fixed value), not %q", p.A(), flags[0], value))
	}
	if want := formats[value]; want != s.Output.Format {
		out = append(out, fmt.Sprintf("command: %s stream-json is read with output.format %s, not %s", flags[0], want, s.Output.Format))
	}
	return out
}

// allows reports whether a runner of an allowlisted program may pass
// option flag.
func (p *Profile) allows(flag string) bool {
	_, ok := p.ValueFlags[flag]
	return ok || contains(p.SwitchFlags, flag)
}

// checkModes applies what a runner of a program with Modes must do: state
// the task's permission mode (the program would otherwise choose one
// itself), offer only the modes that neither let a model approve actions
// nor approve everything, leave confinement to the run's sandbox, and
// declare read-only only the modes recorded as such.
func (p *Profile) checkModes(s *Spec) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	flag := p.CapFlags[CapPermissionMode]
	if !s.Supports(CapPermissionMode) {
		add("options.permission_mode: %s runner must declare it as [%s, \"{permission_mode}\"]; %s", p.A(), flag[0], p.NoModeReason)
	}
	if !contains(s.Requires, CapPermissionMode) {
		add("requires: %s runner must list %s, so that every task states the approval mode %s runs in", p.A(), CapPermissionMode, p.Display)
	}
	offered := strings.Join(p.Modes, ", ")
	for i, m := range s.PermissionModes {
		if contains(p.Modes, m) {
			continue
		}
		if reason, ok := p.refused(m); ok {
			add("permission_modes[%d]: %s's %q %s; %s runner offers only %s", i, p.Display, m, reason, p.A(), offered)
		} else {
			add("permission_modes[%d]: %q is not an approval mode %s runner may offer (%s)", i, m, p.A(), offered)
		}
	}
	if s.OwnSandbox {
		add("own_sandbox: %s runner must not set it; %s does not confine itself in every mode, so gogol's sandbox confines it", p.A(), p.Display)
	}
	if ro := s.ReadOnly; ro != nil {
		readOnly := strings.Join(p.ReadOnlyModes, ", ")
		for i, m := range ro.PermissionModes {
			switch {
			case contains(p.ReadOnlyModes, m):
			case contains(p.EditModes, m):
				add("read_only.permission_modes[%d]: %q lets %s change files; only %s is read-only for %s", i, m, p.Display, readOnly, p.Display)
			default:
				add("read_only.permission_modes[%d]: %q is not known to be read-only for %s; only %s is", i, m, p.Display, readOnly)
			}
		}
		if len(ro.Tools) > 0 {
			add("read_only.tools: %s runner has no tool list; declare read_only.permission_modes", p.A())
		}
	}
	return out
}

func (p *Profile) refused(mode string) (string, bool) {
	for m, reason := range p.RefusedModes {
		if strings.EqualFold(m, mode) {
			return reason, true
		}
	}
	return "", false
}

// agyConfigFiles are the paths in agy's customization directories that
// make it run commands: hooks, MCP servers and plugins, which bundle both.
func agyConfigFiles() []string {
	var files []string
	for _, dir := range []string{".agents", ".agent", "_agents", "_agent"} {
		for _, name := range []string{"hooks.json", "mcp_config.json", "plugins", "plugins.json"} {
			files = append(files, dir+"/"+name)
		}
	}
	return files
}

// SystemRefusal says why an attempt of the profile's program may not
// start on the operating system goos (a runtime.GOOS value), or "" when
// the program is supported there.
func (p *Profile) SystemRefusal(goos string) string {
	if len(p.Systems) == 0 || slices.Contains(p.Systems, goos) {
		return ""
	}
	return fmt.Sprintf("%s is not supported on %s yet: %s", p.Display, goos, p.SystemsReason)
}

// SystemFileRefusal says why an attempt of the profile's program may not
// start for one of its SystemFiles, or "" when none is there. root is
// prepended to each path ("" for the machine's own). A path that cannot
// be examined refuses too, since the program might read what gogol cannot
// see, and the message says so instead of saying that it exists.
func (p *Profile) SystemFileRefusal(root string) string {
	for _, path := range p.SystemFiles {
		path = filepath.Join(root, path)
		_, err := os.Lstat(path)
		switch {
		case err == nil:
			return fmt.Sprintf("%s exists; %s would load it and %s", path, p.Display, p.SystemFilesReason)
		case !errors.Is(err, fs.ErrNotExist):
			return fmt.Sprintf("%s cannot be examined (%v); if it exists, %s would load it and %s", path, err, p.Display, p.SystemFilesReason)
		}
	}
	return ""
}
