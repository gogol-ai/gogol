package workflowfile

import (
	"fmt"
	"slices"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// parseNotify reads execution.notify: a command, or a mapping with command
// and the optional on and timeout.
func parseNotify(n *yaml.Node) (*workflow.Notify, []string) {
	out := &workflow.Notify{Timeout: workflow.DefaultNotifyTimeout}
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag != "!!str" {
			return nil, []string{"execution.notify must be a command or a mapping with command (and optional on, timeout)"}
		}
		out.Command = n.Value
	case yaml.MappingNode:
		var problems []string
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if seen[k.Value] {
				problems = append(problems, fmt.Sprintf("execution.notify: key %q is given more than once", k.Value))
				continue
			}
			seen[k.Value] = true
			switch k.Value {
			case "command":
				if v.Kind != yaml.ScalarNode || v.Tag != "!!str" {
					problems = append(problems, "execution.notify.command must be a string")
					continue
				}
				out.Command = v.Value
			case "on":
				var on []string
				if v.Kind != yaml.SequenceNode || v.Decode(&on) != nil {
					problems = append(problems, "execution.notify.on must be a list of states")
					continue
				}
				if on == nil {
					on = []string{}
				}
				out.On = on
			case "timeout":
				var raw string
				if v.Kind != yaml.ScalarNode || v.Decode(&raw) != nil {
					problems = append(problems, "execution.notify.timeout must be a duration")
					continue
				}
				d, err := time.ParseDuration(raw)
				if err != nil {
					problems = append(problems, fmt.Sprintf("execution.notify: invalid timeout %q: %v", raw, err))
					continue
				}
				out.Timeout = d
			default:
				problems = append(problems, fmt.Sprintf("execution.notify: unknown key %q (allowed: command, on, timeout)", k.Value))
			}
		}
		if !seen["command"] && len(problems) == 0 {
			problems = append(problems, "execution.notify requires a non-empty command")
		}
		if len(problems) > 0 {
			return nil, problems
		}
	default:
		return nil, []string{"execution.notify must be a command or a mapping with command (and optional on, timeout)"}
	}
	if out.On == nil {
		out.On = slices.Clone(workflow.NotifyDefault)
	}
	if p := out.Problems(); len(p) > 0 {
		return nil, p
	}
	return out, nil
}
