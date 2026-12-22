package runner

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// problems collects what Validate finds, in the order it finds it.
type problems []string

func (p *problems) add(format string, args ...any) { *p = append(*p, fmt.Sprintf(format, args...)) }

// located checks a value's location in the output: its path, whether a
// where mapping is allowed with format, and the where mapping's paths.
// what names the field in messages ("output.text").
func (p *problems) located(what, path string, where map[string]string, format string) {
	if !validPath(path) {
		p.add("%s: invalid path %q", what, path)
	}
	if len(where) > 0 && format != FormatJSONL {
		p.add("%s: where is only allowed with format jsonl", what)
	}
	p.wherePaths(what, where)
}

// wherePaths checks the paths of a where mapping.
func (p *problems) wherePaths(what string, where map[string]string) {
	for _, wk := range sortedKeys(where) {
		if !validPath(wk) {
			p.add("%s: invalid where path %q", what, wk)
		}
	}
}

// Validate returns every problem found in s: its command and options
// first, then its output mapping, its permission and sandbox settings, its
// progress signal, and last each element against the flags gogol and the
// program's profile know.
func Validate(s *Spec) []string {
	var p problems
	spliced := validateCommand(s, &p)
	validateOptions(s, spliced, &p)
	validateOutput(s, &p)
	validatePermissions(s, &p)
	validateProgress(s, &p)
	validateElements(s, &p)
	return p
}

// validateCommand checks the name, the command and how the prompt reaches
// the program, and returns how often the command splices each capability.
func validateCommand(s *Spec, p *problems) (spliced map[string]int) {
	if !namePattern.MatchString(s.Name) {
		p.add("invalid name %q (allowed: %s)", s.Name, namePattern)
	}
	// No argument can carry a NUL byte: the program would fail to start.
	for i, el := range s.Command {
		if strings.ContainsRune(el, 0) {
			p.add("command[%d]: must not contain a NUL byte", i)
		}
	}
	for _, name := range sortedKeys(s.Options) {
		for i, el := range s.Options[name] {
			if strings.ContainsRune(el, 0) {
				p.add("options.%s[%d]: must not contain a NUL byte", name, i)
			}
		}
	}
	if len(s.Command) == 0 {
		p.add("command must not be empty")
	} else if s.Command[0] == "" || strings.Contains(s.Command[0], "{") {
		p.add("command[0] must be a literal program name")
	}

	// Plain elements may only reference {prompt}; splices must name a
	// declared capability, once each.
	prompts := 0
	spliced = map[string]int{}
	for i, el := range s.Command {
		if m := splicePatternRe.FindStringSubmatch(el); m != nil {
			spliced[m[1]]++
			continue
		}
		for _, ph := range placeholderRe.FindAllString(el, -1) {
			if ph == promptPlaceholder {
				prompts++
				if !valuePlacement(el, ph) {
					p.add("command[%d]: %s must be a whole element or follow \"=\" at its end (it must not become part of an option's name)", i, ph)
				}
				continue
			}
			p.add("command[%d]: placeholder %s is not allowed here (only %s; capabilities go in options and are spliced with {@name})", i, ph, promptPlaceholder)
		}
	}
	switch s.PromptVia {
	case PromptArgv:
		if prompts != 1 {
			p.add("prompt_via argv requires %s exactly once in command, found %d", promptPlaceholder, prompts)
		}
	case PromptStdin, PromptStdinJSON:
		if prompts != 0 {
			p.add("prompt_via %s must not use %s in command", s.PromptVia, promptPlaceholder)
		}
	default:
		p.add("prompt_via must be %q, %q or %q, got %q", PromptArgv, PromptStdin, PromptStdinJSON, s.PromptVia)
	}
	switch {
	case s.PromptVia == PromptStdinJSON && s.PromptMessage == nil:
		p.add("prompt_via stdin_json requires prompt_message, a JSON object with %s as exactly one string value", promptPlaceholder)
	case s.PromptVia == PromptStdinJSON:
		for _, problem := range checkPromptMessage(s.PromptMessage) {
			p.add("prompt_message: %s", problem)
		}
	case s.PromptMessage != nil:
		p.add("prompt_message is used only with prompt_via stdin_json, not %s", s.PromptVia)
	}
	for _, c := range limitingCaps {
		if opt := spliceAfterOption(s, c); opt != "" {
			p.add("command: {@%s} may follow the option %q, which could take the spliced flag as its value; put it right after the program or a subcommand, or after an option's value", c, opt)
		}
		if at := slices.Index(s.Command, "{@"+c+"}"); at >= 0 && slices.Contains(s.Command[:at], "--") {
			p.add("command: {@%s} follows \"--\", after which its flag is not an option", c)
		}
	}
	return spliced
}

