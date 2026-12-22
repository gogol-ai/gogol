package workflowfile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/jsonschema"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// LoadSchemas reads the result schema file of every task that declares
// its result schema as a file, relative to dir (the workflow file's directory), checks it and
// freezes its text in the task, so that the run's snapshot carries it.
// It returns one problem per schema that cannot be used.
func LoadSchemas(w *workflow.Workflow, dir string) []string {
	var problems []string
	for i := range w.Tasks {
		t := &w.Tasks[i]
		if t.ResultSchemaFile == "" {
			continue // none, or inline: converted and checked by Parse
		}
		text, err := readSchemaFile(dir, t.ResultSchemaFile)
		if err != nil {
			problems = append(problems, fmt.Sprintf("task %q: result schema %q: %v", t.ID, t.ResultSchemaFile, err))
			continue
		}
		if _, err := jsonschema.Compile([]byte(text)); err != nil {
			problems = append(problems, fmt.Sprintf("task %q: result schema %q: %v", t.ID, t.ResultSchemaFile, err))
			continue
		}
		t.ResultSchema = text
	}
	return problems
}

func readSchemaFile(dir, path string) (string, error) {
	if filepath.IsAbs(path) {
		return "", fmt.Errorf("must be relative to the workflow file's directory")
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	full, err := filepath.EvalSymlinks(filepath.Join(base, path))
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(base, full); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("must be inside the workflow file's directory")
	}
	st, err := os.Stat(full)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if st.Size() > workflow.MaxSchemaBytes {
		return "", fmt.Errorf("larger than %d bytes", workflow.MaxSchemaBytes)
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	if int64(len(b)) > workflow.MaxSchemaBytes {
		return "", fmt.Errorf("larger than %d bytes", workflow.MaxSchemaBytes)
	}
	return string(b), nil
}

// parseResultSchema reads outputs.result.schema into t: a string is a
// schema file, read later by LoadSchemas; a mapping is the schema itself,
// converted to JSON now and checked by Validate.
func parseResultSchema(t *workflow.Task, n *yaml.Node, label string) []string {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!null" || strings.TrimSpace(n.Value) == "" {
			break
		}
		t.ResultSchemaFile = n.Value
		return nil
	case yaml.MappingNode, yaml.AliasNode:
		text, err := inlineSchema(n)
		if err != nil {
			return []string{fmt.Sprintf("%s: outputs.result.schema (inline): %v", label, err)}
		}
		t.ResultSchema = text
		return nil
	case yaml.SequenceNode:
		return []string{fmt.Sprintf("%s: outputs.result.schema must be a schema file or an inline schema (a mapping), got a list", label)}
	}
	return []string{fmt.Sprintf("%s: outputs.result needs a schema file or an inline schema (a mapping)", label)}
}
