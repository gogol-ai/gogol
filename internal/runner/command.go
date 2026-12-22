package runner

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// isOption reports whether an argv element is an option: "-x" or "--x",
// but not "-" (standard input) or "--" (the end of options).
func isOption(el string) bool {
	return len(el) > 1 && el[0] == '-' && el != "--"
}

// takesValue reports whether el is an option that may take the next
// element as its value: one with no value joined to it.
func takesValue(el string) bool {
	_, _, attached := flagOf(el)
	return isOption(el) && !attached
}

// isSwitch reports whether el is an option of the runner's (known) program
// that takes no value.
func isSwitch(s *Spec, el string) bool {
	p := s.Profile()
	return p != nil && contains(p.SwitchFlags, el)
}

// valuePlacement reports whether placeholder ph sits in el as a value:
// the whole element, or at its end after "=" ("--model={model}"), so that
// a value cannot become (part of) an option's name ("--{model}").
func valuePlacement(el, ph string) bool {
	i := strings.Index(el, ph)
	return el == ph || (i > 0 && el[i-1] == '=' && i+len(ph) == len(el))
}

// limitingFragment checks the fragment of a limiting capability: it is
// made of options, each followed by (or joined to) the capability's value,
// so that no option in it can take another's flag as its value. For an
// agent CLI the checks know, each option must be one of its flags for that
// capability: otherwise the task's limit would not reach the agent.
func limitingFragment(s *Spec, c string, frag []string) []string {
	var out []string
	prof := s.Profile()
	for i := 0; i < len(frag); i++ {
		flag, _, attached := flagOf(frag[i])
		if !isOption(frag[i]) {
			out = append(out, fmt.Sprintf("%q must be an option followed by the task's value", frag[i]))
			continue
		}
		if !attached {
			if i+1 >= len(frag) || isOption(frag[i+1]) || placeholderRe.FindString(frag[i+1]) == "" {
				out = append(out, fmt.Sprintf("the option %q must be followed by the task's value", frag[i]))
				continue
			}
			i++
		}
		if prof == nil {
			continue
		}
		fc, ok := capabilityFlags[flag]
		if !ok {
			fc, ok = prof.CapabilityFlags[flag]
		}
		if !ok || fc != c {
			out = append(out, fmt.Sprintf("%q is not a %s flag of %s, so the task's limit would not reach the agent", flag, c, s.Program()))
		}
	}
	return out
}

// checkProgram requires the program to be an agent CLI the checks know,
// run directly or as a script by an interpreter ("node .../codex.js"),
// or another program the runner acknowledges with custom_program. Wrappers
// and inline code ("env claude", "node -e ...") are never allowed: they
// hide the program the checks are for.
func checkProgram(s *Spec) string {
	name := programName(s.Program())
	if p := s.Program(); !filepath.IsAbs(p) && strings.ContainsAny(p, `/\\`) {
		// A relative path is resolved in the task's working directory,
		// where an agent may have put a file of that name.
		return fmt.Sprintf("%q is a relative path; name the program (found on PATH) or give its absolute path", p)
	}
	switch {
	case profileNamed(name) != nil:
		return ""
	case contains(wrapperPrograms, name):
		return fmt.Sprintf("%q runs another program; name the agent CLI itself (a wrapper hides its flags from these checks)", s.Program())
	case contains(interpreters, name):
		if len(s.Command) > 1 && filepath.IsAbs(s.Command[1]) && profileNamed(scriptName(s.Command[1])) != nil {
			return ""
		}
		return fmt.Sprintf("%q is an interpreter; it may only run an agent CLI's script (%s), given by its absolute path as its first argument", s.Program(), knownNames())
	case !s.CustomProgram:
		return fmt.Sprintf("%q is not an agent CLI these checks know (%s), so its flags cannot be checked; set custom_program: true to use it anyway", s.Program(), knownNames())
	}
	return ""
}

// nextIsOption reports whether, in the expanded command, whatever follows
// the splice of capability c starts with "-" (or nothing does), whichever
// later splices are present.
func nextIsOption(s *Spec, c string) bool {
	at := slices.Index(s.Command, "{@"+c+"}")
	if at < 0 {
		return true
	}
	for _, el := range s.Command[at+1:] {
		if m := splicePatternRe.FindStringSubmatch(el); m != nil {
			if opt := s.Options[m[1]]; len(opt) == 0 || !isOption(opt[0]) {
				return false
			}
			continue // the splice may also be absent
		}
		return isOption(el) || el == "--" // "--" ends the option's values
	}
	return true
}

// spliceAfterOption returns an option that may come right before the
// splice of capability c, or "": the element before it, or the last
// element of a splice before it (which may be present or absent, so the
// walk goes on past it).
func spliceAfterOption(s *Spec, c string) string {
	at := slices.Index(s.Command, "{@"+c+"}")
	if at < 0 {
		return ""
	}
	return optionBefore(s, at)
}