// validateOptions checks each capability's fragment and that the command
// splices exactly the declared ones, once each.
func validateOptions(s *Spec, spliced map[string]int, p *problems) {
	for _, name := range sortedKeys(s.Options) {
		frag := s.Options[name]
		want, known := capPlaceholder[name]
		if !known {
			p.add("options.%s: unknown capability (known: %s)", name, strings.Join(Capabilities, ", "))
			continue
		}
		if len(frag) == 0 {
			p.add("options.%s: fragment must not be empty", name)
		}
		uses := 0
		for _, el := range frag {
			if el == "--" {
				p.add("options.%s: \"--\" would end the options, so later flags would not be options", name)
			}
			for _, ph := range placeholderRe.FindAllString(el, -1) {
				if !valuePlacement(el, ph) {
					p.add("options.%s: %s must be a whole element or follow \"=\" at its end (a value must not become part of an option's name)", name, ph)
				}
				if ph == want {
					uses++
					continue
				}
				if contains(capExtra[name], ph) {
					continue
				}
				p.add("options.%s: placeholder %s is not allowed (only %s)", name, ph, want)
			}
		}
		if last := frag[len(frag)-1:]; len(last) == 1 && takesValue(last[0]) && !isSwitch(s, last[0]) {
			// It would take whatever follows the splice as its value: a
			// required flag, or another option's flag.
			p.add("options.%s: ends with the option %q, which could take what follows as its value", name, last[0])
		}
		if contains(limitingCaps, name) {
			for _, msg := range limitingFragment(s, name, frag) {
				p.add("options.%s: %s", name, msg)
			}
		}
		if uses == 0 {
			p.add("options.%s: fragment must reference %s", name, want)
		}
		if spliced[name] != 1 {
			p.add("options.%s: command must contain {@%s} exactly once, found %d", name, name, spliced[name])
		}
	}
	for _, name := range sortedKeys(spliced) {
		if _, ok := s.Options[name]; !ok {
			p.add("command splices {@%s}, but options.%s is not declared", name, name)
		}
	}
}

// validateOutput checks the output mapping, part by part.
func validateOutput(s *Spec, p *problems) {
	o := &s.Output
	validateOutputFields(o, p)
	validateClasses(o, p)
	validateResetAt(o, p)
	validateCompleted(o, p)
	validateForbiddenTools(o, p)
	validateUsage(o, p)
	if u := o.LiveUsage; u != nil {
		for _, msg := range liveUsageProblems(o.Format, u) {
			p.add("%s", msg)
		}
	}
	if _, ok := s.Options[CapResume]; ok && o.Session == nil {
		p.add("options.resume requires output.session")
	}
	switch o.CostScope {
	case "", CostInvocation:
	case CostSession:
		if o.Cost == nil {
			p.add("output.cost_scope requires output.cost")
		}
	default:
		p.add("output.cost_scope must be %q or %q, got %q", CostInvocation, CostSession, o.CostScope)
	}
}

