package workflowfile

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// parseSetup reads execution.setup: a mapping with command and the
// optional timeout and env.
func parseSetup(n *yaml.Node) (*workflow.Setup, []string) {
	if n.Kind != yaml.MappingNode {
		return nil, []string{"execution.setup must be a mapping with command (and optional timeout, env)"}
	}
	out := &workflow.Setup{Timeout: workflow.DefaultSetupTimeout}
	var problems []string
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if seen[k.Value] {
			problems = append(problems, fmt.Sprintf("execution.setup.%s is given more than once", k.Value))
			continue
		}
		seen[k.Value] = true
		switch k.Value {
		case "command":
			if v.Kind != yaml.ScalarNode || v.Tag != "!!str" {
				problems = append(problems, "execution.setup.command must be a string")
				continue
			}
			out.Command = v.Value
		case "timeout":
			var raw string
			if v.Kind != yaml.ScalarNode || v.Tag == "!!null" || v.Decode(&raw) != nil {
				problems = append(problems, "execution.setup.timeout must be a duration")
				continue
			}
			d, err := time.ParseDuration(raw)
			if err != nil {
				problems = append(problems, fmt.Sprintf("execution.setup.timeout: invalid duration %q: %v", raw, err))
				continue
			}
			out.Timeout = d
		case "env":
			var env []string
			if v.Kind != yaml.SequenceNode || v.Decode(&env) != nil {
				// Also "env:" with every entry commented out, which YAML
				// reads as absent: that would pass the whole environment.
				problems = append(problems, "execution.setup.env must be a list of variable names; use [] for none, or remove the key")
				continue
			}
			if env == nil {
				env = []string{}
			}
			out.Env = env
		default:
			problems = append(problems, fmt.Sprintf("execution.setup.%s: unknown key (allowed: command, timeout, env)", k.Value))
		}
	}
	if !seen["command"] {
		problems = append(problems, "execution.setup.command is required and must not be empty")
	}
	if len(problems) > 0 {
		return nil, problems
	}
	if p := out.Problems(); len(p) > 0 {
		return nil, p
	}
	return out, nil
}