// optionBefore returns an option that may come right before command
// element at, and so may take it as its value, or "": the element before
// it, or the last element of a splice before it (which may be present or
// absent, so the walk goes on past it).
func optionBefore(s *Spec, at int) string {
	for j := at - 1; j >= 1; j-- {
		if m := splicePatternRe.FindStringSubmatch(s.Command[j]); m != nil {
			if frag := s.Options[m[1]]; len(frag) > 0 && takesValue(frag[len(frag)-1]) && !isSwitch(s, frag[len(frag)-1]) {
				return frag[len(frag)-1]
			}
			continue
		}
		if takesValue(s.Command[j]) && !isSwitch(s, s.Command[j]) {
			return s.Command[j]
		}
		return ""
	}
	return ""
}

// programsOf names the programs a command runs, for program-specific
// checks: the program itself and, for an interpreter, the script it runs
// ("node /opt/codex/bin/codex.js").
func programsOf(command []string) []string {
	if len(command) == 0 {
		return nil
	}
	out := []string{programName(command[0])}
	if contains(interpreters, out[0]) && len(command) > 1 {
		out = append(out, scriptName(command[1]))
	}
	return out
}

// programName is the base name of a program path in lower case (file
// systems may ignore case: "CLAUDE" runs claude) without an executable
// extension.
func programName(path string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(path, "\\", "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// scriptName is the name of a script an interpreter runs, without a
// JavaScript extension.
func scriptName(path string) string {
	base := programName(path)
	for _, ext := range []string{".js", ".mjs", ".cjs"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// requiredFlagElements are the elements of a runner that may spell a
// required flag: its command and every option fragment.
func requiredFlagElements(s *Spec) []struct{ where, value string } {
	var out []struct{ where, value string }
	for _, el := range s.Command {
		out = append(out, struct{ where, value string }{"command", el})
	}
	for _, name := range sortedKeys(s.Options) {
		for _, el := range s.Options[name] {
			out = append(out, struct{ where, value string }{"options." + name, el})
		}
	}
	return out
}

// checkKnownCLI applies what the runner's program's profile requires, if
// it has one.
func checkKnownCLI(s *Spec, programs []string) []string {
	if prof := profileOf(programs); prof != nil {
		return prof.check(s, len(programs))
	}
	return nil
}

// bareWords reports the elements of seq (a known CLI's command after its
// program and subcommand, or an option's fragment) that the CLI could read
// as a subcommand: a bare word that is not the value of the option before
// it. A splice in between may be absent, so it ends an option's values;
// after "--" only the prompt may follow.
func (p *Profile) bareWords(where string, seq []string) []string {
	var out []string
	values := "" // what the element before takes: "", "one" or "many"
	for i, el := range seq {
		if el == "--" {
			for _, rest := range seq[i+1:] {
				if rest != "{prompt}" && rest != "-" {
					out = append(out, fmt.Sprintf("%s: %q follows \"--\", where only the prompt may", where, rest))
				}
			}
			return out
		}
		switch {
		case splicePatternRe.MatchString(el):
			values = ""
		case isOption(el) || contains(p.SubcommandWords, el):
			values = ""
			if f, _, attached := flagOf(el); !attached {
				values = p.ValueFlags[f]
			}
		case el == "{prompt}" || el == "-":
			// The prompt, or stdin, never an option's value.
			if values == "one" || values == "many" && i > 0 && isOption(seq[i-1]) {
				out = append(out, fmt.Sprintf("%s: %q would be taken as the value of the option before it, not as the prompt", where, el))
			}
			values = ""
		case values != "":
			if values == "one" {
				values = ""
			}
		default:
			out = append(out, fmt.Sprintf("%s: %q is not the value of an option %s takes a value for; %s would read it as a subcommand or the prompt", where, el, p.Name, p.Name))
		}
	}
	return out
}

// bundled returns the options a single-dash element would bundle after its
// first letter ("-pc" -> ["-c"]): letters up to the first other character.
func bundled(el string) []string {
	if len(el) < 3 || el[0] != '-' || el[1] == '-' {
		return nil
	}
	var out []string
	for _, r := range el[2:] {
		if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z') {
			break
		}
		out = append(out, "-"+string(r))
	}
	return out
}

// flagOf splits an argv element into the option it names and a value
// joined to it: "--name=value", and for a short option "-xvalue" or
// "-x=value" (so "-cKEY=VALUE" is -c). Anything else is returned whole.
// A single-dash long option ("-config") therefore counts as its first
// letter.
func flagOf(el string) (flag, value string, attached bool) {
	if strings.HasPrefix(el, "--") {
		return strings.Cut(el, "=")
	}
	if len(el) > 2 && el[0] == '-' && ('a' <= el[1] && el[1] <= 'z' || 'A' <= el[1] && el[1] <= 'Z') {
		return el[:2], strings.TrimPrefix(el[2:], "="), true
	}
	return el, "", false
}