// validateOutputFields checks the format and the reply's fields: text,
// session, cost, error and denials.
func validateOutputFields(o *Output, p *problems) {
	fields := map[string]*Field{"text": o.Text, "session": o.Session, "cost": o.Cost, "error": o.Error}
	if d := o.Denials; d != nil {
		fields["denials"] = &Field{Path: d.Path, Where: d.Where}
		for _, path := range append([]string{d.Name}, d.Detail...) {
			if path != "" && !validPath(path) {
				p.add("output.denials: invalid path %q", path)
			}
		}
	}
	switch o.Format {
	case FormatText:
		for _, k := range []string{"text", "session", "cost", "error", "denials"} {
			if fields[k] != nil {
				p.add("output.%s: not allowed with format text (the whole output is the reply)", k)
			}
		}
	case FormatJSON, FormatJSONL:
		if o.Text == nil {
			p.add("output.text is required with format %s", o.Format)
		}
		for _, k := range []string{"text", "session", "cost", "error", "denials"} {
			if f := fields[k]; f != nil {
				p.located("output."+k, f.Path, f.Where, o.Format)
			}
		}
		if f := o.Text; f != nil {
			switch {
			case !f.Join && len(f.Restart) > 0:
				p.add("output.text: restart requires join: true")
			case f.Join && o.Format != FormatJSONL:
				p.add("output.text: join is only allowed with format jsonl")
			}
			for _, wk := range sortedKeys(f.Restart) {
				if !validPath(wk) {
					p.add("output.text: invalid restart path %q", wk)
				}
			}
		}
		others := []struct {
			name string
			f    *Field
		}{{"session", o.Session}, {"cost", o.Cost}, {"error", o.Error}}
		if u := o.Usage; u != nil {
			for i, f := range u.fields() {
				others = append(others, struct {
					name string
					f    *Field
				}{"usage." + usageKinds[i], f})
			}
		}
		for _, x := range others {
			if x.f != nil && (x.f.Join || len(x.f.Restart) > 0) {
				p.add("output.%s: join and restart are only allowed on output.text", x.name)
			}
		}
	default:
		p.add("output.format must be %q, %q or %q, got %q", FormatText, FormatJSON, FormatJSONL, o.Format)
	}
}

// validateClasses checks the rules that give a reply its error class.
func validateClasses(o *Output, p *problems) {
	textRefused := false
	for i, r := range o.Classes {
		switch {
		case r.onExit():
			// Reads nothing from the reply, so every format allows it. A
			// rule of a run stored as JSON did not pass UnmarshalYAML.
			if r.ExitCode < MinExitCode || r.ExitCode > MaxExitCode {
				p.add("output.classes[%d]: exit_code must be a whole number from %d to %d, got %d", i, MinExitCode, MaxExitCode, r.ExitCode)
			}
			if r.Path != "" || len(r.Where) > 0 || r.Equals != "" {
				p.add("output.classes[%d]: a rule is either exit_code or path with equals, not both", i)
			}
		case o.Format == FormatText:
			if !textRefused {
				p.add("output.classes: a path rule is not allowed with format text (a rule with exit_code is)")
				textRefused = true
			}
			continue
		default:
			p.located(fmt.Sprintf("output.classes[%d]", i), r.Path, r.Where, o.Format)
		}
		switch c := executor.ErrorClass(r.Class); {
		case c.GogolOnly():
			p.add("output.classes[%d]: class %q is set only by gogol from its own checks or measurements, never from a reply (a rule may name: %s)", i, r.Class, classNames())
		case !c.Valid():
			p.add("output.classes[%d]: unknown class %q (known: %s)", i, r.Class, classNames())
		}
	}
}

