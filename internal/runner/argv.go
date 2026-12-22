package runner

import "strings"

// Values are what one invocation substitutes into a runner's argv. An empty
// value means the capability is not requested.
type Values struct {
	Prompt         string
	Model          string
	Effort         string
	PermissionMode string
	Tools          string // comma-separated tool names
	Budget         string // decimal USD
	Session        string
}

func (v Values) capValue(c string) string {
	switch c {
	case CapModel:
		return v.Model
	case CapEffort:
		return v.Effort
	case CapPermissionMode:
		return v.PermissionMode
	case CapTools:
		return v.Tools
	case CapBudget:
		return v.Budget
	case CapResume:
		return v.Session
	}
	return ""
}

// BuildArgv expands the runner's command for one invocation. Elements are
// never passed through a shell. A {@cap} element is replaced by that
// capability's fragment when the capability is requested and declared, and
// removed otherwise. Placeholders are replaced literally and substituted
// values are never re-scanned. ignored lists requested capabilities the
// runner does not declare, in display order.
func BuildArgv(s *Spec, v Values) (argv []string, ignored []string) {
	for _, c := range Capabilities {
		if v.capValue(c) != "" && !s.Supports(c) {
			ignored = append(ignored, c)
		}
	}
	for _, el := range s.Command {
		if m := splicePatternRe.FindStringSubmatch(el); m != nil {
			c := m[1]
			val := v.capValue(c)
			if val == "" || !s.Supports(c) {
				continue
			}
			r := strings.NewReplacer(capPlaceholder[c], val)
			if c == CapTools {
				r = strings.NewReplacer(capPlaceholder[c], val, toolNamesPlaceholder, toolNames(val))
			}
			for _, f := range s.Options[c] {
				argv = append(argv, r.Replace(f))
			}
			continue
		}
		if s.PromptVia == PromptArgv {
			el = strings.ReplaceAll(el, promptPlaceholder, v.Prompt)
		}
		argv = append(argv, el)
	}
	return argv, ignored
}

// toolNames reduces a comma-separated list of tool rules to the distinct
// bare tool names, in first-seen order: "Read,Bash(go test:*),Bash(go
// vet:*)" becomes "Read,Bash".
func toolNames(tools string) string {
	var names []string
	seen := map[string]bool{}
	for _, t := range strings.Split(tools, ",") {
		name := strings.TrimSpace(t)
		if i := strings.IndexByte(name, '('); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return strings.Join(names, ",")
}
