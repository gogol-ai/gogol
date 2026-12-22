package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Message is a runner's prompt_message: a JSON object, written as a YAML
// mapping.
type Message map[string]any

// UnmarshalYAML names prompt_message when its value is not a mapping.
func (m *Message) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: prompt_message must be a mapping (a JSON object)", n.Line)
	}
	var plain map[string]any
	if err := n.Decode(&plain); err != nil {
		return fmt.Errorf("line %d: prompt_message: %w", n.Line, err)
	}
	*m = plain
	return nil
}

// checkPromptMessage returns the problems of a prompt_message: values
// JSON can carry, string keys, and exactly one string value that is the
// whole "{prompt}".
func checkPromptMessage(m Message) []string {
	var problems []string
	places := 0
	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch v := v.(type) {
		case nil, bool, int, int64, uint64, float64:
		case string:
			switch {
			case v == promptPlaceholder:
				places++
			case strings.Contains(v, promptPlaceholder):
				problems = append(problems, fmt.Sprintf("%s: %s must be a whole string value", where, promptPlaceholder))
			}
		case []any:
			for i, el := range v {
				walk(where+"["+strconv.Itoa(i)+"]", el)
			}
		case map[string]any:
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(where+"."+k, v[k])
			}
		case map[any]any:
			problems = append(problems, fmt.Sprintf("%s: keys must be strings", where))
		default:
			problems = append(problems, fmt.Sprintf("%s: a %T cannot be written as JSON here", where, v))
		}
	}
	walk("prompt_message", map[string]any(m))
	if places != 1 {
		problems = append(problems, fmt.Sprintf("exactly one string value must be %s, found %d", promptPlaceholder, places))
	}
	return problems
}

// PromptLine is what a runner with prompt_via stdin_json writes on stdin:
// its prompt_message with the prompt, JSON-encoded, in the place of
// "{prompt}", and a newline.
func PromptLine(s *Spec, prompt string) ([]byte, error) {
	var fill func(v any) any
	fill = func(v any) any {
		switch v := v.(type) {
		case string:
			if v == promptPlaceholder {
				return prompt
			}
			return v
		case []any:
			out := make([]any, len(v))
			for i, el := range v {
				out[i] = fill(el)
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(v))
			for k, el := range v {
				out[k] = fill(el)
			}
			return out
		}
		return v
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fill(map[string]any(s.PromptMessage))); err != nil {
		return nil, fmt.Errorf("runner %q: write prompt_message: %w", s.Name, err)
	}
	return b.Bytes(), nil
}

// CommandPrompt returns, when s's program would read prompt as one of its
// own commands, why it may not be sent; "" otherwise. Preparation checks
// each prompt a task gives (each text gogol sends starts with one), and the
// executor checks the text it would send.
func CommandPrompt(s *Spec, prompt string) string {
	p := s.Profile()
	if p == nil || !p.SlashCommands || !strings.HasPrefix(strings.TrimLeftFunc(prompt, unicode.IsSpace), "/") {
		return ""
	}
	return fmt.Sprintf("the prompt starts with \"/\" (after any blanks), which %s would read as one of its own commands, not as the task; "+
		"put words before the slash", p.Display)
}