// validateResetAt checks where a rate limit's reset time is read.
func validateResetAt(o *Output, p *problems) {
	r := o.ResetAt
	if r == nil {
		return
	}
	if o.Format == FormatText {
		p.add("output.reset_at: not allowed with format text")
	} else {
		p.located("output.reset_at", r.Path, r.Where, o.Format)
	}
	switch r.Format {
	case ResetUnix, ResetUnixMS, ResetRFC3339, ResetSeconds:
	default:
		p.add("output.reset_at: format must be %q, %q, %q or %q, got %q", ResetUnix, ResetUnixMS, ResetRFC3339, ResetSeconds, r.Format)
	}
	named := false
	for _, c := range o.Classes {
		named = named || executor.ErrorClass(c.Class) == executor.ClassRateLimited
	}
	if !named && o.Format != FormatText {
		p.add("output.reset_at: requires a classes rule naming %q: it is read only for rate-limited replies", executor.ClassRateLimited)
	}
}

// validateCompleted checks the value that shows the program finished.
func validateCompleted(o *Output, p *problems) {
	c := o.Completed
	if c == nil {
		return
	}
	if o.Format != FormatJSONL {
		p.add("output.completed: only allowed with format jsonl")
	}
	if !validPath(c.Path) {
		p.add("output.completed: invalid path %q", c.Path)
	}
	p.wherePaths("output.completed", c.Where)
	if c.Equals == "" {
		p.add("output.completed: equals is required")
	}
}

// validateForbiddenTools checks how the stream shows a tool the runner
// forbids.
func validateForbiddenTools(o *Output, p *problems) {
	f := o.ForbiddenTools
	if f == nil {
		return
	}
	if o.Format != FormatJSONL {
		p.add("output.forbidden_tools: only allowed with format jsonl")
	}
	if !validPath(f.Path) {
		p.add("output.forbidden_tools: invalid path %q", f.Path)
	}
	p.wherePaths("output.forbidden_tools", f.Where)
	if len(f.Names) == 0 {
		p.add("output.forbidden_tools: names must list at least one tool")
	}
	for i, name := range f.Names {
		if strings.TrimSpace(name) == "" {
			p.add("output.forbidden_tools: names[%d] is empty", i)
		}
	}
	switch r := f.Result; {
	case (f.ID == "") != (r == nil):
		p.add("output.forbidden_tools: id and result go together")
	case r != nil:
		if !validPath(f.ID) {
			p.add("output.forbidden_tools: invalid id path %q", f.ID)
		}
		if !validPath(r.ID) {
			p.add("output.forbidden_tools.result: invalid id path %q", r.ID)
		}
		if len(r.Where) == 0 {
			p.add("output.forbidden_tools.result: where is required")
		}
		p.wherePaths("output.forbidden_tools.result", r.Where)
	}
}

// validateUsage checks where the token usage is read.
func validateUsage(o *Output, p *problems) {
	u := o.Usage
	if u == nil {
		return
	}
	if o.Format == FormatText {
		p.add("output.usage: not allowed with format text (the whole output is the reply)")
		return
	}
	if u.Input == nil {
		p.add("output.usage.input is required")
	}
	if u.Output == nil {
		p.add("output.usage.output is required")
	}
	for i, f := range u.fields() {
		if f != nil {
			p.located("output.usage."+usageKinds[i], f.Path, f.Where, o.Format)
		}
	}
}

