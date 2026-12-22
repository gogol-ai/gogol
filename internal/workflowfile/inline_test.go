package workflowfile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/jsonschema"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func inlineWF(schema string) string {
	return "version: v1\nname: x\ntasks:\n  - id: a\n    executor: shell\n    command: x\n    outputs:\n      result:\n        schema:\n" + schema
}

// An inline schema is converted to JSON, checked like a file and frozen in
// the snapshot; HasResult holds for it.
func TestInlineSchema(t *testing.T) {
	w, err := Parse(strings.NewReader(inlineWF(`          type: object
          required: [approved]
          properties:
            approved: {type: boolean}
            count: {type: integer, minimum: 0x10, maximum: 1_000}
            score: {type: number, maximum: 1.5e3, minimum: .5}
            note: {type: ["string", "null"], const: null, description: '7'}
            flag: {enum: [true, false, yes]}
`)))
	if err != nil {
		t.Fatal(err)
	}
	a := w.Tasks[0]
	if !a.HasResult() || !a.HasOutputs() || a.ResultSchemaFile != "" || a.ResultSchema == "" {
		t.Fatalf("task = %+v", a)
	}
	want := `{"type":"object","required":["approved"],"properties":{"approved":{"type":"boolean"},` +
		`"count":{"type":"integer","minimum":16,"maximum":1000},"score":{"type":"number","maximum":1.5e3,"minimum":0.5},` +
		`"note":{"type":["string","null"],"const":null,"description":"7"},"flag":{"enum":[true,false,"yes"]}}}`
	if a.ResultSchema != want {
		t.Fatalf("schema =\n%s\nwant\n%s", a.ResultSchema, want)
	}
	s, err := jsonschema.Compile([]byte(a.ResultSchema))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := jsonschema.Decode([]byte(`{"approved":"yes"}`))
	if errs := s.Validate(v); len(errs) != 1 || errs[0].Path != "$.approved" {
		t.Fatalf("validate = %v", errs)
	}
	// LoadSchemas leaves an inline schema alone (no file to read).
	if p := LoadSchemas(w, t.TempDir()); len(p) != 0 || w.Tasks[0].ResultSchema != want {
		t.Fatalf("LoadSchemas: %v %q", p, w.Tasks[0].ResultSchema)
	}
	// The snapshot carries it and decodes unchanged; the workflow file is
	// no longer consulted (a run is checked against what was frozen).
	b, _ := json.Marshal(w)
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Tasks[0].ResultSchema != want || !back.Tasks[0].HasResult() || len(workflow.Validate(&back)) != 0 {
		t.Fatalf("round trip: %+v", back.Tasks[0])
	}
	// A consumer may refer to the result of an inline-schema producer.
	y := inlineWF("          type: object\n") + "  - {id: c, executor: shell, command: x, depends_on: [a], inputs: {r: a.result}}\n"
	if _, err := Parse(strings.NewReader(y)); err != nil {
		t.Fatal(err)
	}
}

// Old snapshots (file schema, both fields set) decode as before.
func TestOldSnapshotSchemaUnchanged(t *testing.T) {
	old := `{"version":"v1","name":"x","tasks":[{"id":"a","executor":"shell","result_schema_file":"s.json","result_schema":"{\"type\":\"object\"}"}]}`
	var w workflow.Workflow
	if err := json.Unmarshal([]byte(old), &w); err != nil {
		t.Fatal(err)
	}
	if a := w.Tasks[0]; !a.HasResult() || a.ResultSchemaFile != "s.json" || a.ResultSchema != `{"type":"object"}` {
		t.Fatalf("%+v", a)
	}
}

func TestInlineSchemaProblems(t *testing.T) {
	cases := map[string]struct{ schema, want string }{
		"unsupported keyword": {"          type: object\n          properties:\n            name: {type: string, pattern: '^a'}\n",
			`task "a": outputs.result.schema (inline): #/properties/name/pattern: unsupported keyword "pattern"`},
		"alias": {"          type: object\n          properties:\n            a: &s {type: string}\n            b: *s\n",
			`task "a": outputs.result.schema (inline): at #/properties/a: anchors (and aliases) are not allowed in a schema`},
		"alias only": {"          properties:\n            b: *s\n", "unknown anchor"},
		"merge":      {"          <<: {type: object}\n", "merge keys (<<) are not allowed"},
		"tag":        {"          type: !!str object\n", "explicit tags (!!str) are not allowed"},
		"infinite":   {"          maximum: .inf\n", "at #/maximum: numbers must be finite"},
		"nan":        {"          properties:\n            x: {minimum: .nan}\n", "at #/properties/x/minimum: numbers must be finite"},
		"int key":    {"          1: x\n", "mapping keys must be plain strings"},
		"timestamp":  {"          const: 2024-01-01\n", "at #/const: value \"2024-01-01\" of type timestamp is not allowed"},
		"too large":  {"          description: " + strings.Repeat("x", workflow.MaxSchemaBytes) + "\n", "larger than 65536 bytes as JSON"},
		"list":       {"          - type: object\n", "must be a schema file or an inline schema (a mapping), got a list"},
		"empty":      {"          ~\n", "needs a schema file or an inline schema"},
	}
	for name, c := range cases {
		_, err := Parse(strings.NewReader(inlineWF(c.schema)))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// An alias used where the anchor is outside the schema.
	y := "version: v1\nname: &str x\ntasks:\n  - id: a\n    executor: shell\n    command: x\n    outputs:\n      result:\n        schema:\n          properties:\n            b: *str\n"
	if _, err := Parse(strings.NewReader(y)); err == nil || !strings.Contains(err.Error(), "at #/properties/b: aliases (and anchors) are not allowed in a schema") {
		t.Errorf("alias: %v", err)
	}
}

// A loop may end on its result alone; the unprotected-loop warning is for
// loops with checks.
func TestLoopOnResult(t *testing.T) {
	w, err := Parse(strings.NewReader(`version: v1
name: x
tasks:
  - id: review
    executor: agent
    runner: claude
    prompt: p.md
    max_iterations: 3
    max_budget_usd: 1
    outputs: {result: {schema: {type: object, required: [approved]}}}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, warn := range workflow.Warnings(w) {
		if strings.Contains(warn, "protected_files") {
			t.Errorf("warning: %s", warn)
		}
	}
	w, err = Parse(strings.NewReader(`version: v1
name: x
tasks:
  - {id: a, executor: shell, command: x, max_iterations: 2, checks: [{name: t, command: "true"}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(workflow.Warnings(w), "\n"); !strings.Contains(got, "without protected_files") {
		t.Errorf("loop with checks lacks the warning: %q", got)
	}
	_, err = Parse(strings.NewReader("version: v1\nname: x\ntasks:\n  - {id: a, executor: agent, runner: claude, prompt: p.md, max_iterations: 3}\n"))
	if err == nil || !strings.Contains(err.Error(), `task "a": max_iterations 3 needs a check or a declared result`) {
		t.Errorf("loop with neither: %v", err)
	}
}
