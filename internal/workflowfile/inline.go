package workflowfile

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/workflow"
)

// An inline result schema is a YAML mapping written in the
// workflow under outputs.result.schema. It is converted to JSON from the
// YAML node itself, not through Go values, so that the schema compiled is
// exactly what was written: numbers keep their text, mappings their keys,
// and anything that is not plain data is refused.

// schemaError is a problem of an inline schema at a JSON pointer.
type schemaError struct {
	at  string
	msg string
}

func (e *schemaError) Error() string { return "at " + e.at + ": " + e.msg }

// jsonNumber matches a number as JSON writes it.
var jsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// inlineSchema converts the mapping n to JSON text, at most MaxSchemaBytes.
func inlineSchema(n *yaml.Node) (string, error) {
	var b strings.Builder
	if err := writeSchemaJSON(&b, n, "#"); err != nil {
		return "", err
	}
	if b.Len() > workflow.MaxSchemaBytes {
		return "", fmt.Errorf("larger than %d bytes as JSON", workflow.MaxSchemaBytes)
	}
	return b.String(), nil
}

func writeSchemaJSON(b *strings.Builder, n *yaml.Node, at string) error {
	bad := func(format string, a ...any) error { return &schemaError{at: at, msg: fmt.Sprintf(format, a...)} }
	switch {
	case n.Kind == yaml.AliasNode:
		return bad("aliases (and anchors) are not allowed in a schema")
	case n.Anchor != "":
		return bad("anchors (and aliases) are not allowed in a schema")
	case n.Style&yaml.TaggedStyle != 0:
		return bad("explicit tags (%s) are not allowed in a schema", n.Tag)
	}
	switch n.Kind {
	case yaml.MappingNode:
		b.WriteByte('{')
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Tag == "!!merge" || (k.Kind == yaml.ScalarNode && k.Value == "<<" && k.Style == 0) {
				return bad("merge keys (<<) are not allowed in a schema")
			}
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" || k.Anchor != "" || k.Style&yaml.TaggedStyle != 0 {
				return bad("mapping keys must be plain strings")
			}
			if seen[k.Value] {
				return bad("key %q appears twice", k.Value)
			}
			seen[k.Value] = true
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSONString(b, k.Value)
			b.WriteByte(':')
			if err := writeSchemaJSON(b, v, schemaPointer(at, k.Value)); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case yaml.SequenceNode:
		b.WriteByte('[')
		for i, c := range n.Content {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeSchemaJSON(b, c, schemaPointer(at, strconv.Itoa(i))); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!str":
			writeJSONString(b, n.Value)
		case "!!null":
			b.WriteString("null")
		case "!!bool":
			var v bool
			if err := n.Decode(&v); err != nil {
				return bad("not a boolean: %q", n.Value)
			}
			b.WriteString(strconv.FormatBool(v))
		case "!!int":
			if i, err := strconv.ParseInt(strings.ReplaceAll(n.Value, "_", ""), 0, 64); err == nil {
				b.WriteString(strconv.FormatInt(i, 10))
				break
			}
			var u uint64
			if err := n.Decode(&u); err != nil {
				return bad("integer %s is out of range", n.Value)
			}
			b.WriteString(strconv.FormatUint(u, 10))
		case "!!float":
			var f float64
			if err := n.Decode(&f); err != nil {
				return bad("not a number: %q", n.Value)
			}
			if math.IsInf(f, 0) || math.IsNaN(f) {
				return bad("numbers must be finite, got %s", n.Value)
			}
			if jsonNumber.MatchString(n.Value) {
				b.WriteString(n.Value) // keep the text as written
			} else {
				b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
			}
		default:
			return bad("value %q of type %s is not allowed in a schema (quote it to make it a string)", n.Value, strings.TrimPrefix(n.Tag, "!!"))
		}
	default:
		return bad("unsupported YAML node")
	}
	return nil
}

func writeJSONString(b *strings.Builder, s string) {
	j, _ := json.Marshal(s) // a string always marshals
	b.Write(j)
}

// schemaPointer extends a JSON pointer, as jsonschema names locations.
func schemaPointer(base, key string) string {
	return base + "/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}