// validatePermissions checks the permission modes a task may use, the
// sandbox settings and the reviewer's read-only mode.
func validatePermissions(s *Spec, p *problems) {
	if s.Supports(CapPermissionMode) {
		if len(s.PermissionModes) == 0 {
			p.add("options.permission_mode requires permission_modes (the values a task may use)")
		}
		for i, m := range s.PermissionModes {
			if m == "" || strings.HasPrefix(m, "-") {
				p.add("permission_modes[%d]: invalid mode %q", i, m)
			}
			for _, b := range bypassModes {
				if strings.EqualFold(m, b) {
					p.add("permission_modes[%d]: %q skips the agent's permission checks; runners must not offer it", i, m)
				}
			}
		}
	} else if len(s.PermissionModes) > 0 {
		p.add("permission_modes requires options.permission_mode")
	}
	for i, m := range s.BroadPermissionModes {
		if !contains(s.PermissionModes, m) {
			p.add("broad_permission_modes[%d]: %q is not one of permission_modes", i, m)
		}
	}
	for i, path := range s.SandboxWrite {
		if err := workflow.ValidSandboxPath(path); err != nil {
			p.add("sandbox_write[%d]: %q %v", i, path, err)
		}
	}
	if s.OwnSandbox && len(s.SandboxWrite) > 0 {
		p.add("sandbox_write has no use with own_sandbox: the program is not wrapped")
	}
	if s.OwnSandbox && !s.Supports(CapPermissionMode) {
		p.add("own_sandbox requires options.permission_mode: the task's permission_mode is what selects the program's sandbox")
	}
	ro := s.ReadOnly
	if ro == nil {
		return
	}
	if len(ro.PermissionModes) == 0 && len(ro.Tools) == 0 {
		p.add("read_only must list permission_modes, tools or both")
	}
	if len(ro.PermissionModes) > 0 && !s.Supports(CapPermissionMode) {
		p.add("read_only.permission_modes requires options.permission_mode")
	}
	for i, m := range ro.PermissionModes {
		if !contains(s.PermissionModes, m) {
			p.add("read_only.permission_modes[%d]: %q is not one of permission_modes", i, m)
		}
		if contains(s.BroadPermissionModes, m) {
			p.add("read_only.permission_modes[%d]: %q is a broad permission mode, which approves edits", i, m)
		}
	}
	if len(ro.Tools) > 0 && !s.Supports(CapTools) {
		p.add("read_only.tools requires options.tools")
	}
	for i, tool := range ro.Tools {
		if !toolNamePattern.MatchString(tool) {
			p.add("read_only.tools[%d]: %q must be a tool name, without a rule or wildcard", i, tool)
		}
	}
}

// validateProgress checks the progress signal, the stall timeout floor and
// the capabilities a task must set.
func validateProgress(s *Spec, p *problems) {
	switch s.Progress {
	case "", ProgressOutput:
	default:
		p.add("progress must be %q (any byte on stdout or stderr), got %q", ProgressOutput, s.Progress)
	}
	switch m := time.Duration(s.MinStallTimeout); {
	case m == 0:
	case s.Progress == "":
		p.add("min_stall_timeout requires progress: without a progress signal no task can set stall_timeout")
	case m < workflow.MinStallTimeout || m > workflow.MaxTimeout:
		p.add("min_stall_timeout must be between %s and %s, got %s", workflow.MinStallTimeout, workflow.MaxTimeout, m)
	}
	for _, c := range s.Requires {
		switch {
		case !requirable[c]:
			p.add("requires: %q cannot be required (allowed: %s, %s, %s)", c, CapPermissionMode, CapTools, CapBudget)
		case !s.Supports(c):
			p.add("requires: %s is not declared under options", c)
		}
	}
}

// validateElements checks the program, what its profile requires, and
// every element of the command, the permission modes and the options
// against the flags that bypass the agent's checks, grant it more than its
// task states, or set a limit the task states.
func validateElements(s *Spec, p *problems) {
	type element struct{ where, value string }
	var all []element
	for _, el := range s.Command {
		all = append(all, element{"command", el})
	}
	for _, m := range s.PermissionModes {
		all = append(all, element{"permission_modes", m})
	}
	for _, name := range sortedKeys(s.Options) {
		for _, el := range s.Options[name] {
			all = append(all, element{"options." + name, el})
		}
	}
	programs := programsOf(s.Command)
	if msg := checkProgram(s); msg != "" {
		p.add("command[0]: %s", msg)
	}
	for _, msg := range checkKnownCLI(s, programs) {
		p.add("%s", msg)
	}
	prof := profileOf(programs)
	refused := func(flag string) bool { return prof != nil && contains(prof.RefusedFlags, flag) }
	programCap := func(flag string) (string, bool) {
		if prof == nil {
			return "", false
		}
		c, ok := prof.CapabilityFlags[flag]
		return c, ok
	}
	for i, el := range all {
		for _, tok := range bypassTokens {
			if strings.Contains(el.value, tok) {
				p.add("%s: %q disables the agent's permission checks or sandbox; runners must not do that", el.where, el.value)
			}
		}
		flag, value, attached := flagOf(el.value)
		listed := prof != nil && prof.Allowlisted // only the options listed for it
		if prof != nil && contains(prof.SandboxFlags, flag) {
			p.add("%s: %q selects %s's own sandbox; %s runner must not pass it, since a run's sandbox confines the program", el.where, el.value, prof.Display, prof.A())
			continue
		}
		if why, ok := prof.refusedWhy(flag); ok {
			p.add("%s: %q is refused in %s runner: %s", el.where, el.value, prof.A(), why)
		} else if contains(forbiddenFlags, flag) || refused(flag) {
			p.add("%s: %q grants the agent more than its task states; runners must not pass it", el.where, el.value)
		} else if listed && isOption(el.value) {
			unknown := []string{}
			if !prof.allows(flag) {
				unknown = append(unknown, flag)
			}
			if len(el.value) > 2 && el.value[1] != '-' {
				// "-pn" is -p -n, and -n takes the next element, whatever it
				// is ("--restricted"), as its value: short options go one
				// per element, their values in the next.
				p.add("%s: %q bundles short options or joins a value to one; %s runner passes each short option as an element of its own", el.where, el.value, prof.A())
			}
			if len(unknown) > 0 {
				p.add("%s: %q passes %s, which is not among the %s options these checks allow (hidden and file-reading options are refused)", el.where, el.value, strings.Join(unknown, ", "), prof.Name)
			}
		}
		// Bundled short options ("-pc" is -p -c to most parsers): every
		// letter after the first is checked as an option of its own.
		for _, b := range bundled(el.value) {
			_, isCap := capabilityFlags[b]
			if _, ok := programCap(b); ok {
				isCap = true
			}
			if contains(forbiddenFlags, b) || refused(b) || isCap {
				p.add("%s: %q bundles %s, which runners must not pass this way", el.where, el.value, b)
			}
		}
		c, ok := capabilityFlags[flag]
		if !ok {
			c, ok = programCap(flag)
		}
		if ok {
			switch {
			case el.where != "options."+c:
				p.add("%s: %q sets a limit the task states; it may appear only in options.%s", el.where, el.value, c)
			default:
				// The task's value, never a fixed one: the flag is followed by
				// (or joined to) one of the capability's placeholders.
				next := i + 1
				if !attached {
					value = ""
					if i+1 < len(all) && all[i+1].where == el.where {
						value = all[i+1].value
					}
					next = i + 2
				}
				want := []string{capPlaceholder[c]}
				if flag == "--tools" {
					want = append(want, capExtra[c]...) // bare names only where tools are listed
				}
				if !contains(want, value) {
					p.add("%s: %q must be followed by the task's value (%s), not a fixed one", el.where, el.value, strings.Join(want, " or "))
					break
				}
				// Nothing but another option may follow the value: a flag
				// that takes several values (--tools <tools...>) would take
				// the next word too.
				switch {
				case next < len(all) && all[next].where == el.where:
					if !isOption(all[next].value) {
						p.add("%s: %q follows the value of %s; only another option may (it could be taken as a further value)", el.where, all[next].value, flag)
					}
				case !nextIsOption(s, c):
					p.add("command: what follows {@%s} must be an option (it could be taken as a further value of %s)", c, flag)
				}
			}
		}
		if el.where != "permission_modes" {
			for _, m := range bypassModes {
				// A bare "auto" is too common a word ("--color auto") to
				// reject; as the value of a permission flag it is caught
				// above, since such a flag takes only the task's value.
				bare := strings.EqualFold(el.value, m) && m != "auto"
				if bare || (attached && strings.EqualFold(value, m)) {
					p.add("%s: %q is a permission mode that skips the agent's checks; runners must not pass it", el.where, el.value)
				}
			}
		}
	}
}
